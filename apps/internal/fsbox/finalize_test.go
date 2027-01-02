//go:build linux

package fsbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// finalRemountTargets returns the destinations of the trailing read-only
// finalization remounts (the segment after the last bind and before "--").
func finalRemountTargets(t *testing.T, argv []string) []string {
	t.Helper()
	last := -1
	for i, a := range argv {
		if a == "--remount-ro" {
			last = i
			break
		}
	}
	if last < 0 {
		t.Fatalf("no --remount-ro finalization: %v", argv)
	}
	var out []string
	for i := last; i < len(argv) && argv[i] != "--"; i++ {
		if argv[i] == "--remount-ro" && i+1 < len(argv) {
			out = append(out, argv[i+1])
		}
	}
	return out
}

// TestArgvFinalRemountReadOnlyFinalization: the synthetic root and every
// empty mask are remounted read-only after all mounts; granted tmpfs mounts
// and /dev/shm are never remounted.
func TestArgvFinalRemountReadOnlyFinalization(t *testing.T) {
	dir := t.TempDir()
	argv, err := Argv([]string{"sh"}, Spec{
		Dir:           dir,
		SystemRuntime: true,
		Tmpfs:         []string{"/tmp", "/scratch"},
	})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	targets := finalRemountTargets(t, argv)
	if !slices.Contains(targets, "/") {
		t.Fatalf("synthetic root not remounted read-only: %v", argv)
	}
	for _, want := range []string{"/usr/local", "/etc/ssl/private"} {
		if !slices.Contains(targets, want) {
			t.Fatalf("mask %q not remounted read-only: %v", want, argv)
		}
	}
	// The finalization must come after every bind and mask and before --.
	sep := findArgvIndex(argv, "--")
	for _, a := range []string{"--bind", "--ro-bind", "--tmpfs"} {
		for i := 1; i < len(argv); i++ {
			if argv[i] == a && i > sep {
				t.Fatalf("%s after finalization separator: %v", a, argv)
			}
		}
	}
	// Granted tmpfs mounts keep write authority.
	for _, grantedPath := range []string{"/tmp", "/scratch", "/dev/shm"} {
		if slices.Contains(targets, grantedPath) {
			t.Fatalf("granted tmpfs %q remounted read-only: %v", grantedPath, argv)
		}
	}
	if hasDup(targets) {
		t.Fatalf("duplicate remount targets: %v", targets)
	}
}

func hasDup(s []string) bool {
	seen := map[string]bool{}
	for _, v := range s {
		if seen[v] {
			return true
		}
		seen[v] = true
	}
	return false
}

// TestArgvFinalRemountDefaultTmpStaysWritable: the default /tmp mount is
// the writable task-private tmpfs (Issue #1217) — provided by the primitive
// when the caller does not list it and kept writable either way — so the
// read-only finalization never touches it. /dev/shm stays writable too,
// and the synthetic root is still remounted exactly once.
func TestArgvFinalRemountDefaultTmpStaysWritable(t *testing.T) {
	for _, spec := range []Spec{
		{Dir: t.TempDir(), SystemRuntime: true},
		{Dir: t.TempDir(), SystemRuntime: true, Tmpfs: []string{"/tmp"}},
	} {
		argv, err := Argv([]string{"sh"}, spec)
		if err != nil {
			t.Fatalf("Argv(%+v): %v", spec, err)
		}
		targets := finalRemountTargets(t, argv)
		for _, d := range targets {
			if d == "/tmp" || d == "/dev/shm" {
				t.Fatalf("writable task-private mount %q remounted read-only: %v", d, argv)
			}
		}
		if !slices.Contains(targets, "/") {
			t.Fatalf("synthetic root not remounted read-only: %v", argv)
		}
	}
}

