//go:build !windows

package gocache

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// testSpecial creates a special (non-regular) file at path: a FIFO on
// Unix. The marker and lease validation paths must refuse it without
// following it.
func testSpecial(path string) error {
	return syscall.Mkfifo(path, 0o600)
}

// specialMode reports whether the Lstat'd entry is the special file kind
// created by testSpecial on this platform.
func specialMode(fi os.FileInfo) bool {
	return fi.Mode()&os.ModeNamedPipe != 0
}

// testLinkCount returns the hard link count of the Lstat'd entry.
func testLinkCount(t *testing.T, path string, fi os.FileInfo) int {
	t.Helper()
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("no Stat_t for %s: %v", path, fi)
	}
	return int(st.Nlink)
}

// testLeaseNoInherit verifies the lease handle keeps close-on-exec:
// clearing the flag leaks the lock into every future child of the whole
// process.
func testLeaseNoInherit(t *testing.T, f *os.File) {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	if flags&syscall.FD_CLOEXEC == 0 {
		t.Fatal("the lease fd must keep close-on-exec: clearing it leaks the lock process-wide")
	}
}

// testExclusiveBlocked verifies an exclusive acquirer through other is
// blocked by the shared lease.
func testExclusiveBlocked(t *testing.T, other *os.File) {
	t.Helper()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("an exclusive acquirer must be blocked by the shared lease")
	}
}

// testSymlink creates a symlink as the tests' only link primitive: on
// Unix every target — file, directory, relative — is symlinked verbatim.
func testSymlink(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

// dEntryInnerFile names the executable inside a "-d" cache entry written
// by dirEntry.
func dEntryInnerFile(shard string) string {
	return shard + hex62
}

// cvCheckProgramName is the program-name file the program-name "-d"
// entry tests use.
const cvCheckProgramName = "cv-check-1.2.3"

// dirEntry writes a real Go "-d" cache entry: a directory holding exactly
// one executable file.
func dirEntry(t *testing.T, l Layout, shard string, age time.Duration, size int) string {
	t.Helper()
	d := filepath.Join(l.Path, shard, shard+hex62+"-d")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(d, dEntryInnerFile(shard))
	if err := os.WriteFile(bin, make([]byte, size), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	return d
}
