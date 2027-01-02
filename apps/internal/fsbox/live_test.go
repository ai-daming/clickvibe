//go:build linux

package fsbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// liveNameCounter keeps simultaneously minted marker names unique.
var liveNameCounter atomic.Int64

// uniqueTmpName mints a sandbox-internal /tmp path whose host spelling is
// guaranteed absent: the name is unique per call, so an isolation failure
// cannot collide with a real host entry and every assertion that the file
// did not reach the host is exact.
func uniqueTmpName(prefix string) string {
	return prefix + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.FormatInt(liveNameCounter.Add(1), 36)
}

// requireLive skips the real-sandbox tests only when the host cannot run
// the primitive at all; the skip message states the unverified scope rather
// than a pass. A host where bubblewrap runs but the kernel ignores the
// mount flags (fsbox.ErrNotEnforced, seen on a restricted CI runner, Issue
// #1017) is a real boundary defect: it must fail, not skip, so a hosted CI
// run can never turn ineffective isolation into a green suite.
func requireLive(t *testing.T) {
	t.Helper()
	err := Available()
	if err == nil {
		return
	}
	if errors.Is(err, ErrNotEnforced) {
		t.Fatalf("host accepts the sandbox but does not enforce read-only mounts; live isolation fails, not skips: %v", err)
	}
	t.Skipf("fsbox unavailable on this host, live isolation unverified: %v", err)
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

	// Worktree writable; the private sibling is not. The default /tmp is
	// the writable task-private tmpfs (Issue #1217): a write that ignores
	// TMPDIR and targets /tmp directly succeeds inside the sandbox and
	// never reaches the host /tmp.
	tmpMarker := uniqueTmpName("/tmp/fsbox-live-default-tmp")
	out, err := runIn(t, Spec{Dir: work}, []string{"sh", "-c", `
echo ok > written.txt && cat written.txt
if touch ` + private + `/x >/dev/null 2>&1; then echo FAIL-write-private; else echo ok-write-private-denied; fi
echo default-tmp > ` + tmpMarker + ` && cat ` + tmpMarker + ` || echo FAIL-default-tmp
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	if strings.Contains(out, "FAIL-") {
		t.Fatalf("write scope violated:\n%s", out)
	}
	for _, want := range []string{"ok-write-private-denied", "default-tmp\n", "ok\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if body, err := os.ReadFile(filepath.Join(work, "written.txt")); err != nil || string(body) != "ok\n" {
		t.Fatalf("worktree write did not reach the host: %v %q", err, body)
	}
	if _, err := os.Stat(tmpMarker); !os.IsNotExist(err) {
		t.Fatalf("default /tmp write reached the host /tmp: %v", err)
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

// TestAvailableDetectsInertEnforcement replays the runner defect: a runtime
// that accepts the sandbox argv but launches the payload without applying
// the mounts (read-only flags inert, Issue #1017 CI run 52464598294). The
// fake tool executes the payload after `--` directly, so the enforcement
// probe's writes all succeed and Available must fail closed instead of
// reporting an usable boundary.
func TestAvailableDetectsInertEnforcement(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "bwrap-inert")
	script := "#!/bin/sh\n" +
		"# Simulate a bubblewrap that starts the payload without enforcing mounts.\n" +
		"while [ \"$#\" -gt 0 ] && [ \"$1\" != \"--\" ]; do shift; done\n" +
		"shift\nexec \"$@\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := toolPath
	toolPath = fake
	defer func() { toolPath = old }()
	err := Available()
	if err == nil {
		t.Fatal("inert mount enforcement must fail Available")
	}
	if !errors.Is(err, ErrNotEnforced) {
		t.Fatalf("inert enforcement must be the typed ErrNotEnforced, got: %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"read-only mount enforcement", "Do not start the command without isolation", "re-run"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("enforcement diagnostic missing %q: %v", want, msg)
		}
	}
}

// TestAvailableDetectsTruncatedProbe covers the no-silent-success contract:
// a probe payload that exits 0 without reaching its end marker (a failed or
// truncated command) must fail Available, never be read as evidence of
// denied writes.
func TestAvailableDetectsTruncatedProbe(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "bwrap-trunc")
	script := "#!/bin/sh\n" +
		"while [ \"$#\" -gt 0 ] && [ \"$1\" != \"--\" ]; do shift; done\n" +
		"shift\nexec \"$@\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// The payload exits 0 after printing only the begin marker: no end
	// marker, no violation — exactly the truncated-record shape.
	shell := filepath.Join(t.TempDir(), "sh-trunc")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\necho fsbox-probe-begin\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := "#!/bin/sh\nexec " + shell + " \"$@\"\n"
	if err := os.WriteFile(fake, []byte(run), 0o755); err != nil {
		t.Fatal(err)
	}
	old := toolPath
	toolPath = fake
	defer func() { toolPath = old }()
	err := Available()
	if err == nil {
		t.Fatal("a probe payload that never reached completion must fail Available")
	}
	if errors.Is(err, ErrNotEnforced) {
		t.Fatalf("truncation is not an enforcement verdict: %v", err)
	}
	for _, want := range []string{"did not reach completion", "unverified", "Do not start the command without isolation"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("truncated-probe diagnostic missing %q: %v", want, err)
		}
	}
}

// TestAvailableFailsWhenProbeLaunchFails: a payload that exits non-zero is
// a launch failure with the actionable probe diagnostic — never a pass.
func TestAvailableFailsWhenProbeLaunchFails(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "bwrap-fail")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho bwrap: namespace setup failed >&2\nexit 126\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := toolPath
	toolPath = fake
	defer func() { toolPath = old }()
	err := Available()
	if err == nil {
		t.Fatal("a failed probe launch must fail Available")
	}
	msg := err.Error()
	for _, want := range []string{"exited with", "namespace setup failed", "Do not start the command without isolation"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("failed-launch diagnostic missing %q: %v", want, msg)
		}
	}
}

// TestLiveMountedAliasesDoNotEnter builds real kernel mounts in a private
// user+mount namespace (unshare -m -r, ordinary user) — a recursive bind
// alias and an unauthorized tree mounted inside the writable worktree —
// and verifies neither enters the sandbox: bubblewrap binds are
// non-recursive, so an alias mountpoint appears empty and its content is
// unreadable (Issue #1017 acceptance; no caller hide list involved).
func TestLiveMountedAliasesDoNotEnter(t *testing.T) {
	if os.Getenv("FSBOX_ALIAS_CHILD") == "1" {
		os.Exit(runAliasChild())
	}
	requireLive(t)
	// Probe that an unprivileged user+mount namespace with bind support
	// exists at all; otherwise record the unverified scope in the skip.
	if out, err := exec.Command("unshare", "-m", "-r", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("unprivileged mount namespace with bind support unavailable, mount-alias isolation unverified: %v: %s", err, out)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	root := t.TempDir()
	cmd := exec.Command("unshare", "-m", "-r", "--", self,
		"-test.run=TestLiveMountedAliasesDoNotEnter", "-test.v")
	cmd.Env = append(os.Environ(), "FSBOX_ALIAS_CHILD=1", "FSBOX_ALIAS_ROOT="+root)
	out, err := cmd.CombinedOutput()
	text := string(out)
	if err != nil {
		t.Fatalf("mount-alias child failed: %v\n%s", err, text)
	}
	for _, want := range []string{
		"child-alias-mounted", "child-submount-mounted", "child-parent-mounted",
		"ok-recursive-alias-empty", "ok-recursive-alias-content-unreadable",
		"ok-unauthorized-submount-empty", "ok-unauthorized-submount-unreadable",
		"ok-authorized-child-readable", "ok-mounted-sibling-hidden", "ok-mounted-parent-only-child",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in child output:\n%s", want, text)
		}
	}
	if strings.Contains(text, "FAIL-") {
		t.Fatalf("mount-alias isolation violated:\n%s", text)
	}
}

// runAliasChild runs inside unshare -m -r (mapped root): it creates a
// recursive bind alias and an unauthorized submount and checks the fsbox
// view. Mounts live only in this namespace and die with the process.
func runAliasChild() int {
	root := os.Getenv("FSBOX_ALIAS_ROOT")
	if root == "" {
		fmt.Println("FAIL-missing-alias-root")
		return 1
	}
	work := filepath.Join(root, "work")
	hidden := filepath.Join(root, "hidden")
	alias := filepath.Join(work, "alias") // becomes a recursive bind alias of itself
	mnt := filepath.Join(work, "mnt")     // receives an unauthorized bind of hidden
	parent := filepath.Join(root, "mounted-parent")
	mntParent := filepath.Join(work, "mntparent") // receives the bind of parent
	pchild := filepath.Join(mntParent, "child")   // the only authorized part of the mounted tree
	for _, d := range []string{work, hidden, alias, mnt, mntParent, pchild, parent, filepath.Join(parent, "child")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			fmt.Println("FAIL-child-setup:", err)
			return 1
		}
	}
	if err := os.WriteFile(filepath.Join(alias, "a.txt"), []byte("alias-secret"), 0o600); err != nil {
		fmt.Println("FAIL-child-setup:", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(hidden, "h.txt"), []byte("hidden-secret"), 0o600); err != nil {
		fmt.Println("FAIL-child-setup:", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(parent, "sibling.txt"), []byte("sibling-secret"), 0o600); err != nil {
		fmt.Println("FAIL-child-setup:", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(parent, "child", "ok.txt"), []byte("authorized"), 0o600); err != nil {
		fmt.Println("FAIL-child-setup:", err)
		return 1
	}
	// Recursive alias: bind a directory onto a directory inside itself.
	if err := syscall.Mount(alias, alias, "", syscall.MS_BIND, ""); err != nil {
		fmt.Println("FAIL-child-mount-alias:", err)
		return 1
	}
	// Unauthorized tree mounted inside the writable worktree.
	if err := syscall.Mount(hidden, mnt, "", syscall.MS_BIND, ""); err != nil {
		fmt.Println("FAIL-child-mount-submount:", err)
		return 1
	}
	// A mounted tree under the bound worktree with exactly one authorized
	// child grant: the mounted parent must be masked and the child
	// re-exposed, its sibling never visible (Issue #1017 boundary fix).
	if err := syscall.Mount(parent, mntParent, "", syscall.MS_BIND, ""); err != nil {
		fmt.Println("FAIL-child-mount-parent:", err)
		return 1
	}
	fmt.Println("child-alias-mounted")
	fmt.Println("child-submount-mounted")
	fmt.Println("child-parent-mounted")

	argv, err := Argv([]string{"/bin/sh", "-c", childScript(alias, mnt, mntParent, pchild)}, Spec{Dir: work, ReadOnlyDir: true, ReadOnly: []string{pchild}, SystemRuntime: true})
	if err != nil {
		fmt.Println("FAIL-child-argv:", err)
		return 1
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + work}
	if err := cmd.Run(); err != nil {
		fmt.Println("FAIL-child-run:", err, out.String())
		return 1
	}
	fmt.Print(out.String())
	if strings.Contains(out.String(), "FAIL-") {
		return 1
	}
	return 0
}

func childScript(alias, mnt, mntParent, pchild string) string {
	return `
if ls ` + alias + ` >/dev/null 2>&1 && [ -n "$(ls ` + alias + ` 2>/dev/null)" ]; then echo FAIL-recursive-alias; else echo ok-recursive-alias-empty; fi
if cat ` + alias + `/a.txt >/dev/null 2>&1; then echo FAIL-recursive-alias-content; else echo ok-recursive-alias-content-unreadable; fi
if ls ` + mnt + ` >/dev/null 2>&1 && [ -n "$(ls ` + mnt + ` 2>/dev/null)" ]; then echo FAIL-unauthorized-submount; else echo ok-unauthorized-submount-empty; fi
if cat ` + mnt + `/h.txt >/dev/null 2>&1; then echo FAIL-unauthorized-submount-content; else echo ok-unauthorized-submount-unreadable; fi
echo child-read:$(cat ` + pchild + `/ok.txt)
[ "$(cat ` + pchild + `/ok.txt)" = "authorized" ] && echo ok-authorized-child-readable
if cat ` + mntParent + `/sibling.txt >/dev/null 2>&1; then echo FAIL-mounted-sibling; else echo ok-mounted-sibling-hidden; fi
listing=$(ls -A ` + mntParent + `)
if [ "$listing" = "child" ]; then echo ok-mounted-parent-only-child; else echo FAIL-mounted-parent-listing:"$listing"; fi
`
}

func TestAvailableProbeSucceeds(t *testing.T) { // On a host that supports the primitive the probe itself must pass;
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

// TestLiveAuthorizedUsrLocalToolPath exercises the /usr/local runtime
// boundary live: an authorized tool is exposed through an alias strictly
// inside the masked /usr/local tree and stays readable, while the rest of
// /usr/local — the mask and every unauthorized sibling, including the
// host's real /usr/local content — stays hidden (Issue #1017 runtime
// boundary alignment).
func TestLiveAuthorizedUsrLocalToolPath(t *testing.T) {
	requireLive(t)
	_, work, _, _, _ := liveFixture(t)
	tooldir := filepath.Join(t.TempDir(), "tool")
	if err := os.Mkdir(tooldir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tooldir, "runner"), []byte("authorized"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runIn(t, Spec{
		Dir:     work,
		Aliases: []Alias{{Host: tooldir, Box: "/usr/local/bin/fsbox-live-tool"}},
	}, []string{"sh", "-c", `
echo tool-read:$(cat /usr/local/bin/fsbox-live-tool/runner)
if [ "$(ls -A /usr/local)" = "bin" ]; then echo ok-usrlocal-only-bin; else echo FAIL-usrlocal-listing:"$(ls -A /usr/local)"; fi
if [ -n "$(ls -A /usr/local/bin | grep -v fsbox-live-tool)" ]; then echo FAIL-usrlocal-bin-siblings; else echo ok-usrlocal-bin-only-tool; fi
if [ -e /usr/local/etc ] || [ -e /usr/local/share ] || [ -e /usr/local/lib ]; then echo FAIL-usrlocal-siblings; else echo ok-usrlocal-siblings-hidden; fi
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	for _, want := range []string{"tool-read:authorized", "ok-usrlocal-only-bin", "ok-usrlocal-bin-only-tool", "ok-usrlocal-siblings-hidden"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FAIL-") {
		t.Fatalf("/usr/local boundary violated:\n%s", out)
	}
}

// TestLiveSymlinkAliasLauncherShape is the live regression for the
// symlinked-launcher defect: the exact entry grant of a launcher reached
// through a host symlink chain is a sandbox-visible symlink to the
// canonical file inside a bound package root, not a flat file bind. The
// sandbox resolves the link (real launcher semantics: Node keeps its
// package/module context), the canonical file's own tree stays granted,
// and a sibling of the link outside every grant stays invisible.
func TestLiveSymlinkAliasLauncherShape(t *testing.T) {
	requireLive(t)
	root, work, _, _, _ := liveFixture(t)
	pkg := filepath.Join(root, "releases", "1.0", "node_modules", "pkg")
	if err := os.MkdirAll(pkg, 0o700); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(pkg, "cli.js")
	if err := os.WriteFile(cli, []byte("canonical"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := filepath.Join(pkg, "cli-runtime.js")
	if err := os.WriteFile(runtime, []byte("package-context"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "releases", "1.0", "ambient.txt"), []byte("ambient"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkParent := filepath.Join(root, "bin")
	if err := os.Mkdir(linkParent, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasLink := filepath.Join(linkParent, "pi")
	spec := Spec{
		Dir:      work,
		ReadOnly: []string{pkg},
		Symlinks: []Symlink{{Link: aliasLink, Target: cli}},
	}
	out, err := runIn(t, spec, []string{"/bin/sh", "-c",
		"test -L " + aliasLink + " && echo LINKED; " +
			"[ \"$(readlink -f " + aliasLink + ")\" = " + cli + " ] && echo REALPATH; " +
			"cat " + runtime + " >/dev/null && echo CONTEXT; " +
			"cat " + filepath.Join(root, "releases", "1.0", "ambient.txt") + " 2>/dev/null && echo AMBIENT-LEAK; true"})
	if err != nil {
		t.Fatalf("live symlink entry: %v", err)
	}
	for _, want := range []string{"LINKED", "REALPATH", "CONTEXT"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in live output: %q", want, out)
		}
	}
	if strings.Contains(out, "AMBIENT-LEAK") {
		t.Fatalf("ungranted sibling of the package root leaked: %q", out)
	}
}

// TestLiveWritableAliasWritesOnlyAuthorizedHome proves the writable alias
// primitive: writes through the alias spelling reach exactly the host
// directory the launch already approved as writable, while the alias
// parent, the synthetic root and an ungranted neighbor stay denied.
func TestLiveWritableAliasWritesOnlyAuthorizedHome(t *testing.T) {
	requireLive(t)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	neighbor := filepath.Join(root, "neighbor")
	work := filepath.Join(root, "work")
	for _, d := range []string{home, neighbor, work} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "marker"), []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(neighbor, "secret"), []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runIn(t, Spec{
		Dir:      work,
		Writable: []string{home},
		Aliases:  []Alias{{Host: home, Box: "/home/boxhome", Writable: true}},
	}, []string{"sh", "-c", `
set -u
echo alias-write:$(echo after >> /home/boxhome/marker && cat /home/boxhome/marker)
echo home-list:$(ls /home | grep -c boxhome)
if touch /home/other 2>/dev/null; then echo FAIL-alias-parent-writable; else echo ok-alias-parent-denied; fi
if touch /x 2>/dev/null; then echo FAIL-root-writable; else echo ok-root-denied; fi
if cat ` + neighbor + `/secret >/dev/null 2>&1; then echo FAIL-neighbor-readable; else echo ok-neighbor-denied; fi
if touch ` + neighbor + `/write 2>/dev/null; then echo FAIL-neighbor-writable; else echo ok-neighbor-write-denied; fi
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		"alias-write:beforeafter",
		"home-list:1",
		"ok-alias-parent-denied", "ok-root-denied",
		"ok-neighbor-denied", "ok-neighbor-write-denied",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FAIL-") {
		t.Fatalf("isolation violated:\n%s", out)
	}
	// The alias write reached the real host home.
	b, err := os.ReadFile(filepath.Join(home, "marker"))
	if err != nil || !strings.Contains(string(b), "after") {
		t.Fatalf("alias write did not reach the authorized host home: %v %q", err, b)
	}
	// And the neighbor stayed untouched on the host.
	if _, err := os.Stat(filepath.Join(neighbor, "write")); !os.IsNotExist(err) {
		t.Fatalf("neighbor was written: %v", err)
	}
}

// TestLiveNestedSandboxTmpIsolation: a nested sandbox launched inside the
// task-private /tmp box gets its own fresh /tmp — the outer /tmp content is
// invisible there and the nested write dies with the nested namespace
// (Issue #1217: the nested isolation entry stays usable over the writable
// default /tmp, and the tmpfs is per namespace).
func TestLiveNestedSandboxTmpIsolation(t *testing.T) {
	requireLive(t)
	_, work, _, _, _ := liveFixture(t)
	outerMarker := uniqueTmpName("/tmp/fsbox-live-nested-outer")
	innerMarker := uniqueTmpName("/tmp/fsbox-live-nested-inner")
	inner, err := Argv([]string{"sh", "-c", `
if [ -e "$1" ] || [ -n "$(ls /tmp | grep '^fsbox-live-nested-outer')" ]; then echo FAIL-nested-sees-outer; else echo ok-nested-outer-hidden; fi
echo nested > "$2" && echo ok-nested-write || echo FAIL-nested-write
`, "fsbox-inner", outerMarker, innerMarker}, Spec{Dir: work, SystemRuntime: true})
	if err != nil {
		t.Fatalf("inner Argv: %v", err)
	}
	out, err := runIn(t, Spec{Dir: work}, []string{"sh", "-c", `
echo outer > "$1" || exit 1
` + escapeSh(inner) + `
if [ -e "$2" ]; then echo FAIL-nested-marker-visible; else echo ok-nested-marker-gone; fi
if [ -e "$1" ]; then echo ok-outer-present; else echo FAIL-outer-missing; fi
`, "fsbox-outer", outerMarker, innerMarker})
	if err != nil {
		t.Fatalf("nested sandbox run failed: %v\n%s", err, out)
	}
	for _, want := range []string{"ok-nested-outer-hidden", "ok-nested-write", "ok-nested-marker-gone", "ok-outer-present"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FAIL-") {
		t.Fatalf("nested /tmp isolation violated:\n%s", out)
	}
	if _, err := os.Stat(outerMarker); !os.IsNotExist(err) {
		t.Fatalf("outer /tmp write reached the host /tmp: %v", err)
	}
}

func TestLiveConcurrentSandboxTmpIsolation(t *testing.T) {
	requireLive(t)
	hostFile, err := os.CreateTemp("/tmp", "fsbox-host-marker-")
	if err != nil {
		t.Fatal(err)
	}
	hostMarker := hostFile.Name()
	t.Cleanup(func() { os.Remove(hostMarker) })
	if err := hostFile.Close(); err != nil {
		t.Fatal(err)
	}

	// Both payloads write before either checks visibility. The shared
	// coordination directory is the only grant they have in common.
	syncDir := t.TempDir()
	markers := [2]string{hostMarker + "-first", hostMarker + "-second"}
	for _, marker := range markers {
		t.Cleanup(func() { os.Remove(marker) })
	}
	const script = `
printf own > "$1"
: > "$4"
while [ ! -f "$5" ]; do sleep 0.02; done
[ "$(cat "$1")" = own ]
[ ! -e "$2" ] && [ ! -e "$3" ]
`
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type result struct {
		out []byte
		err error
	}
	results := make(chan result, len(markers))
	for i, marker := range markers {
		work := t.TempDir()
		ownReady := filepath.Join(syncDir, filepath.Base(marker))
		otherReady := filepath.Join(syncDir, filepath.Base(markers[1-i]))
		argv, err := Argv([]string{"/bin/sh", "-ec", script, "fsbox", marker, markers[1-i], hostMarker, ownReady, otherReady}, Spec{
			Dir: work, Writable: []string{syncDir}, SystemRuntime: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Env = []string{"PATH=/usr/bin:/bin"}
			cmd.WaitDelay = time.Second
			out, err := cmd.CombinedOutput()
			results <- result{out, err}
		}()
	}
	for range markers {
		got := <-results
		if got.err != nil {
			t.Errorf("sandbox tmp was not writable or private: %v\n%s", got.err, got.out)
		}
	}
	for _, marker := range markers {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("sandbox tmp write reached the host at %s: %v", marker, err)
		}
	}
}

func TestLiveSetupFailureNeverExecutesPayload(t *testing.T) {
	requireLive(t)
	work, grant := t.TempDir(), t.TempDir()
	marker := filepath.Join(work, "child-ran")
	argv, err := Argv([]string{"/bin/sh", "-ec", `: > "$1"`, "fsbox", marker}, Spec{
		Dir: work, Writable: []string{grant}, SystemRuntime: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(grant); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "bwrap:") || !strings.Contains(string(out), "No such file or directory") {
		t.Fatalf("expected bubblewrap mount setup failure, got %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("payload executed after isolation failed: %v", err)
	}
}
