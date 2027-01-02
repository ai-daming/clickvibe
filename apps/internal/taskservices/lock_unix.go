//go:build linux || darwin

package taskservices

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

var errHeld = errors.New("task service lease held")

func lock(file *os.File) error {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errHeld
	}
	return err
}
