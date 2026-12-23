//go:build !windows

package team

import (
	"os"
	"syscall"
)

// tryLockTestFileExclusive tries a non-blocking exclusive lock on f,
// mirroring the fixture use of syscall.Flock(LOCK_EX|LOCK_NB).
func tryLockTestFileExclusive(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// lockTestConflict reports whether err means the lock was held elsewhere,
// mirroring the fixture check against EWOULDBLOCK.
func lockTestConflict(err error) bool {
	errno, ok := err.(syscall.Errno)
	return ok && errno == syscall.EWOULDBLOCK
}
