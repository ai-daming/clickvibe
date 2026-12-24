//go:build !windows

package node

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Unix permits a concurrent rename. The replacement is at the same
// path as before while the original descriptor still holds its lock.
func foreignTeamLock(t *testing.T, path string) string {
	t.Helper()
	dir := filepath.Dir(path)
	must(t, os.Rename(path, filepath.Join(dir, fmt.Sprintf("%064x.team", 8))))
	return idleTeamLock(t, dir, idleAge)
}
