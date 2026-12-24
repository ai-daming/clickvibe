//go:build !windows

package node

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// On Unix, an open of an existing lock file that fails with
// EWOULDBLOCK is not a sharing violation: it is an unknown failure and
// must be reported as an error, never counted as an active holder.
// Only Windows may treat an open-stage conflict as occupancy.
func TestCountActiveUnixOpenWouldBlockIsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "busy.team")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("seed lock file: %v", err)
	}
	_, err := countActive(dir, func(string, int, os.FileMode) (*os.File, error) {
		return nil, syscall.EWOULDBLOCK
	})
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("countActive: got %v, want EWOULDBLOCK error", err)
	}
}

// isQueueLinkRejection reports whether a queue slot open failed
// because the lock path is a symlink loop or similar rejected link.
func isQueueLinkRejection(err error) bool { return errors.Is(err, syscall.ELOOP) }
