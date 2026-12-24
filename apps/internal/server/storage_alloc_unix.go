//go:build !windows

package server

// Unix file metering. Everything below keeps the pre-split behaviour:
// stat(2) facts come from syscall.Stat_t and capacity from statfs(2).

import (
	"io/fs"
	"os"
	"syscall"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func allocatedFile(info fs.FileInfo) (fileAllocation, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Blocks < 0 {
		return fileAllocation{}, false
	}
	return fileAllocation{
		key:   [2]uint64{uint64(st.Dev), uint64(st.Ino)},
		bytes: st.Blocks * 512, // stat reports 512-byte blocks on macOS and Linux.
		links: uint64(st.Nlink),
	}, true
}

// fileAllocationOf re-reads the allocation facts of a file this process
// still holds open, so a deleted or replaced original is judged by its
// descriptor, never by its pathname.
func fileAllocationOf(f *os.File) (fileAllocation, bool) {
	info, err := f.Stat()
	if err != nil {
		return fileAllocation{}, false
	}
	return allocatedFile(info)
}

func allocationFor(path string, info fs.FileInfo) (fileAllocation, bool) {
	return allocatedFile(info)
}

func inodeKeyOf(path string, info fs.FileInfo) (uint64, uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

// fsBlockSize reads the allocation unit of the volume holding dir via
// statfs, for the rewrite allocation preview.
func fsBlockSize(dir string) (int64, bool) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil || stat.Bsize == 0 {
		return 0, false
	}
	return int64(stat.Bsize), true
}

// statCapacity reads the volume holding path via statfs: total bytes
// and the bytes free to non-root callers.
func statCapacity(path string) (total, free int64) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0
	}
	return int64(stat.Blocks) * int64(stat.Bsize), int64(stat.Bavail) * int64(stat.Bsize)
}

// readStorageDisk reads the data-disk usage of path via statfs,
// including inode usage.
func readStorageDisk(path string) (p.StorageDisk, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return p.StorageDisk{}, err
	}
	return p.StorageDisk{
		State: p.StorageMeasured, TotalBytes: uint64(stat.Blocks), FreeBytes: uint64(stat.Bavail),
		InodesTotal: uint64(stat.Files), InodesFree: uint64(stat.Ffree),
	}, nil
}
