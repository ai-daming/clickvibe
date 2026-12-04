//go:build linux || darwin

package sysproc

import (
	"io/fs"
	"os"
	"syscall"
)

// OpenReadNoFollow opens name under root read-only with the §4 hardening
// flags (O_NOFOLLOW, O_NONBLOCK): symlinks are never followed and reads
// never block on a FIFO. The caller owns and must close the file.
func OpenReadNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// HasSingleLink reports whether the stat info belongs to a file with
// exactly one directory entry, i.e. the node cannot be reached by
// another path that could swap the content underneath the reader.
func HasSingleLink(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}