// TestArgvFinalRemountAfterRebinds: the final remount of a masked tree
// comes after the re-applied child grants, so the child binds are already
// mounted when their mask turns read-only.
func TestArgvFinalRemountAfterRebinds(t *testing.T) {
	work := t.TempDir()
	mnt := filepath.Join(work, "mnt")
	child := filepath.Join(mnt, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	table := "1 0 8:1 / / rw - ext4 - rw\n" +
		"2 1 8:1 /x " + mnt + " rw - ext4 - rw\n"
	path := filepath.Join(work, "mountinfo")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	defer func() { mountinfoPath = old }()
	argv, err := Argv([]string{"sh"}, Spec{Dir: t.TempDir(), ReadOnly: []string{work, child}})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	maskIdx := -1
	for i, a := range argv {
		if a == mnt && argv[i-1] == "--tmpfs" {
			maskIdx = i
		}
	}
	rebindIdx := -1
	for i := 1; i < len(argv); i++ {
		if argv[i] == child && argv[i-1] == "--ro-bind" {
			rebindIdx = i
		}
	}
	finalIdx := -1
	for i, a := range argv {
		if a == "--remount-ro" && i+1 < len(argv) && argv[i+1] == mnt {
			finalIdx = i
		}
	}
	if maskIdx < 0 || rebindIdx < 0 || finalIdx < 0 {
		t.Fatalf("missing mask, re-bind or mask remount: %v", argv)
	}
	if !(rebindIdx < finalIdx) {
		t.Fatalf("child re-bind must precede the final mask remount: %v", argv)
	}
}

// TestLiveSyntheticRootAndAncestorsReadOnly replays the live failure that
// surfaced the defect: with only an exact read-only file bound, a write to
// the synthetic root (`touch /x`) and to a synthetic mountpoint ancestor
// (the parent directories bubblewrap creates for the bind destination) both
// succeeded. After the final read-only remount both are denied, while the
// truly authorized writable worktree, granted tmpfs mounts and /dev/shm
// stay writable.
func TestLiveSyntheticRootAndAncestorsReadOnly(t *testing.T) {
	requireLive(t)
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	roFile := filepath.Join(root, "config.cfg")
	if err := os.WriteFile(roFile, []byte("authorized"), 0o600); err != nil {
		t.Fatal(err)
	}
	inner, err := Argv([]string{"sh", "-c", "echo ok-nested"}, Spec{Dir: work, SystemRuntime: true})
	if err != nil {
		t.Fatalf("inner Argv: %v", err)
	}
	// A second read-only bind at a fixed box path outside /tmp: its
	// destination ancestors live on the read-only synthetic root, which is
	// where the mountpoint-ancestor denial is checked now that the canary's
	// own parent sits inside the writable task-private /tmp (Issue #1217).
	outsideBox := "/opt/fsbox-live-canary"
	out, err := runIn(t, Spec{
		Dir:      work,
		ReadOnly: []string{roFile},
		Aliases:  []Alias{{Host: roFile, Box: outsideBox}},
		Tmpfs:    []string{"/scratch"},
	}, []string{"sh", "-c", `
echo read-cfg:$(cat ` + roFile + `)
echo read-alias:$(cat ` + outsideBox + `)
if echo x >> ` + roFile + ` 2>/dev/null; then echo FAIL-ro-write; else echo ok-ro-denied; fi
if touch /x 2>/dev/null; then echo FAIL-root-write; else echo ok-root-denied; fi
if touch /home 2>/dev/null; then echo FAIL-root-ancestor-home; else echo ok-home-denied; fi
d=$(dirname ` + outsideBox + `); if touch "$d/probe" 2>/dev/null; then echo FAIL-mountpoint-ancestor; else echo ok-ancestor-denied; fi
if touch /usr/local/x 2>/dev/null; then echo FAIL-mask-write; else echo ok-mask-denied; fi
if touch /usr/local/deep/probe 2>/dev/null; then echo FAIL-mask-deep; else echo ok-mask-deep-denied; fi
touch /scratch/marker && echo ok-tmpfs-write || echo FAIL-tmpfs
touch /dev/shm/marker && echo ok-shm-write || echo FAIL-shm
echo "work-$(date +%s)" > out.txt && echo ok-work-write || echo FAIL-work
` + "PATH=/usr/bin:/bin " + escapeSh(inner)})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	for _, want := range []string{
		"read-cfg:authorized", "read-alias:authorized", "ok-ro-denied", "ok-root-denied", "ok-home-denied",
		"ok-ancestor-denied", "ok-mask-denied", "ok-mask-deep-denied", "ok-tmpfs-write", "ok-shm-write",
		"ok-work-write", "ok-nested",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FAIL-") {
		t.Fatalf("write scope expanded beyond grants:\n%s", out)
	}
	// The established writes reached the host: the worktree file (the
	// durable proof; tmpfs content is synthetic) exists outside the sandbox.
	if _, err := os.Stat(filepath.Join(work, "out.txt")); err != nil {
		t.Fatalf("worktree write did not reach the host: %v", err)
	}
}

// TestLiveSymlinksSurviveReadOnlyFinalization: synthetic symlinks are
// assembled on the still-writable root during setup and must resolve after
// the final read-only remount, while the root itself stays read-only.
func TestLiveSymlinksSurviveReadOnlyFinalization(t *testing.T) {
	requireLive(t)
	root := t.TempDir()
	work := filepath.Join(root, "work")
	ro := filepath.Join(root, "ro")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ro, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(ro, "runner")
	if err := os.WriteFile(target, []byte("authorized"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runIn(t, Spec{
		Dir:      work,
		ReadOnly: []string{target},
		Symlinks: []Symlink{{Target: target, Link: "/usr/local/bin/tool"}},
	}, []string{"sh", "-c", `
echo link-read:$(cat /usr/local/bin/tool)
if touch /x 2>/dev/null; then echo FAIL-root-write; else echo ok-root-denied; fi
`})
	if err != nil {
		t.Fatalf("sandbox run failed: %v", err)
	}
	for _, want := range []string{"link-read:authorized", "ok-root-denied"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
}
