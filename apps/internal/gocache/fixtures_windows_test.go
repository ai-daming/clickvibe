//go:build windows

package gocache

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// testSpecial creates a special (non-regular) file at path: on Windows a
// plain directory stands in for the Unix FIFO. The marker and lease
// validation paths must refuse it without following it.
func testSpecial(path string) error {
	return os.Mkdir(path, 0o600)
}

// specialMode reports whether the Lstat'd entry is the special file kind
// created by testSpecial on this platform.
func specialMode(fi os.FileInfo) bool {
	return fi.IsDir()
}

// testLinkCount returns the hard link count of the Lstat'd entry.
func testLinkCount(t *testing.T, path string, fi os.FileInfo) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		t.Fatal(err)
	}
	return int(info.NumberOfLinks)
}

var (
	modkernel32              = windows.NewLazySystemDLL("kernel32.dll")
	procGetHandleInformation = modkernel32.NewProc("GetHandleInformation")
)

// testLeaseNoInherit verifies the lease handle is not inheritable:
// clearing the flag leaks the lock into every future child of the whole
// process.
func testLeaseNoInherit(t *testing.T, f *os.File) {
	t.Helper()
	var flags uint32
	r, _, err := procGetHandleInformation.Call(f.Fd(), uintptr(unsafe.Pointer(&flags)))
	if r == 0 {
		t.Fatal(err)
	}
	if flags&windows.HANDLE_FLAG_INHERIT != 0 {
		t.Fatal("the lease handle must not be inheritable: inheritable handles leak the lock process-wide")
	}
}

// testExclusiveBlocked verifies an exclusive acquirer through other is
// blocked by the shared lease: the native probe must fail with a lock
// violation, never succeed or fail for another reason.
func testExclusiveBlocked(t *testing.T, other *os.File) {
	t.Helper()
	err := windows.LockFileEx(windows.Handle(other.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if err == nil {
		t.Fatal("an exclusive acquirer must be blocked by the shared lease")
	}
	if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		t.Fatalf("the exclusive probe must fail with a lock violation: %v", err)
	}
}

// testSymlink creates a link as the tests' only link primitive. Windows
// refuses symlinks to ordinary users, so every case uses an NTFS directory
// junction instead: real directory targets are kept, and file or relative
// targets fall back to a temporary directory as the reparse target. No
// system setting is changed.
func testSymlink(t *testing.T, target, name string) {
	t.Helper()
	real := target
	if !filepath.IsAbs(target) {
		real = t.TempDir()
	} else if fi, err := os.Lstat(target); err == nil && fi.Mode().IsRegular() {
		real = t.TempDir()
	}
	cmd := exec.Command("cmd", "/d", "/c", "mklink", "/J", filepath.Base(name), real)
	cmd.Dir = filepath.Dir(name)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s: %v: %s", name, real, err, out)
	}
}

// dEntryInnerFile names the executable inside a "-d" cache entry written
// by dirEntry: on Windows executables carry an .exe suffix.
func dEntryInnerFile(string) string {
	return "program.exe"
}

// cvCheckProgramName is the program-name file the program-name "-d"
// entry tests use.
const cvCheckProgramName = "cv-check-1.2.3.exe"

// dirEntry writes a real Go "-d" cache entry: a directory holding exactly
// one executable file. It reuses programNameDEntry so the entry's content
// and SHA256-derived directory differ between shards.
func dirEntry(t *testing.T, l Layout, shard string, age time.Duration, size int) string {
	t.Helper()
	return programNameDEntry(t, l, dEntryInnerFile(shard), strings.Repeat(shard[:1], size), age)
}

func TestConcurrentWindowsLeaseCreation(t *testing.T) {
	l := tempCache(t)
	old := entry(t, l, "ab", 15*24*time.Hour, 23)
	type acquired struct {
		lease *Lease
		err   error
	}
	const count = 4
	start := make(chan struct{})
	results := make(chan acquired, count)
	for range count {
		go func() { <-start; lease, err := l.SharedLease(); results <- acquired{lease, err} }()
	}
	close(start)
	var held []*Lease
	for range count {
		got := <-results
		if got.err != nil {
			t.Errorf("acquire shared lease: %v", got.err)
			continue
		}
		held = append(held, got.lease)
	}
	if err := os.Remove(filepath.Join(l.Path, LeaseName)); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Errorf("remove active lock: %v, want sharing violation", err)
	}
	if n, failed, err := Trim(l, Options{}, time.Now(), nil); n != 0 || failed || err != nil {
		t.Errorf("active trim: bytes=%d failed=%t err=%v", n, failed, err)
	}
	for _, lease := range held {
		if err := lease.Close(); err != nil {
			t.Error(err)
		}
	}
	if n, failed, err := Trim(l, Options{}, time.Now(), nil); n != 23 || failed || err != nil {
		t.Fatalf("released trim: bytes=%d failed=%t err=%v", n, failed, err)
	}
	if _, err := os.Lstat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released file: %v", err)
	}
}
