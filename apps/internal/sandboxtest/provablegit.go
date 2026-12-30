package sandboxtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// ProvideProvableGit makes the host git resolvable to a real executable file
// on a host whose nested sandbox denies stat of ancestor directories such as
// /usr. Team launches prove the exact executable file of every isolated git
// command through filepath.EvalSymlinks, which lstats each ancestor; a host
// git under such a denied ancestor fails the proof before git starts, so the
// stand-in alone leaves every isolated git command failing. When the nested
// sandbox is not denied, or the PATH git already resolves, this does nothing.
// Otherwise it copies the real host git into a test-private directory and
// prepends that directory to PATH for the test. On Darwin the copy is
// re-signed ad hoc because the platform kills a copied Apple binary whose
// signature no longer matches. The copied git is proven to run a real
// repository command before it becomes the fixture.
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
	dir := filepath.Join(t.TempDir(), "gitbin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(dir, "git")
	src, err := os.ReadFile(git)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, src, 0o755); err != nil {
		t.Fatal(err)
	}
	sign := exec.Command("/usr/bin/codesign", "-f", "-s", "-", copyPath)
	if out, err := sign.CombinedOutput(); err != nil {
		t.Fatalf("ad-hoc re-sign of copied git failed: %v: %s", err, out)
	}
	if out, err := exec.Command(copyPath, "--version").CombinedOutput(); err != nil {
		t.Fatalf("copied git does not report its version: %v: %s", err, out)
	}
	prove := exec.Command(copyPath, "init", "--quiet", filepath.Join(dir, "repo"))
	if out, err := prove.CombinedOutput(); err != nil {
		t.Fatalf("copied git does not run a real command: %v: %s", err, out)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Logf("using provable git fixture: %s -> %s", git, copyPath)
}
