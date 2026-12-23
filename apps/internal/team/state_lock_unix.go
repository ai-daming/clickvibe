//go:build !windows

package team

import (
	"os"
	"syscall"
)

// lockStateFile acquires a blocking exclusive lock on f.
func lockStateFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

// unlockStateFile releases the exclusive lock on f.
func unlockStateFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
