//go:build windows

package team

import (
	"os"

	"golang.org/x/sys/windows"
)

// tryLockTestFileExclusive tries a non-blocking exclusive lock on the
// first byte of f, mirroring the Unix fixture use of
// syscall.Flock(LOCK_EX|LOCK_NB).
func tryLockTestFileExclusive(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0,
		&windows.Overlapped{})
}

// lockTestConflict reports whether err means the lock was held elsewhere.
// Only ERROR_LOCK_VIOLATION counts as lock contention.
func lockTestConflict(err error) bool {
	errno, ok := err.(windows.Errno)
	return ok && errno == windows.ERROR_LOCK_VIOLATION
}
