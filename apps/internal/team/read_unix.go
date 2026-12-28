//go:build !windows

package team

import (
	"os"
	"syscall"
)

// nonblockFlag keeps FIFO opens from blocking; regular-file opens ignore it.
// It is only meaningful in combination with os.Root.OpenFile, which has no
// O_NOFOLLOW equivalent for path elements it has already resolved.
const nonblockFlag = syscall.O_NONBLOCK

// openReadNoFollow opens path for reading without following a final symlink
// and without blocking on a FIFO. The caller closes the file.
func openReadNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func checkEvidenceSingleLink(_ *os.File, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
