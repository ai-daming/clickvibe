package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// A real held slot denies both renames and removal. Pass an independent
// stale file to the touch check to verify that its timestamp is unchanged.
func foreignTeamLock(t *testing.T, path string) string {
	t.Helper()
	dir := filepath.Dir(path)
	if err := os.Rename(path, filepath.Join(dir, fmt.Sprintf("%064x.team", 8))); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("rename held slot: %v", err)
	}
	if err := os.Remove(path); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("remove held slot: %v", err)
	}
	return idleSeedTeamLock(t, dir, idleAge, 8)
}
