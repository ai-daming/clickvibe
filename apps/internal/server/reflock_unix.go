//go:build !windows

package server

import (
	"os"
	"syscall"
)

// reflockOpen opens the artifact reflock file without following a final
// symlink and without blocking on a special file: O_NOFOLLOW refuses a
// planted link and O_NONBLOCK plus the caller's regular-file check
// refuses a FIFO or device.
func reflockOpen(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
}

// reflockLock takes the reflock exclusively via flock. Without
// nonblocking it waits — every holder finishes a short, bounded critical
// section. With nonblocking, flock reports EWOULDBLOCK on true
// contention and every other error unchanged.
func reflockLock(f *os.File, nonblocking bool) error {
	flags := syscall.LOCK_EX
	if nonblocking {
		flags |= syscall.LOCK_NB
	}
	return syscall.Flock(int(f.Fd()), flags)
}
