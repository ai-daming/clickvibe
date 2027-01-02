package provision

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestOfficialNodeNetwork acquires the real official Node.js distribution
// over the network, probes the downloaded runtime and runs one real script
// against it. It only runs when explicitly requested:
//
//	CV_TOOL_SUPPLY_NET=1 go test ./internal/toolenv/provision -run TestOfficialNodeNetwork -v
//
// so the normal suite stays hermetic. Node.js, Git and gh are the only
// consented bootstrap supply families (#1222); Git and gh acceptance is
// covered by the bootstrap entry's own live tests. Raw evidence is logged
// and, when CV_TOOL_SUPPLY_EVIDENCE_DIR is set, written there.
func TestOfficialNodeNetwork(t *testing.T) {
	if os.Getenv("CV_TOOL_SUPPLY_NET") != "1" {
		t.Skip("official-network acceptance requires CV_TOOL_SUPPLY_NET=1")
	}
	layout := newToolsLayout(t)
	platform := runtime.GOOS + "/" + runtime.GOARCH

	b := &strings.Builder{}
	fmt.Fprintf(b, "tool=node\nplatform=%s\n", platform)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}
	start := time.Now()
	inst, err := Acquire(context.Background(), layout, spec)
	if err != nil {
		t.Fatalf("acquire official %s %s: %v", spec.Tool, spec.Version, err)
	}
	defer inst.Close()
	if m, merr := toolenv.ReadManifest(inst.Dir); merr != nil {
		t.Fatalf("read manifest of %s: %v", inst.Dir, merr)
	} else {
		fmt.Fprintf(b, "requested=%s\npublished=%s\ndir=%s\n", spec.Version, m.Version, inst.Dir)
	}
	fmt.Fprintf(b, "acquired_in=%s\n", time.Since(start))
	nodeBin := filepath.Join(toolenv.BinDir(inst.Dir), "node")
	out, err := runProbe(context.Background(), nodeBin, "--version")
	if err != nil {
		t.Fatalf("probe official node: %v", err)
	}
	fmt.Fprintf(b, "command=%s --version\noutput=%s\n", nodeBin, strings.TrimSpace(out))
	if strings.TrimSpace(out) != "v26.13.0" {
		t.Fatalf("official node reports %q, want v26.13.0", out)
	}
	platformOut, err := runProbe(context.Background(), nodeBin, "-p", "process.platform+':'+process.arch")
	if err != nil {
		t.Fatalf("probe official node platform: %v", err)
	}
	fmt.Fprintf(b, "command=%s -p process.platform+':'+process.arch\noutput=%s\n", nodeBin, strings.TrimSpace(platformOut))
	reuse, err := Acquire(context.Background(), layout, spec)
	if err != nil {
		t.Fatalf("reuse official node: %v", err)
	}
	defer reuse.Close()
	if reuse.Dir != inst.Dir {
		t.Fatalf("reuse dir %s != %s", reuse.Dir, inst.Dir)
	}
	alias, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: spec.Tool, Version: "v" + spec.Version})
	if err != nil {
		t.Fatalf("acquire v-spelled node alias: %v", err)
	}
	defer alias.Close()
	if alias.Dir != inst.Dir {
		t.Fatalf("node alias reused dir %s != %s", alias.Dir, inst.Dir)
	}
	fmt.Fprintf(b, "reuse_dir=%s\nalias=v%s alias_dir=%s alias_result=same-release\n", reuse.Dir, spec.Version, alias.Dir)
	// A real npm/npx sibling ships inside the Node release.
	for _, sibling := range []string{"npm", "npx"} {
		p := filepath.Join(toolenv.BinDir(inst.Dir), sibling)
		if fi, err := os.Stat(p); err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("node release has no executable %s: %v %v", sibling, fi, err)
		}
	}

	work := t.TempDir()
	script := filepath.Join(work, "main.js")
	if err := os.WriteFile(script, []byte("console.log('tool-supply-node-ok', process.version, process.platform, process.arch);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	env := []string{
		"PATH=" + toolenv.BinDir(inst.Dir) + ":/usr/bin:/bin",
		"HOME=" + filepath.Join(work, "home"),
	}
	run := exec.CommandContext(ctx, nodeBin, script)
	run.Dir = work
	run.Env = env
	outBytes, err := run.CombinedOutput()
	fmt.Fprintf(b, "command=%s %s\noutput=%s\n", nodeBin, script, strings.TrimSpace(string(outBytes)))
	if err != nil {
		t.Fatalf("provisioned node failed to run a script: %v\n%s", err, outBytes)
	}
	if !strings.Contains(string(outBytes), "tool-supply-node-ok") {
		t.Fatalf("unexpected node output: %s", outBytes)
	}
	fmt.Fprintf(b, "result=pass\n")
	t.Logf("official distribution evidence:\n%s", b.String())
	if evDir := os.Getenv("CV_TOOL_SUPPLY_EVIDENCE_DIR"); evDir != "" {
		if err := os.MkdirAll(evDir, 0o755); err != nil {
			t.Fatalf("create evidence dir %s: %v", evDir, err)
		}
		if err := os.WriteFile(filepath.Join(evDir, "official-download-evidence.txt"), []byte(b.String()), 0o644); err != nil {
			t.Fatalf("write official-download-evidence.txt to %s: %v", evDir, err)
		}
	}
}

// TestOfficialLineResolutionNetwork proves the short Node.js compatibility
// line resolution against the real official release metadata: a short
// declaration resolves to an exact published stable release token for the
// host platform, without constructing bare-name archives. Metadata only,
// no artifact download.
//
//	CV_TOOL_SUPPLY_NET=1 go test ./internal/toolenv/provision -run TestOfficialLineResolutionNetwork -v
func TestOfficialLineResolutionNetwork(t *testing.T) {
	if os.Getenv("CV_TOOL_SUPPLY_NET") != "1" {
		t.Skip("official-network acceptance requires CV_TOOL_SUPPLY_NET=1")
	}
	log := os.Getenv("CV_TOOL_SUPPLY_LOG")
	write := func(text string) {
		if log == "" {
			return
		}
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		f.WriteString(text)
	}
	t.Run("node", func(t *testing.T) {
		for _, line := range []string{"22", "22.14"} {
			got, err := resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: line}, runtime.GOOS, runtime.GOARCH)
			if err != nil {
				t.Fatalf("resolve Node line %s: %v", line, err)
			}
			if !toolenv.Satisfies(line, got) || len(strings.Split(got, ".")) < 3 {
				t.Fatalf("resolved token %q is not an exact release on line %s", got, line)
			}
			write(fmt.Sprintf("tool=node request=%s resolved=%s platform=%s\n", line, got, runtime.GOOS+"/"+runtime.GOARCH))
		}
	})
	t.Run("node-darwin-arm64", func(t *testing.T) {
		// Metadata only: the official dist index must prove darwin/arm64
		// support for line 22 via its real platform labels.
		got, err := resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22"}, "darwin", "arm64")
		if err != nil {
			t.Fatalf("resolve Node line 22 on darwin/arm64: %v", err)
		}
		if !toolenv.Satisfies("22", got) {
			t.Fatalf("resolved token %q is not on line 22", got)
		}
		write(fmt.Sprintf("tool=node request=22 resolved=%s platform=darwin/arm64\n", got))
	})
}
