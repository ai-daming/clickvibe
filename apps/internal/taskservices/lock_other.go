//go:build !linux && !darwin

package taskservices

import (
	"errors"
	"os"
)

var errHeld = errors.New("task service lease held")

func lock(*os.File) error {
	return errors.New("task service leases unsupported on this platform")
}
