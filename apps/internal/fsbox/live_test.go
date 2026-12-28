//go:build linux

package fsbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// requireLive skips the real-sandbox tests only when the host cannot run
// the primitive at all; the skip message states the unverified scope rather
// than a pass.
func requireLive(t *testing.T) {
	t.Helper()
	if err := Available(); err != nil {
		t.Skipf("fsbox unavailable on this host, live isolation unverified: %v", err)
	}
}

// runIn runs argv inside the sandbox described by spec and returns the
// combined output and the error, with the sandbox argv on failure.
func runIn(t *testing.T, spec Spec, argv []string) (string, error) {
	t.Helper()
	// A managed launch always carries the system runtime; the tests model
	// that shape.
	spec.SystemRuntime = true
	boxed, err := Argv(argv, spec)
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	var out strings.Builder
	cmd := exec.Command(boxed[0], boxed[1:]...)
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + spec.Dir,
	}
	err = cmd.Run()
	if err != nil {
		return out.String(), errors.New(out.String() + " | " + err.Error() + " | argv: " + strings.Join(boxed, " "))
	}
	return out.String(), nil
}
// liveFixture builds a host tree: a work tree, an unrelated private
// directory with a secret sample, a read-only tool directory with a readable
// helper and a mount-alias style subdirectory to hide.
func liveFixture(t *testing.T) (root, work, private, tool, helper string) {
	t.Helper()
	root = t.TempDir()
	work = filepath.Join(root, "work")
	private = filepath.Join(root, "private")
	tool = filepath.Join(root, "tools")
	for _, d := range []string{work, private, tool} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, "input.txt"), []byte("project"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "secret.txt"), []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	helper = filepath.Join(tool, "helper")
	if err := os.WriteFile(helper, []byte("authorized"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, work, private, tool, helper
}

func TestLiveSyntheticRootHidesUnrelatedDirectories(t *testing.T) {
	requireLive(t)
	_, work, private, tool, helper := liveFixture(t)

	out, err := runIn(t, Spec{Dir: work, ReadOnly: []string{tool}}, []string{"sh", "-c", `
set -u
echo work-listed:$(ls / | tr '\n' ' ')
echo work-read:$(cat input.txt)
echo tool-read:$(cat ` + helper + `)
if ls ` + private + ` >/dev/null 2>&1; then echo FAIL-private-listed; else echo ok-private-not-listed; fi
if cat ` + private + `/secret.txt >/dev/null 2>&1; then echo FAIL-secret-direct; else echo ok-secret-direct; fi
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	for _, want := range []string{"ok-private-not-listed", "ok-secret-direct", "work-read:project", "tool-read:authorized"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FAIL-") {
		t.Fatalf("isolation violated:\n%s", out)
	}
	listing := ""
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "work-listed:") {
			listing = line
		}
	}
	for _, banned := range []string{"private", "tools"} {
		if strings.Contains(listing, banned) {
			t.Fatalf("unrelated %q directory visible in root listing: %s", banned, listing)
		}
	}
}

func TestLiveUnreadableViaSymlinkAndSubprocess(t *testing.T) {
	requireLive(t)
	_, work, private, _, _ := liveFixture(t)
	if err := os.Symlink(private, filepath.Join(work, "leak")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(filepath.Join(work, "leak")) })

	out, err := runIn(t, Spec{Dir: work}, []string{"sh", "-c", `
if cat ` + work + `/leak/secret.txt >/dev/null 2>&1; then echo FAIL-symlink; else echo ok-symlink; fi
if ls ` + work + `/leak/ >/dev/null 2>&1; then echo FAIL-symlink-traverse; else echo ok-symlink-traverse; fi
sh -c 'cat ` + private + `/secret.txt >/dev/null 2>&1 && echo FAIL-subprocess || echo ok-subprocess'
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	for _, want := range []string{"ok-symlink", "ok-symlink-traverse", "ok-subprocess"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "s3cret") {
		t.Fatalf("secret content leaked through symlink:\n%s", out)
	}
}

func TestLiveWriteScope(t *testing.T) {
	requireLive(t)
	_, work, private, _, _ := liveFixture(t)

	// Worktree writable; the private sibling and a host root tmp path are not.
	out, err := runIn(t, Spec{Dir: work}, []string{"sh", "-c", `
echo ok > written.txt && cat written.txt
if touch ` + private + `/x >/dev/null 2>&1; then echo FAIL-write-private; else echo ok-write-private-denied; fi
if touch /tmp/x >/dev/null 2>&1; then echo FAIL-write-tmp; else echo ok-write-tmp-denied; fi
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	if strings.Contains(out, "FAIL-") {
		t.Fatalf("write scope violated:\n%s", out)
	}
	for _, want := range []string{"ok-write-private-denied", "ok-write-tmp-denied", "ok\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if body, err := os.ReadFile(filepath.Join(work, "written.txt")); err != nil || string(body) != "ok\n" {
		t.Fatalf("worktree write did not reach the host: %v %q", err, body)
	}

	// An explicitly granted tmpfs is writable and synthetic (empty).
	out, err = runIn(t, Spec{Dir: work, Tmpfs: []string{"/tmp"}}, []string{"sh", "-c", `
echo tmp-ok > /tmp/x && cat /tmp/x
`})
	if err != nil {
		t.Fatalf("tmpfs run failed: %v", err)
	}
	if !strings.Contains(out, "tmp-ok") {
		t.Fatalf("granted tmpfs not writable:\n%s", out)
	}
}

func TestLiveHideMasksAliasInsideExposedDirectory(t *testing.T) {
	requireLive(t)
	_, work, _, tool, helper := liveFixture(t)
	alias := filepath.Join(tool, "alias")
	if err := os.Mkdir(alias, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alias, "inner"), []byte("hidden"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runIn(t, Spec{Dir: work, ReadOnly: []string{tool}, Hide: []string{alias}}, []string{"sh", "-c", `
echo helper-read:$(cat ` + helper + `)
if ls ` + alias + ` >/dev/null 2>&1 && [ -n "$(ls ` + alias + `)" ]; then echo FAIL-alias-visible; else echo ok-alias-empty; fi
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	if strings.Contains(out, "FAIL-") || !strings.Contains(out, "ok-alias-empty") || !strings.Contains(out, "helper-read:authorized") {
		t.Fatalf("hide behavior wrong:\n%s", out)
	}
}

func TestLiveReadOnlyWorkTree(t *testing.T) {
	requireLive(t)
	_, work, _, _, _ := liveFixture(t)
	out, err := runIn(t, Spec{Dir: work, ReadOnlyDir: true}, []string{"sh", "-c", `
cat input.txt
if touch input.txt >/dev/null 2>&1; then echo FAIL-worktree-writable; else echo ok-worktree-readonly; fi
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	if strings.Contains(out, "FAIL-") || !strings.Contains(out, "ok-worktree-readonly") {
		t.Fatalf("read-only worktree wrong:\n%s", out)
	}
}

func TestLiveDescendantsInheritBoundary(t *testing.T) {
	requireLive(t)
	_, work, private, _, _ := liveFixture(t)
	// A nested shell (not our helper) must inherit the mount namespace: the
	// confinement covers descendants by construction in the kernel.
	out, err := runIn(t, Spec{Dir: work}, []string{"sh", "-c", `
sh -c 'sh -c "cat ` + private + `/secret.txt >/dev/null 2>&1 && echo FAIL-deep-child || echo ok-deep-child"'
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	if strings.Contains(out, "FAIL-") || !strings.Contains(out, "ok-deep-child") {
		t.Fatalf("descendant boundary wrong:\n%s", out)
	}
}

func TestLiveNestedIsolationEntry(t *testing.T) {
	requireLive(t)
	_, work, private, _, _ := liveFixture(t)
	// bwrap exists again inside the sandbox (it is part of the bound system
	// runtime) and can establish a second, narrower box: the nested
	// isolation entry stays usable (Issue #1017 acceptance).
	inner, err := Argv([]string{"sh", "-c", `cat ` + private + `/secret.txt >/dev/null 2>&1 && echo FAIL-nested || echo ok-nested`},
		Spec{Dir: work, SystemRuntime: true})
	if err != nil {
		t.Fatalf("inner Argv: %v", err)
	}
	script := "PATH=/usr/bin:/bin " + escapeSh(inner)
	out, err := runIn(t, Spec{Dir: work, SystemRuntime: true}, []string{"sh", "-c", script})
	if err != nil {
		t.Fatalf("nested sandbox run failed: %v", err)
	}
	if strings.Contains(out, "FAIL-") || !strings.Contains(out, "ok-nested") {
		t.Fatalf("nested isolation wrong:\n%s", out)
	}
}

// escapeSh renders a command array as a quoted shell command.
func escapeSh(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(parts, " ")
}

func TestAvailableDiagnostics(t *testing.T) {
	old := toolPath
	toolPath = "/nonexistent/bwrap"
	defer func() { toolPath = old }()
	err := Available()
	if err == nil || !strings.Contains(err.Error(), "bubblewrap") || !strings.Contains(err.Error(), "re-run") {
		t.Fatalf("missing-tool diagnostic not actionable: %v", err)
	}
}

func TestAvailableProbeSucceeds(t *testing.T) {
	// On a host that supports the primitive the probe itself must pass;
	// the failure text is asserted in TestAvailableDiagnostics.
	old := toolPath
	defer func() { toolPath = old }()
	if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
		t.Skip("/usr/bin/bwrap absent on this host; probe untested")
	}
	toolPath = "/usr/bin/bwrap"
	if err := Available(); err != nil {
		t.Fatalf("Available probe failed on a bubblewrap host: %v", err)
	}
}
