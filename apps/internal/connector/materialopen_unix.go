//go:build !windows

package connector

import (
	"os"
	"syscall"
)

// materialReadFlags keeps the non-blocking open so a FIFO swapped in for
// a material cannot hang the reader.
func materialReadFlags() int { return os.O_RDONLY | syscall.O_NONBLOCK }

// materialBlocked reports hard-linked content with references outside the
// store. A file info that carries no stat structure keeps the Unix
// behaviour of checking only when the link count is available.
func materialBlocked(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}

// openedMaterialBlocked re-checks the link count from the opened handle's
// own stat so a TOCTOU swap that keeps the same identity cannot slip an
// out-of-store hard link past the pre-open check. On Unix it is the same
// rule as the pre-open check, so it reuses materialBlocked directly.
func openedMaterialBlocked(_ *os.File, opened os.FileInfo) (bool, error) {
	return materialBlocked(opened), nil
}

// reclaimBlocked keeps the Unix reclamation decision on the Lstat check
// alone: deletion never requires the file to be readable.
func reclaimBlocked(_ *os.Root, _ string, info os.FileInfo) bool {
	return materialBlocked(info)
}
