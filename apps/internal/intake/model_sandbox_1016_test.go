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

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"testing"
	"time"
)

func TestModelSandboxGrantCollections1016(t *testing.T) {
	dir := t.TempDir()
	call := &captureCall{dir: filepath.Join(dir, "spool")}
	state := filepath.Join(dir, "cli-state", "codex")

	writable := modelSandboxWritable(dir, state, call)
	if len(writable) != 3 || writable[0] != dir || writable[1] != state || writable[2] != call.dir {
		t.Fatalf("writable grants = %v, want temp dir, private state and call spool", writable)
	}
	if got := modelSandboxWritable(dir, "", nil); len(got) != 1 || got[0] != dir {
		t.Fatalf("writable grants without state/call = %v, want only the temp dir", got)
	}

	// Read grants: ONLY the resolved executable's real directory and the
	// work dir — ambient controlled-PATH entries are never granted, because
	// sanitizing their syntax does not authorize their content.
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	ambient := filepath.Join(dir, "ambient-tool-dir")
	if err := os.MkdirAll(ambient, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "bin", "codex")
	grants := modelSandboxReadable(exe, dir)
	want := map[string]bool{
		filepath.Join(dir, "bin"): false,
		dir:                       false,
	}
	for _, g := range grants {
		if _, ok := want[g]; !ok {
			t.Fatalf("unexpected read grant %q (grants=%v) — ambient dir %q must not be granted", g, grants, ambient)
		}
		want[g] = true
	}
	for g, seen := range want {
		if !seen {
			t.Fatalf("missing expected read grant %q (grants=%v)", g, grants)
		}
	}
	if len(grants) != len(want) {
		t.Fatalf("read grants not deduplicated: %v", grants)
	}

	// Grant candidates resolve through the shared helper: a symlinked
	// candidate resolves to its real location, never the link; the
	// filesystem root and non-directories grant nothing.
	link := filepath.Join(dir, "link")
	target := filepath.Join(dir, "real-target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	if real, ok := sandboxReadCandidate(link); !ok || real != target {
		t.Fatalf("symlinked candidate resolved to %q (%v), want %q", real, ok, target)
	}
	if _, ok := sandboxReadCandidate(exe); ok {
		t.Fatalf("non-directory %q was accepted as a grant candidate", exe)
	}
	if _, ok := sandboxReadCandidate(string(filepath.Separator)); ok {
		t.Fatal("filesystem root was accepted as a grant candidate")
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
	// only read grants are the resolved executable directory and that cwd.
	if capturedWorkDir != capturedDir {
		t.Fatalf("work dir = %q, want the per-call temp dir %q", capturedWorkDir, capturedDir)
	}
	for _, r := range capturedReadable {
		if r != capturedDir && r != capturedReadable[0] {
			t.Fatalf("unexpected read grant %q (all=%v) — only the exe dir and the cwd may be granted", r, capturedReadable)
		}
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

// A wrapper sandbox_apply failure at exec time is reported as an isolation
// failure naming the non-start and the same-entry recovery — not as a
// generic CLI crash.
func TestModelSandboxApplyFailureDiagnostic1016(t *testing.T) {
	script := issueTestWriteScript(t, "codex", `echo 'sandbox_apply: Operation not permitted' >&2
exit 1`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")

	m := &modelRunner{argv: []string{script, "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}, timeout: 10 * time.Second}
	_, err := m.invoke(context.Background(), "work_intent", "apply probe", modeltools.Handler{})
	if err == nil {
		t.Fatal("a sandbox_apply failure must fail the launch")
	}
	if !strings.Contains(err.Error(), "文件系统隔离应用失败") || !strings.Contains(err.Error(), "未启动") {
		t.Fatalf("sandbox_apply failure does not name the isolation and non-start: %v", err)
	}
}
