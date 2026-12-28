package intake

// #1016 macOS intake model sandbox wiring tests: the normal independent
// model launch goes through the platform sandbox hook, keeps exactly the
// role's existing write scope as writable grants, grants reads only to the
// real resolved tool directories and the conversation work directory, and
// fails closed when the boundary cannot be established.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"testing"
	"time"
)

func TestModelSandboxGrantCollections1016(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "cli-state", "codex")

	writable := modelSandboxWritable(dir, state)
	if len(writable) != 2 || writable[0] != dir || writable[1] != state {
		t.Fatalf("writable grants = %v, want temp dir and private state only", writable)
	}
	if got := modelSandboxWritable(dir, ""); len(got) != 1 || got[0] != dir {
		t.Fatalf("writable grants without state = %v, want only the temp dir", got)
	}

	// Read grants: ONLY the resolved executable itself as an exact file —
	// never its parent directory (that would recursively expose the private
	// sibling), an ambient PATH entry, or the work dir (already carried by
	// the sandbox's own dir argument).
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	ambient := filepath.Join(dir, "ambient-tool-dir")
	if err := os.MkdirAll(ambient, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "bin", "codex")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	grants := modelSandboxReadable(exe)
	if len(grants) != 1 || grants[0] != exe {
		t.Fatalf("read grants = %v, want exactly the resolved executable %q — its parent dir must not be granted", grants, exe)
	}
	if got := modelSandboxReadable(""); got != nil {
		t.Fatalf("empty executable granted %v", got)
	}
	if got := modelSandboxReadable(filepath.Join(dir, "bin", "missing")); got != nil {
		t.Fatalf("missing executable granted %v", got)
	}

	// A symlinked candidate resolves to its real location as a file, never
	// the link's directory and never the link; the filesystem root and a
	// special file grant nothing.
	target := filepath.Join(dir, "outside", "real-codex")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "bin", "linked-codex")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	if got := modelSandboxReadable(link); len(got) != 1 || got[0] != target {
		t.Fatalf("symlinked executable granted %v, want the resolved real file %q only", got, target)
	}
	if _, ok := sandboxReadCandidate(string(filepath.Separator)); ok {
		t.Fatal("filesystem root was accepted as a grant candidate")
	}
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err == nil {
		if _, ok := sandboxReadCandidate(fifo); ok {
			t.Fatal("a FIFO was accepted as a grant candidate")
		}
	}
}

// The hook sits on the normal launch path: when the platform boundary
// cannot be established the model never starts and the diagnostic names
// the isolation cause; recovery re-uses the same entry.
func TestModelSandboxLaunchFailClosed1016(t *testing.T) {
	log := filepath.Join(t.TempDir(), "argv.log") // proves the script never ran
	script := issueTestWriteScript(t, "codex", `echo ran >> "`+log+`"
echo '{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"must not run"}}'
echo '{"type":"turn.completed"}'`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")

	orig := sandboxModelArgv
	sandboxModelArgv = func(argv []string, dir, workDir string, writable, readable []string) ([]string, error) {
		return nil, errors.New("simulated sandbox-exec unavailable")
	}
	defer func() { sandboxModelArgv = orig }()

	m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 10 * time.Second}
	_, err := m.invoke(context.Background(), "work_intent", "fail-closed probe", modeltools.Handler{})
	if err == nil {
		t.Fatal("an unavailable sandbox must fail the launch")
	}
	// The isolation wording itself is platform wording asserted in the
	// darwin-tagged native test; here the contract is fail-closed.
	if _, statErr := os.Stat(log); !os.IsNotExist(statErr) {
		t.Fatalf("the model ran without its sandbox boundary (script log: %v)", statErr)
	}
}

