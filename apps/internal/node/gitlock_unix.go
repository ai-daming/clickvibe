//go:build !windows

package node

import (
	"os"
	"syscall"
)

// gitlockOpen opens the Git cache lock file with the historical
// semantics: O_CREATE materializes it and O_NOFOLLOW keeps a symlinked
// lock name from standing in for a real lock file.
func gitlockOpen(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
}

// gitlockTry takes the Git cache lock exclusively and without blocking,
// returning syscall.EWOULDBLOCK when another holder keeps it. It reuses
// the slot flock helper.
func gitlockTry(f *os.File) error {
	return trySlotLock(f)
}
