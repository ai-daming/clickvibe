package team

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestRunnerManagedCLI(t *testing.T) {
	for _, cli := range []string{"pi", "codex", "claude"} {
		t.Run(cli, func(t *testing.T) {
			root := t.TempDir()
			dir := t.TempDir()
			src := sandboxBoundaryTempDir(t)
			if cli == "pi" {
				t.Setenv("HOME", src)
				src = mustMkdir(t, filepath.Join(src, ".pi", "agent"))
			}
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
			if cli == "pi" {
				t.Setenv(key, "")
			} else {
				t.Setenv(key, src)
			}
			t.Setenv("GOCACHE", t.TempDir())
			cmd := filepath.Join(root, cli)
			// The host source state directory lies outside the sandbox mount
			// and writable set: creating a file there must fail even though
			// the path is known to the script.
			script := `#!/bin/sh
set -eu
d="$` + key + `"
test -r "$d/` + config + `"
test "$d" != "$TMPDIR"
echo ok > "$d/initialized"
if touch "%SRC%/unused-probe" 2>/dev/null; then exit 23; fi
if [ "${0##*/}" = pi ]; then
 test "$1" = -e && test -s "$2" && test -w "$CV_ARTIFACT_DIR" && test -w "$TMPDIR" || exit 24
 case "$*" in *cv_talk*) ;; *) exit 25;; esac
fi
echo "$d"
`
			script = strings.ReplaceAll(script, "%SRC%", src)
			if err := os.WriteFile(cmd, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			tm := &team{dir: root, sink: &memSink{}}
			m := &member{id: "dev", role: "worker", wt: dir, argv: []string{cmd, "exec", "--sandbox", "runner"}}
			if cli == "pi" {
				m.argv = []string{cmd, "--tools", "read,bash", "-p"}
			}
			_, res, err := newSession(t.Context(), tm, m, true).run(m.argv, dir, "", launchSwitch{})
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
			if _, err := os.Stat(filepath.Join(src, "unused-probe")); !os.IsNotExist(err) {
				t.Fatal("host CLI source accepted a write")
			}
		})
	}
}

func TestCodexSandboxSelection(t *testing.T) {
	// The bare "codex" spelling is looked up in the controlled PATH like any
	// managed launch, so the fixture must not depend on a host-installed
	// Codex (hosted runners have none): a controlled local stand-in keeps
	// the normal resolution mechanism exercised.
	stub := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		exe := filepath.Join(filepath.Dir(stub), "codex.exe")
		if err := os.WriteFile(exe, []byte("@echo off\r\nexit /b 0\r\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", filepath.Dir(stub)+string(os.PathListSeparator)+os.Getenv("PATH"))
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
	env := []string{"TMPDIR=/tmp/t/w", "CV_ARTIFACT_DIR=/tmp/t/art/w", "GOCACHE=/tmp/t/gocache"}
	ro := []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}
	if got := writableArgv(ro, env); !slices.Equal(got, ro) {
		t.Fatalf("read-only codex escalated to %v", got)
	}
	pi := []string{"pi", "--tools", "read", "-p"}
	if got := writableArgv(pi, env); !slices.Equal(got, pi) {
		t.Fatalf("non-codex argv changed to %v", got)
	}
	argv := []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "workspace-write", "-"}
	want := []string{"codex", "exec", "--add-dir", "/tmp/t/w", "--add-dir", "/tmp/t/art/w", "--add-dir", "/tmp/t/gocache",
		"--skip-git-repo-check", "--sandbox", "workspace-write", "-"}
	if got := writableArgv(argv, env); !slices.Equal(got, want) {
		t.Fatalf("writableArgv = %v, want %v", got, want)
	}
}