// Success path: the hook receives the launch argv and exactly the role's
// write scope plus the real read grants, then the call proceeds unchanged.
func TestModelSandboxLaunchShape1016(t *testing.T) {
	script := issueTestWriteScript(t, "codex", `cat >/dev/null
echo '{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"sandboxed reply"}}'
echo '{"type":"turn.completed"}'`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")

	var capturedDir, capturedWorkDir string
	var capturedWritable, capturedReadable []string
	orig := sandboxModelArgv
	sandboxModelArgv = func(argv []string, dir, workDir string, writable, readable []string) ([]string, error) {
		capturedDir, capturedWorkDir, capturedWritable, capturedReadable = dir, workDir, writable, readable
		return argv, nil
	}
	defer func() { sandboxModelArgv = orig }()

	m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 10 * time.Second}
	reply, err := m.invoke(context.Background(), "work_intent", "shape probe", modeltools.Handler{})
	if err != nil || reply != "sandboxed reply" {
		t.Fatalf("invoke reply=%q err=%v", reply, err)
	}
	if capturedDir == "" || !filepath.IsAbs(capturedDir) {
		t.Fatalf("sandbox work dir = %q, want the per-call temp dir", capturedDir)
	}
	foundTemp := false
	for _, w := range capturedWritable {
		if w == capturedDir {
			foundTemp = true
		}
		if !filepath.IsAbs(w) {
			t.Fatalf("non-absolute writable grant %q", w)
		}
		if !strings.HasPrefix(w, capturedDir) {
			t.Fatalf("writable grant outside the per-call scope: %q (all=%v)", w, capturedWritable)
		}
	}
	if !foundTemp {
		t.Fatalf("the per-call temp dir is missing from writable grants: %v", capturedWritable)
	}
	// Non-session shape: the model cwd IS the per-call temp dir, and the
	// only explicit read grant is the resolved executable itself as an
	// existing regular file — the cwd arrives through the sandbox's dir
	// argument, never as a duplicate read grant.
	if capturedWorkDir != capturedDir {
		t.Fatalf("work dir = %q, want the per-call temp dir %q", capturedWorkDir, capturedDir)
	}
	if len(capturedReadable) != 1 {
		t.Fatalf("read grants = %v, want exactly the resolved executable", capturedReadable)
	}
	if fi, err := os.Stat(capturedReadable[0]); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("read grant %q is not an existing regular file: %v", capturedReadable[0], err)
	}
}

// Recovery re-uses the same normal entry: after one boundary failure the
// very next launch through the same hook succeeds — nothing is rebuilt and
// no other entry is created.
func TestModelSandboxLaunchSameEntryRecovery1016(t *testing.T) {
	script := issueTestWriteScript(t, "codex", `cat >/dev/null
 echo '{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"recovered reply"}}'
 echo '{"type":"turn.completed"}'`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")

	calls := 0
	orig := sandboxModelArgv
	sandboxModelArgv = func(argv []string, dir, workDir string, writable, readable []string) ([]string, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("simulated sandbox-exec unavailable")
		}
		return argv, nil
	}
	defer func() { sandboxModelArgv = orig }()

	m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 10 * time.Second}
	if _, err := m.invoke(context.Background(), "work_intent", "first probe", modeltools.Handler{}); err == nil {
		t.Fatal("the first launch through a failed boundary must fail")
	}
	reply, err := m.invoke(context.Background(), "work_intent", "second probe", modeltools.Handler{})
	if err != nil || reply != "recovered reply" {
		t.Fatalf("recovery through the same entry failed: reply=%q err=%v", reply, err)
	}
	if calls != 2 {
		t.Fatalf("hook was consulted %d times, want exactly the two normal launches", calls)
	}
}

// Only the wrapped sandbox-exec's own opening sandbox_apply diagnostic is
// an isolation failure. A plain CLI that merely prints "sandbox_apply"
// anywhere in its stderr — or any launch whose argv was never wrapped —
// stays a model failure; other platforms are unchanged (nothing is wrapped).
func TestModelSandboxApplyFailureDiagnostic1016(t *testing.T) {
	script := issueTestWriteScript(t, "codex", `echo 'sandbox_apply: Operation not permitted' >&2
exit 1`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")

	m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 10 * time.Second}
	_, err := m.invoke(context.Background(), "work_intent", "apply probe", modeltools.Handler{})
	if err == nil {
		t.Fatal("a sandbox_apply-printing CLI must still fail the launch")
	}
	if strings.Contains(err.Error(), "文件系统隔离应用失败") {
		t.Fatalf("a plain CLI's stderr was misclassified as an isolation failure: %v", err)
	}
}

func TestModelSandboxApplyClassification1016(t *testing.T) {
	wrapper := "sandbox-exec: sandbox_apply: Operation not permitted\n"
	if !sandboxApplyIsolationFailure("/usr/bin/sandbox-exec", wrapper) {
		t.Fatal("the wrapper's own opening diagnostic is an isolation failure")
	}
	for name, tc := range map[string]struct {
		argv0, stderr string
	}{
		"plain cli":           {"/home/op/bin/codex", wrapper},
		"mid substring":       {"/usr/bin/sandbox-exec", "cli log: sandbox_apply: Operation not permitted\n"},
		"other wrapper error": {"/usr/bin/sandbox-exec", "sandbox-exec: profile invalid: parse error\n"},
		"empty stderr":        {"/usr/bin/sandbox-exec", ""},
	} {
		if sandboxApplyIsolationFailure(tc.argv0, tc.stderr) {
			t.Fatalf("%s was classified as an isolation failure", name)
		}
	}
}
