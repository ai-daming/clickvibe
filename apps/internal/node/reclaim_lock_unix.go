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

// removeClaimTree removes a dead claim's tree with a single plain attempt.
// The permission recovery — one best-effort walk restoring owner write and
// execute on read-only directories of this user (Go module caches write
// 0555 directories with 0444 files), never following a symlink out of the
// tree, never widening a directory this process does not own, then one
// second removal — lives exactly once, in removeTree, which every
// reclamation path wraps around this remover. Whatever remains undeletable
// after that is reported through the returned error; everything else was
// already freed.
func removeClaimTree(path string) error {
	return os.RemoveAll(path)
}

func removeHeldLock(path string, _ *os.File) error { return os.Remove(path) }
