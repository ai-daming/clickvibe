//go:build !windows

package node

import (
	"os"
	"path/filepath"
)

func lockSweepSpool(path string) (*os.File, error) { return lockTask(path) }
func openSweepProbe(path string) (*os.File, error) {
	return openSlotFile(path, os.O_RDWR|slotNoFollow, 0600)
}

func removeClaimDirectory(dir string, lock *os.File) error {
	if err := removeHeldLock(filepath.Join(dir, "spool.lock"), lock); err != nil {
		return err
	}
	return os.Remove(dir)
}

func removeClaimTree(path string) error { return os.RemoveAll(path) }

func removeHeldLock(path string, _ *os.File) error { return os.Remove(path) }
