//go:build !windows

package gocache

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

const (
	leaseShared    = syscall.LOCK_SH
	leaseExclusive = syscall.LOCK_EX
)

// lockLease applies a non-blocking lease lock to the open lease file.
// lock contention is reported through errLeaseBusy; any other error is an
// I/O failure, reported with a redacted cause.
func lockLease(f *os.File, how int) error {
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errLeaseBusy
		}
		return fmt.Errorf("lock lease: %w", err)
	}
	return nil
}

func openLeaseFile(root *os.Root) (*os.File, error) {
	f, err := root.OpenFile(LeaseName, os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		f, err = root.OpenFile(LeaseName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if errors.Is(err, os.ErrExist) {
			// A concurrent first holder won the exclusive create; open the
			// existing lease instead of failing the acquire.
			f, err = root.OpenFile(LeaseName, os.O_RDWR, 0o600)
		}
	}

	return f, err
}
