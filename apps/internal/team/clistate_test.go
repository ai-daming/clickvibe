package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunnerManagedCLI(t *testing.T) {
	for _, cli := range []string{"pi", "codex", "claude"} {
		t.Run(cli, func(t *testing.T) {
			root := t.TempDir()
			dir := t.TempDir()
			src := t.TempDir()
			config := "auth.json"
			if cli == "claude" {
				config = "settings.json"
			}
			file := filepath.Join(src, config)
			if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			key := "CODEX_HOME"
			if cli == "claude" {
				key = "CLAUDE_CONFIG_DIR"
			}
			if cli == "pi" {
				key = "PI_CODING_AGENT_DIR"
			}
			t.Setenv(key, src)
			t.Setenv("GOCACHE", t.TempDir())
			t.Setenv("TEST_STATE", filepath.Join(t.TempDir(), "unused"))
			cmd := filepath.Join(root, cli)
			script := `#!/bin/sh
set -eu
d="$` + key + `"
test -r "$d/` + config + `"
test "$d" != "$TMPDIR"
echo ok > "$d/initialized"
if touch "$TEST_STATE" 2>/dev/null; then exit 23; fi
echo "$d"
`
			if err := os.WriteFile(cmd, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			tm := &team{dir: root}
			m := &member{id: "dev", role: "worker", wt: dir, argv: []string{cmd, "exec", "--sandbox", "runner"}}
			_, res, err := newSession(t.Context(), tm, m, true).run(dir, "")
			if err != nil {
				t.Fatal(err)
			}
			state := strings.TrimSpace(res)
			if state == "" || state == src {
				t.Fatal("missing private CLI state")
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatal("CLI state retained")
			}
			if _, err := os.Stat(filepath.Join(src, "initialized")); !os.IsNotExist(err) {
				t.Fatal("host state modified")
			}
		})
	}
}

func TestCodexSandboxSelection(t *testing.T) {
	for _, mode := range []string{"runner", "read-only", "workspace-write"} {
		args := []string{"codex", "exec", "--sandbox", mode, "-"}
		boxed, err := sandboxArgv(args, t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		managedCodex(boxed, args)
		if mode == "runner" {
			if boxed[len(boxed)-2] != "danger-full-access" || args[3] != "runner" {
				t.Fatal("expected external enforcement inside sandbox only")
			}
		} else if boxed[len(boxed)-2] != mode {
			t.Fatalf("lost native restriction %s", mode)
		}
		managedCodex(args, args)
		if args[3] != mode {
			t.Fatal("modified unwrapped command")
		}
	}
}
