//go:build !windows

package node

import (
	"os"
	"strconv"
	"syscall"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// statfsOf samples the filesystem holding path; a Go type so the report's
// JSON stays uint-exact on both platforms.
func statfsOf(path string) (p.StorageDisk, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return p.StorageDisk{}, err
	}
	return p.StorageDisk{
		State:       p.StorageMeasured,
		TotalBytes:  uint64(st.Blocks) * uint64(st.Bsize),
		FreeBytes:   uint64(st.Bavail) * uint64(st.Bsize),
		InodesTotal: uint64(st.Files),
		InodesFree:  uint64(st.Ffree),
	}, nil
}

// storageIdentity identifies the file behind info by (device, inode). A
// path is accepted for signature parity with Windows, which must open the
// file to learn its identity; Unix learns it from lstat alone. When the
// system data is not a Stat_t the identity is empty: the caller counts the
// size without dedup, exactly as before.
func storageIdentity(path string, info os.FileInfo) (string, int, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", 0, nil
	}
	return fileKey(st), int(st.Nlink), nil
}

// fileKey identifies one inode across the walk so hard links are counted
// once. The decimal rendering keeps every bit: a rune conversion would
// collapse large inode numbers into one replacement character.
func fileKey(st *syscall.Stat_t) string {
	return strconv.FormatUint(uint64(st.Dev), 10) + ":" + strconv.FormatUint(uint64(st.Ino), 10)
}
