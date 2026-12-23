//go:build windows

package team

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockStateFile acquires a blocking exclusive lock on the first byte of f,
// mirroring the blocking exclusive semantics of syscall.Flock(LOCK_EX).
func lockStateFile(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{})
}

// unlockStateFile releases the exclusive lock on the first byte of f,
// mirroring the unlock semantics of syscall.Flock(LOCK_UN).
func unlockStateFile(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &windows.Overlapped{})
}
