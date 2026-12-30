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

// removeClaimTree removes a dead claim's tree. Read-only content this user
// owns — Go module caches write 0555 directories with 0444 files — blocks a
// plain RemoveAll, so a failure is followed by one best-effort walk that
// restores owner write and execute on the tree's own directories — never
// following a symlink out of the tree, and never widening a directory this
// process does not own — before a second removal frees everything that can
// still be removed. Whatever remains undeletable after that is reported
// through the returned error; everything else was already freed.
func removeClaimTree(path string) error {
	return removeTree(path, os.RemoveAll)
}

func removeHeldLock(path string, _ *os.File) error { return os.Remove(path) }
