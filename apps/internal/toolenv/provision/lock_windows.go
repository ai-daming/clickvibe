//go:build windows

package provision

import (
	"errors"
	"os"
)

var errLockBusy = errors.New("release lock busy")

// lockExclusive on windows: provisioning itself is refused before any
// lock is taken (windows hosts are not provisioned in this wave), so a
// plain unsupported error keeps the contract expressible without native
// lock plumbing.
func lockExclusive(f *os.File) error {
	return errors.New("per-release locks are not supported on windows hosts")
}
