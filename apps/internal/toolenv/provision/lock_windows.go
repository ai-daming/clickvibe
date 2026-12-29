//go:build windows

package provision

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

var errLockBusy = errors.New("release lock busy")

// lockExclusive takes a non-blocking exclusive lock on the first byte of
// the open lock file, mirroring the Unix flock contract: contention is
// reported as errLockBusy so the caller polls with its context.
func lockExclusive(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{})
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return errLockBusy
		}
		return fmt.Errorf("lock release file: %w", err)
	}
	return nil
}
