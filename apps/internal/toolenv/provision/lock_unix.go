//go:build !windows

package provision

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

var errLockBusy = errors.New("release lock busy")

// lockExclusive takes a non-blocking exclusive flock; contention is
// reported as errLockBusy so the caller can poll with ctx in the loop.
func lockExclusive(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errLockBusy
		}
		return fmt.Errorf("flock: %w", err)
	}
	return nil
}
