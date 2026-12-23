//go:build windows

package gocache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

const (
	leaseShared    = 0
	leaseExclusive = windows.LOCKFILE_EXCLUSIVE_LOCK
)

// lockLease applies a non-blocking lease lock to the open lease file.
// lock contention is reported through errLeaseBusy; any other error is an
// I/O failure, reported with a redacted cause.
func lockLease(f *os.File, how int) error {
	if err := windows.LockFileEx(windows.Handle(f.Fd()), uint32(how)|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{}); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return errLeaseBusy
		}
		return fmt.Errorf("lock lease: %w", err)
	}
	return nil
}

// The root handle pins the directory. Open the one fixed name without
// delete sharing, so another caller cannot replace a live lease. OPEN_ALWAYS
// also lets the first shared holders race without a create-only failure.
func openLeaseFile(root *os.Root) (*os.File, error) {
	return os.OpenFile(filepath.Join(root.Name(), LeaseName), os.O_RDWR|os.O_CREATE|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0600)
}
