//go:build windows

package team

// Issue #1167 regression tests: an NTFS 8.3 short path names the same real,
// non-reparse directory as its long form and must pass the sandbox path
// validation as its canonical long path, while a genuine symlink, junction
// or other reparse point in the path or any ancestor stays refused and a
// lookup failure fails closed.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// windowsShortPath returns the 8.3 short alias of an existing path. It skips
// the test when the volume has 8.3 name generation disabled, because then
// the short form does not exist and the alias behavior is not observable.
func windowsShortPath(t *testing.T, long string) string {
	t.Helper()
	ptr, err := windows.UTF16PtrFromString(long)
	if err != nil {
		t.Fatalf("UTF16PtrFromString %s: %v", long, err)
	}
	buf := make([]uint16, windows.MAX_PATH)
	n, err := windows.GetShortPathName(ptr, &buf[0], uint32(len(buf)))
	if err != nil {
		t.Fatalf("GetShortPathName %s: %v", long, err)
	}
	if int(n) > len(buf) {
		buf = make([]uint16, n)
		n, err = windows.GetShortPathName(ptr, &buf[0], uint32(len(buf)))
		if err != nil {
			t.Fatalf("GetShortPathName %s: %v", long, err)
		}
	}
	short := windows.UTF16ToString(buf[:n])
	if short == long {
		t.Skipf("8.3 short name generation is disabled for %s, the alias path cannot be constructed", long)
	}
	if !strings.ContainsAny(short, "~") {
		t.Skipf("volume returned a long name for %s (%q), the alias path cannot be constructed", long, short)
	}
	return short
}

func TestWindowsSandboxShortPathAliasAccepted(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "work-long-name-dir")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatalf("mkdir work directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(real, "payload.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	short := windowsShortPath(t, real)
	// The oracle must be independent of the code under test: EvalSymlinks is
	// the Go standard library's canonical long-path form. filepath.Clean(real)
	// is not enough because t.TempDir inherits TEMP unchanged and on hosts
	// whose %TEMP% is itself an 8.3 short path the fixture string embeds
	// short ancestors, which would make these assertions flakily reject a
	// correct implementation.
	canonical, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatalf("canonical long path for %s: %v", real, err)
	}

	layout, err := sandboxPaths([]string{"tool"}, short, []string{short})
	if err != nil {
		t.Fatalf("sandboxPaths must accept a genuine 8.3 short path, got %v", err)
	}
	if got, want := layout.dir, canonical; got != want {
		t.Fatalf("sandbox dir = %q, want the canonical long path %q", got, want)
	}
	if len(layout.writable) == 0 || layout.writable[0] != canonical {
		t.Fatalf("sandbox writable = %v, want [%q]", layout.writable, canonical)
	}
}

// The same 8.3 alias must pass when it arrives only through the explicit
// writable argument, with an ordinary long working directory, so the alias
// handling is proven independently of the working dir input.
func TestWindowsSandboxShortPathAliasWritableArgAccepted(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "grant-long-name-dir")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatalf("mkdir grant directory: %v", err)
	}
	short := windowsShortPath(t, real)
	canonical, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatalf("canonical long path for %s: %v", real, err)
	}
	// Pass a canonical long working directory so the test stays valid on
	// hosts whose %TEMP% is itself an 8.3 short path; the alias under test
	// is then isolated to the explicit writable argument.
	work, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("canonical long path for %s: %v", base, err)
	}

	layout, err := sandboxPaths([]string{"tool"}, work, []string{short})
	if err != nil {
		t.Fatalf("sandboxPaths must accept an 8.3 short path passed only as a writable root, got %v", err)
	}
	if len(layout.writable) == 0 || layout.writable[0] != canonical {
		t.Fatalf("sandbox writable = %v, want [%q]", layout.writable, canonical)
	}
}

// A reparse point named only through the explicit writable argument must be
// refused even though the working directory is an ordinary directory.
func TestWindowsSandboxReparseWritableArgRejected(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real-target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	junction := filepath.Join(t.TempDir(), "junction-grant")
	makeJunction(t, junction, target)
	work := filepath.Join(t.TempDir(), "ordinary-work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatalf("mkdir ordinary work dir: %v", err)
	}

	_, err := sandboxPaths([]string{"tool"}, work, []string{junction})
	if err == nil {
		t.Fatal("sandboxPaths must reject a junction passed only as a writable root, got nil error")
	}
	if !strings.Contains(err.Error(), "resolves through symlink") {
		t.Errorf("junction writable-root rejection must name the reparse resolution, got %v", err)
	}
}

// A missing path must fail closed deterministically before any Stat or
// symlink resolution, without depending on junctions, symlinks or the
// volume's 8.3 name generation.
func TestWindowsSandboxMissingPathFailClosed(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "does-not-exist")
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("fixture path must be missing before the call, stat err %v", err)
	}

	if _, err := sandboxPaths([]string{"tool"}, missing, nil); err == nil {
		t.Fatal("sandboxPaths must fail closed for a missing sandbox dir, got nil error")
	} else if !strings.Contains(err.Error(), "sandbox path") {
		t.Errorf("missing sandbox dir must fail closed at the component lookup, got %v", err)
	}
	if _, err := sandboxPaths([]string{"tool"}, base, []string{missing}); err == nil {
		t.Fatal("sandboxPaths must fail closed for a missing writable root, got nil error")
	} else if !strings.Contains(err.Error(), "sandbox path") {
		t.Errorf("missing writable root must fail closed at the component lookup, got %v", err)
	}
}

func TestWindowsSandboxReparseRootRejected(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real-target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	junction := filepath.Join(t.TempDir(), "junction-root")
	makeJunction(t, junction, target)

	_, err := sandboxPaths([]string{"tool"}, junction, []string{junction})
	if err == nil {
		t.Fatal("sandboxPaths must reject a directory junction as the sandbox dir, got nil error")
	}
	if !strings.Contains(err.Error(), "reparse") {
		t.Errorf("junction rejection must name the reparse resolution, got %v", err)
	}
}

func TestWindowsSandboxReparseAncestorRejected(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real-target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	ancestor := filepath.Join(t.TempDir(), "ancestor-junction")
	makeJunction(t, ancestor, target)
	under := filepath.Join(ancestor, "under")
	if err := os.Mkdir(under, 0o700); err != nil {
		t.Fatalf("mkdir under junction: %v", err)
	}

	_, err := sandboxPaths([]string{"tool"}, under, []string{under})
	if err == nil {
		t.Fatal("sandboxPaths must reject a writable directory whose ancestor is a junction, got nil error")
	}
	if !strings.Contains(err.Error(), "reparse") {
		t.Errorf("ancestor junction rejection must name the reparse resolution, got %v", err)
	}
}

func TestWindowsSandboxSymlinkRejected(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "real-target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link-to-target")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("creating a real symlink needs developer mode or administrator privilege: %v", err)
	}

	_, err := sandboxPaths([]string{"tool"}, link, []string{link})
	if err == nil {
		t.Fatal("sandboxPaths must reject a real symlink as the sandbox dir, got nil error")
	}
	if !strings.Contains(err.Error(), "reparse") {
		t.Errorf("symlink rejection must name the reparse resolution, got %v", err)
	}
}

func TestProbeMXCContainerShortPathWorkAccepted(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Skipf("wxc-exec.exe not installed on this host, the real container probe cannot run: %v", err)
	}
	short := windowsShortPath(t, t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := ProbeMXCContainer(ctx, short); err != nil {
		t.Fatalf("ProbeMXCContainer with an 8.3 short work path must pass, got %v", err)
	}
}
