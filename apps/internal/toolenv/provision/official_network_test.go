package provision

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestOfficialDistributionsNetwork acquires the real official Go and
// Node.js distributions over the network, probes the downloaded binaries
// and runs one real compile/one real script against them. It only runs
// when explicitly requested:
//
//	CV_TOOL_SUPPLY_NET=1 go test ./internal/toolenv/provision -run TestOfficialDistributionsNetwork -v
//
// so the normal suite stays hermetic.
func TestOfficialDistributionsNetwork(t *testing.T) {
	if os.Getenv("CV_TOOL_SUPPLY_NET") != "1" {
		t.Skip("official-network acceptance requires CV_TOOL_SUPPLY_NET=1")
	}
	layout := newToolsLayout(t)
	checks := []struct {
		spec  toolenv.Spec
		probe []string
		want  string
	}{
		{toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"}, []string{"version"}, "go1.27.4"},
		{toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}, []string{"--version"}, "v26.13.0"},
	}
	log := &strings.Builder{}
	for _, c := range checks {
		t.Run(string(c.spec.Tool)+"/"+c.spec.Version, func(t *testing.T) {
			start := time.Now()
			inst, err := Acquire(context.Background(), layout, c.spec)
			if err != nil {
				t.Fatalf("acquire official %s %s: %v", c.spec.Tool, c.spec.Version, err)
			}
			defer inst.Close()
			fmt.Fprintf(log, "acquired %s %s in %s at %s\n", c.spec.Tool, c.spec.Version, time.Since(start), inst.Dir)
			bin := filepath.Join(toolenv.BinDir(inst.Dir), string(c.spec.Tool))
			out, err := runProbe(context.Background(), bin, c.probe...)
			if err != nil {
				t.Fatalf("probe official binary: %v", err)
			}
			fmt.Fprintf(log, "%s %s reported: %s\n", c.spec.Tool, c.spec.Version, strings.TrimSpace(out))
			if !strings.Contains(out, c.want) {
				t.Fatalf("official %s reports %q, want a build containing %q", c.spec.Tool, out, c.want)
			}
			// Reuse must not re-download: a second acquire succeeds and
			// returns the same directory.
			inst2, err := Acquire(context.Background(), layout, c.spec)
			if err != nil {
				t.Fatalf("reuse official %s: %v", c.spec.Tool, err)
			}
			defer inst2.Close()
			if inst2.Dir != inst.Dir {
				t.Fatalf("reuse dir %s != %s", inst2.Dir, inst.Dir)
			}
			// The v-spelled Node alias must reuse the same published
			// release, never publish a second copy.
			if c.spec.Tool == toolenv.Node {
				alias, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: c.spec.Tool, Version: "v" + strings.TrimPrefix(c.spec.Version, "v")})
				if err != nil {
					t.Fatalf("acquire alias %s: %v", aliasVersion(c.spec.Version), err)
				}
				defer alias.Close()
				if alias.Dir != inst.Dir {
					t.Fatalf("alias %s reused dir %s != %s", aliasVersion(c.spec.Version), alias.Dir, inst.Dir)
				}
				fmt.Fprintf(log, "alias %s reused the same release: %s\n", aliasVersion(c.spec.Version), alias.Dir)
			}
		})
	}
	// Real workloads: one minimal Go compile+run and one Node script,
	// both against the provisioned releases.
	t.Run("go-compile-and-run", func(t *testing.T) {
		inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"})
		if err != nil {
			t.Fatal(err)
		}
		defer inst.Close()
		work := t.TempDir()
		src := filepath.Join(work, "main.go")
		if err := os.WriteFile(src, []byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"tool-supply-go-ok\") }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		goBin := filepath.Join(toolenv.BinDir(inst.Dir), "go")
		home := filepath.Join(work, "home")
		tmp := filepath.Join(work, "tmp")
		_ = os.MkdirAll(home, 0o700)
		_ = os.MkdirAll(tmp, 0o700)
		env := []string{
			"PATH=" + toolenv.BinDir(inst.Dir) + ":/usr/bin:/bin",
			"HOME=" + home,
			"GOCACHE=" + filepath.Join(work, "gocache"),
			"GOPATH=" + filepath.Join(work, "gopath"),
			"GOTOOLCHAIN=local",
			"TMPDIR=" + tmp,
			"GOFLAGS=-mod=mod",
		}
		build := exec.CommandContext(ctx, goBin, "run", src)
		build.Dir = work
		build.Env = env
		out, err := build.CombinedOutput()
		fmt.Fprintf(log, "go run output: %s (err %v)\n", strings.TrimSpace(string(out)), err)
		if err != nil {
			t.Fatalf("provisioned go failed to compile and run a program: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "tool-supply-go-ok") {
			t.Fatalf("unexpected program output: %s", out)
		}
	})
	t.Run("node-script", func(t *testing.T) {
		inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"})
		if err != nil {
			t.Fatal(err)
		}
		defer inst.Close()
		work := t.TempDir()
		script := filepath.Join(work, "main.js")
		if err := os.WriteFile(script, []byte("console.log('tool-supply-node-ok', process.version, process.platform, process.arch);\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		nodeBin := filepath.Join(toolenv.BinDir(inst.Dir), "node")
		env := []string{
			"PATH=" + toolenv.BinDir(inst.Dir) + ":/usr/bin:/bin",
			"HOME=" + filepath.Join(work, "home"),
		}
		run := exec.CommandContext(ctx, nodeBin, script)
		run.Dir = work
		run.Env = env
		out, err := run.CombinedOutput()
		fmt.Fprintf(log, "node script output: %s (err %v)\n", strings.TrimSpace(string(out)), err)
		if err != nil {
			t.Fatalf("provisioned node failed to run a script: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "tool-supply-node-ok") {
			t.Fatalf("unexpected node output: %s", out)
		}
	})
	t.Logf("official distribution evidence:\n%s", log.String())
	// Persist the raw evidence next to the delivery; a failed write is a
	// failed acceptance, not a silent gap.
	evDir := os.Getenv("CV_TOOL_SUPPLY_EVIDENCE_DIR")
	if evDir != "" {
		if err := os.WriteFile(filepath.Join(evDir, "official-download-evidence.txt"), []byte(log.String()), 0o644); err != nil {
			t.Fatalf("write official-download-evidence.txt to %s: %v", evDir, err)
		}
	}
	_ = gocache.ToolsLayout // referenced to keep the import pinned for readers
}

func aliasVersion(v string) string { return "v" + strings.TrimPrefix(v, "v") }
