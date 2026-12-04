//go:build linux || darwin

package sysproc

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// TryLock takes a blocking-exclusive advisory flock on f without
// waiting (flock(LOCK_EX | LOCK_NB)). The caller owns f and unlocks by
// closing it. Contention is reported as an error wrapping ErrLockBusy;
// any other failure wraps the OS error. TryLock never blocks and never
// retries.
func TryLock(f *os.File) error {
	if f == nil {
		return errors.New("sysproc: TryLock requires an open file")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("sysproc: lock %s: %w", f.Name(), ErrLockBusy)
		}
		return fmt.Errorf("sysproc: lock %s: %w", f.Name(), err)
	}
	return nil
}
