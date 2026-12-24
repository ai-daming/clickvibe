//go:build !windows

package fileopen

import (
	"os"
	"syscall"
)

// ReadNoFollow opens path for reading without traversing the final path
// element if it is a symlink (O_NOFOLLOW). O_NONBLOCK keeps the open from
// blocking on a FIFO. The caller closes the returned file.
func ReadNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
