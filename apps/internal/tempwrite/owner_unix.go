//go:build !windows

package tempwrite

import (
	"io/fs"
	"os"
	"syscall"
)

// SameUser reports whether info belongs to the current effective user.
func SameUser(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}

// SameUserAt reports whether info belongs to the current effective
// user. On Unix the ownership evidence is already carried by the
// syscall stat in info, so only info is checked, with no extra I/O and
// no re-stat of path.
func SameUserAt(path string, info fs.FileInfo) bool {
	return SameUser(info)
}
