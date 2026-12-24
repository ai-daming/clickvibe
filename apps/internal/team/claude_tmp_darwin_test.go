//go:build darwin

package team

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Capture scripts only need writable scratch. The tests below exercise the
// real short path and permission boundary separately.
func useClaudeCaptureScratch(t *testing.T) {
	t.Helper()
	root := claudeScratchRoot
	claudeScratchRoot = t.TempDir()
	t.Cleanup(func() { claudeScratchRoot = root })
}

func TestClaudeTempDarwin(t *testing.T) {
	requireFSBoxTool(t)
	outside, err := os.MkdirTemp("/private/tmp", "cv-peer-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(outside) })
	t.Setenv("CLAUDE_CODE_TMPDIR", outside)
	cli := filepath.Join(t.TempDir(), "claude")
	// Claude Code on macOS ignores TMPDIR and may fall back to /tmp
	// if the per-uid child path is longer than 44 bytes.
	script := `#!/bin/sh
set -eu
base="$CLAUDE_CODE_TMPDIR"
child="$base/claude-$(id -u)"
mkdir -p "$child/workspace"
printf '%s' "$base" > scratch
test "${#child}" -le 44
test "$(stat -f %Lp "$base")" = 700
test "$TMPDIR" = "$1"
test ! -w /private/tmp
test ! -w "$2"
/bin/bash -c 'printf ok > "$1/workspace/snapshot" && git --version >/dev/null' probe "$child"
cat "$child/workspace/snapshot"
exit "$3"
`
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, code string
		duplex     bool
	}{
		{"one-shot", "0", false},
		{"duplex", "0", true},
		{"failure", "7", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			dir := t.TempDir()
			tmp := mustMkdir(t, filepath.Join(t.TempDir(), strings.Repeat("x", 103)))
			env := []string{"TMPDIR=" + tmp}
			argv := []string{cli, tmp, outside, tc.code}
			var send func(context.Context, io.Writer) error
			if tc.duplex {
				send = func(context.Context, io.Writer) error { return nil }
			}
			out, err := runModelIsolated(ctx, argv, []string{cli, "-p"}, dir, "", env, nil, nil, nil, nil, nil, send)
			if out != "ok" || (tc.code == "0") != (err == nil) {
				t.Fatalf("Claude shell probe: out=%q err=%v", out, err)
			}
			if err != nil && !strings.Contains(err.Error(), "exit status "+tc.code) {
				t.Fatalf("wrong exit status: %v", err)
			}
			base, err := os.ReadFile(filepath.Join(dir, "scratch"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(string(base)); !os.IsNotExist(err) {
				t.Fatalf("scratch not removed: %q, %v", base, err)
			}
		})
	}
}

// Run the launcher with no grant on /private/tmp. It must fail before
// attempting the CLI, even if the caller already has a writable TMPDIR.
func TestClaudeTempDarwinDenied(t *testing.T) {
	if os.Getenv("CV_TEST_CLAUDE_TMP_DENIED") == "1" {
		_, err := runModelIsolated(t.Context(), []string{"/usr/bin/false"}, []string{"claude"}, os.TempDir(), "", nil, nil, nil, nil, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "prepare Claude temporary directory") || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("expected scratch permission error before launch, got %v", err)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	argv, err := sandboxArgv([]string{exe, "-test.run=^TestClaudeTempDarwinDenied$"}, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
	cmd.Env = fsboxEnv("CV_TEST_CLAUDE_TMP_DENIED=1", "TMPDIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("denied setup: %v: %s", err, out)
	}
}

func TestClaudeTempDarwinOtherCLI(t *testing.T) {
	for _, argv := range [][]string{nil, {"codex", "exec"}, {"pi"}, {"sh", "-c", "claude"}} {
		if scratch, err := claudeScratch(argv); scratch != "" || err != nil {
			t.Fatalf("%v: unexpected scratch %q, error %v", argv, scratch, err)
		}
	}
}

// The configured primary is not Claude. The second attempt must still get
// its own writable Claude root when the first command hits a rate limit.
func TestClaudeTempDarwinFallback(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	primary := failingModelScript(t, bin, "primary-429", "HTTP 429 rate limit", 1)
	// The Claude adapter passes the endpoint by file rather than by env.
	const probe = `
mkdir -p "${CLAUDE_CODE_TMPDIR:?}/claude-$(id -u)/workspace" || exit 9
while [ "$#" -gt 1 ]; do
    if [ "$1" = "--mcp-config" ]; then
        CLICKVIBE_MCP=$(sed -n 's/.*"url":"\([^"]*\)".*/\1/p' "$2")
        break
    fi
    shift
done
`
	fallback := fakeModelIn(t, bin, "claude", probe, []string{
		`{"name":"cv_no_changes","arguments":{"summary":"Claude fallback completed"}}`,
	})
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/claude-mac-fallback"
	models := protocol.Models{Lead: primary, LeadFallbacks: [][]string{fallback}, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 15}
	res, err := Run(t.Context(), job, models, dir, &memSink{repo: repo})
	if err != nil || res.Status != "no_changes" || scriptCount(t, bin, "primary-429") != 1 || invocations(t, bin, "claude") != 1 {
		t.Fatalf("fallback status %s, err=%v", res.Status, err)
	}
}
