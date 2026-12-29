//go:build unix

package bootstrap

import (
	"fmt"
	"path/filepath"
	"syscall"
)

// freeSpace reports the bytes available to the current user on the volume
// holding path, via statfs(2). The value is the unprivileged free space
// (f_bavail), matching what the entry's own writes can actually use.
func freeSpace(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", filepath.Clean(path), err)
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
