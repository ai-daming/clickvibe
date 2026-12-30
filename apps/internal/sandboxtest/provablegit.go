package sandboxtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ProvideProvableGit makes the host git resolvable to a real executable file
// on a host whose nested sandbox denies stat of ancestor directories such as
// /usr. Team launches prove the exact executable file of every isolated git
// command through filepath.EvalSymlinks, which lstats each ancestor; a host
// git under such a denied ancestor fails the proof before git starts, so the
// stand-in alone leaves every isolated git command failing. When the nested
// sandbox is not denied, or the PATH git already resolves, this does nothing.
// Otherwise it installs a test-private git launcher that pins GIT_EXEC_PATH
// to the host git's helper directory and execs the real host git: a copied
// Apple shim re-resolves its helpers through xcrun and lands on a path that
// does not exist on the host, breaking every transport command. The launcher
// is proven to run a real repository command before it becomes the fixture.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func ProvideProvableGit(t *testing.T) {
	t.Helper()
	if !nestedSandboxDenied() {
		return
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return
	}
	if _, err := filepath.EvalSymlinks(git); err == nil {
		return
	}
	execOut, err := exec.Command(git, "--exec-path").Output()
	if err != nil {
		t.Fatalf("host git does not report its exec-path: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "gitbin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(dir, "git")
	script := "#!/bin/sh\nGIT_EXEC_PATH=" + shQuote(strings.TrimSpace(string(execOut))) +
		" exec " + shQuote(git) + " \"$@\"\n"
	if err := os.WriteFile(launcher, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Prove the launcher on the ambient default PATH: it must not depend on
	// this process's PATH entries (such as the Apple CLT shim directories a
	// developer shell carries) — GIT_EXEC_PATH pins the helpers and the git
	// path is absolute, so a default PATH suffices.
	const defaultPATH = "/usr/bin:/bin"
	versioned := exec.Command(launcher, "--version")
	versioned.Env = []string{"PATH=" + defaultPATH}
	if out, err := versioned.CombinedOutput(); err != nil {
		t.Fatalf("installed git launcher does not report its version on a default PATH: %v: %s", err, out)
	}
	prove := exec.Command(launcher, "init", "--quiet", filepath.Join(dir, "repo"))
	prove.Env = []string{"PATH=" + defaultPATH}
	if out, err := prove.CombinedOutput(); err != nil {
		t.Fatalf("installed git launcher does not run a real command on a default PATH: %v: %s", err, out)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Logf("using provable git fixture: %s -> %s", git, launcher)
}
