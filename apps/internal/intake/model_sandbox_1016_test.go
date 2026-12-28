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
	"runtime"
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

	// Read grants: the resolved executable plus the effective symlink
	// targets of the state manifest — never a parent directory, an ambient
	// PATH entry, the work dir, or a private copy's host source.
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
	grants := modelSandboxReadable(exe, "", "")
	if len(grants) != 1 || grants[0] != exe {
		t.Fatalf("read grants = %v, want exactly the resolved executable %q — its parent dir must not be granted", grants, exe)
	}
	if got := modelSandboxReadable("", "", ""); got != nil {
		t.Fatalf("empty executable granted %v", got)
	}
	if got := modelSandboxReadable("", "nobody", state); len(got) != 0 {
		t.Fatalf("unsupported CLI granted %v", got)
	}

	// A symlinked manifest item grants exactly the trusted config-source
	// entry (CODEX_HOME) — the state directory's own contents never decide a
	// grant; a type mismatch (file item linked at a directory) authorizes
	// nothing, and a directory item keeps only that single directory's
	// original scope.
	host := filepath.Join(dir, "host-codex")
	t.Setenv("CODEX_HOME", host)
	if err := os.MkdirAll(host, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(rel string, dirItem bool) string {
		p := filepath.Join(host, rel)
		if dirItem {
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	auth := write("auth.json", false)
	skills := write("skills", true)
	deep := filepath.Join(skills, "nested", "secret.txt")
	if err := os.MkdirAll(filepath.Dir(deep), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deep, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(auth, filepath.Join(state, "auth.json")); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	if err := os.Symlink(skills, filepath.Join(state, "skills")); err != nil {
		t.Fatal(err)
	}
	authReal, aerr := filepath.EvalSymlinks(auth)
	if aerr != nil {
		t.Fatal(aerr)
	}
	skillsReal, serr := filepath.EvalSymlinks(skills)
	if serr != nil {
		t.Fatal(serr)
	}
	grants = modelSandboxReadable(exe, intakeNativeCodex, state)
	if len(grants) != 3 || grants[0] != exe || grants[1] != authReal || grants[2] != skillsReal {
		t.Fatalf("read grants = %v, want exe + trusted auth.json file + skills dir only", grants)
	}
	// A file manifest item whose link target is a directory is never
	// promoted (the link no longer matches the trusted file entry).
	if err := os.Remove(filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(skills, filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if got := cliStateLinkGrants(intakeNativeCodex, state); len(got) != 1 || got[0] != skillsReal {
		t.Fatalf("file-item→directory mismatch granted %v, want only the skills dir", got)
	}
	// A broken symlink grants nothing.
	if err := os.Remove(filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(host, "gone.json"), filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if got := cliStateLinkGrants(intakeNativeCodex, state); len(got) != 1 {
		t.Fatalf("broken symlink produced grants %v", got)
	}
	// A link whose real target no longer equals the trusted source entry —
	// a planted link from the writable state or a changed source — grants
	// nothing, and never the planted target's scope.
	outsider := filepath.Join(dir, "outside", "secret.json")
	if err := os.MkdirAll(filepath.Dir(outsider), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsider, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"auth.json", "skills"} {
		if err := os.Remove(filepath.Join(state, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsider, filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsider, filepath.Join(state, "skills")); err != nil {
		t.Fatal(err)
	}
	if got := cliStateLinkGrants(intakeNativeCodex, state); len(got) != 0 {
		t.Fatalf("planted off-source links granted %v, want nothing (and never %q)", got, outsider)
	}
	// Restoring the exact expected links re-authorizes the trusted entries —
	// the link is a presence/match filter, the controlled source decides.
	if err := os.Remove(filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(state, "skills")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(authReal, filepath.Join(state, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(skillsReal, filepath.Join(state, "skills")); err != nil {
		t.Fatal(err)
	}
	got := cliStateLinkGrants(intakeNativeCodex, state)
	if len(got) != 2 || got[0] != authReal || got[1] != skillsReal {
		t.Fatalf("restored links granted %v, want the trusted source entries", got)
	}
}

// The hook sits on the normal launch path: when the platform boundary
// cannot be established the model never starts and the diagnostic names
// the isolation cause; recovery re-uses the same entry.
// Private copies and env-login replacements grant nothing: Pi's copied
// auth.json/settings.json live inside the writable stateDir already, and a
// Claude settings.json replaced by an env-login private copy must not pull
// its host source back into the read boundary. Only genuinely linked
// manifest entries (here Pi's models.json) produce host grants.
func TestModelSandboxPrivateCopiesNotGranted1016(t *testing.T) {
	piHost := t.TempDir()
	state := filepath.Join(t.TempDir(), "cli-pi")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"auth.json", "settings.json"} {
		if err := os.WriteFile(filepath.Join(state, name), []byte("private"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	models := filepath.Join(piHost, "models.json")
	if err := os.WriteFile(models, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", piHost)
	if err := os.Symlink(models, filepath.Join(state, "models.json")); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	modelsReal, merr := filepath.EvalSymlinks(models)
	if merr != nil {
		t.Fatal(merr)
	}
	if got := cliStateLinkGrants(intakeNativePi, state); len(got) != 1 || got[0] != modelsReal {
		t.Fatalf("Pi private copies granted %v, want only the linked models.json %q", got, modelsReal)
	}

	claudeState := filepath.Join(t.TempDir(), "cli-claude")
	if err := os.MkdirAll(claudeState, 0o700); err != nil {
		t.Fatal(err)
	}
	// An env-login replacement is a plain private copy: it grants nothing
	// even when the host source still exists.
	if err := os.WriteFile(filepath.Join(claudeState, "settings.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeHost := t.TempDir()
	creds := filepath.Join(claudeHost, ".credentials.json")
	if err := os.WriteFile(creds, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHost)
	if err := os.Symlink(creds, filepath.Join(claudeState, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	credsReal, cerr := filepath.EvalSymlinks(creds)
	if cerr != nil {
		t.Fatal(cerr)
	}
	if got := cliStateLinkGrants(intakeNativeClaude, claudeState); len(got) != 1 || got[0] != credsReal {
		t.Fatalf("env-login-replaced settings granted %v, want only .credentials.json %q", got, credsReal)
	}
}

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
	// Grant collection is darwin-only (#1016 F1): on darwin the only
	// explicit read grant is the real-resolved executable itself as an
	// existing regular file; non-darwin passes no grants at all through the
	// passthrough boundary. The cwd arrives through the sandbox's dir
	// argument, never as a duplicate read grant.
	if capturedWorkDir != capturedDir {
		t.Fatalf("work dir = %q, want the per-call temp dir %q", capturedWorkDir, capturedDir)
	}
	if len(capturedReadable) != 1 && runtime.GOOS == "darwin" || len(capturedReadable) != 0 && runtime.GOOS != "darwin" {
		t.Fatalf("read grants = %v, want exactly the resolved executable on darwin and none elsewhere", capturedReadable)
	}
	if runtime.GOOS != "darwin" {
		return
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

// #1016 F1 follow-up: grant collection is darwin-only. The default
// (non-darwin) hook performs no host grant collection at all — no
// executable re-resolution and no trusted link metadata reads — because
// the passthrough boundary ignores the readable argument entirely.
func TestModelSandboxReadGrantsPlatformDefault1016(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("the darwin override collects grants; only the default is platform-neutral")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "codex")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	grants, err := modelSandboxReadGrants(exe, intakeNativeCodex, filepath.Join(dir, "state"))
	if err != nil {
		t.Fatalf("non-darwin grant collection failed: %v", err)
	}
	if len(grants) != 0 {
		t.Fatalf("non-darwin model path collected host grants %v, want none", grants)
	}
}

// A file-typed manifest entry grants nothing unless the trusted source
// entry is a regular file: a FIFO (or any other non-regular file) in the
// controlled source never becomes a read grant.
func TestModelSandboxFileEntryRequiresRegularFile1016(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(dir, "host-codex")
	t.Setenv("CODEX_HOME", host)
	if err := os.MkdirAll(host, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(host, "auth.json"), 0o600); err != nil {
		t.Skip("FIFOs unavailable: ", err)
	}
	state := filepath.Join(dir, "cli-state", "codex")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(host, "auth.json"), filepath.Join(state, "auth.json")); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	if got := cliStateLinkGrants(intakeNativeCodex, state); len(got) != 0 {
		t.Fatalf("non-regular file manifest entry granted %v, want nothing", got)
	}
}
