//go:build windows

package server

// Windows file metering. Everything Unix derives from stat/statfs must
// come from file handles here: the volume serial number plus file index
// replace dev/ino, FileStandardInfo reports the link count and the real
// physical allocation, and GetDiskFreeSpaceExW/GetDiskFreeSpaceW replace
// statfs. A fact with no Windows counterpart (inodes) is reported
// unknown, never approximated from the logical size.

import (
	"io/fs"
	"os"
	"unsafe"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"

	"golang.org/x/sys/windows"
)

// procGetDiskFreeSpaceW binds GetDiskFreeSpaceW directly: x/sys/windows
// does not export it under this Go version, and the volume-root path
// this caller passes is always a UTF-16 buffer we built ourselves.
var procGetDiskFreeSpaceW = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetDiskFreeSpaceW")

// fileStandardInfo mirrors FILE_STANDARD_INFO, which x/sys/windows does
// not export as a Go struct. The layout is exactly the C struct: two
// LARGE_INTEGERs, a DWORD and two BOOLEANs, padded to 24 bytes.
type fileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  byte
	Directory      byte
}

// openAllocationHandle opens a read-only attributes handle: shared
// read/write/delete so an outside writer or remover is never blocked,
// and FILE_FLAG_OPEN_REPARSE_POINT so a symlink or junction is opened
// as itself and rejected by its attributes instead of followed. Only
// the attributes are requested, never read access to the content.
func openAllocationHandle(path string) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(pathPtr, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// fileAllocationOf reads identity, link count and physical allocation
// from a held file handle, so a deleted or replaced original is judged
// by its handle, never by its pathname. An unmeasurable allocation is
// unknown: a negative or unreadable size is rejected, never faked as 0.
func fileAllocationOf(f *os.File) (fileAllocation, bool) {
	return readHandleAllocation(f, nil)
}

// readHandleAllocation is fileAllocationOf with an optional expected
// FileInfo. The NumberOfLinks==0 case is kept measurable: a handle that
// watched a deletion still names its inode. When expected is given, the
// standard EndOfFile must match the caller's size — Windows Lstat may
// defer the ID lookup until SameFile reopens the path, and DirEntry.Info
// may already carry an ID on NTFS or fall back to on-demand — so the
// eager size read from the handle must corroborate the cold info.
func readHandleAllocation(f *os.File, expected fs.FileInfo) (fileAllocation, bool) {
	h := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fileAllocation{}, false
	}
	var standard fileStandardInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&standard)), uint32(unsafe.Sizeof(standard))); err != nil {
		return fileAllocation{}, false
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return fileAllocation{}, false
	}
	if standard.AllocationSize < 0 {
		return fileAllocation{}, false
	}
	if expected != nil && standard.EndOfFile != expected.Size() {
		return fileAllocation{}, false
	}
	return fileAllocation{
		key:   [2]uint64{uint64(info.VolumeSerialNumber), uint64(info.FileIndexLow) | uint64(info.FileIndexHigh)<<32},
		bytes: standard.AllocationSize,
		links: uint64(standard.NumberOfLinks),
	}, true
}

func allocationFor(path string, info fs.FileInfo) (fileAllocation, bool) {
	if !info.Mode().IsRegular() {
		return fileAllocation{}, false
	}
	f, err := openAllocationHandle(path)
	if err != nil {
		return fileAllocation{}, false
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return fileAllocation{}, false
	}
	// The caller's info must still name the file the handle was opened
	// for; a replaced path reports unknown rather than the wrong identity.
	// The ID may be deferred until SameFile reopens the path, so the size
	// must match and the modtime must corroborate; a deletion-watched
	// handle may still report zero links.
	if !os.SameFile(info, stat) || !stat.ModTime().Equal(info.ModTime()) {
		return fileAllocation{}, false
	}
	return readHandleAllocation(f, info)
}

func inodeKeyOf(path string, info fs.FileInfo) (uint64, uint64, bool) {
	allocation, ok := allocationFor(path, info)
	if !ok {
		return 0, 0, false
	}
	return allocation.key[0], allocation.key[1], true
}

// fsBlockSize reads the allocation unit of the volume holding dir via
// GetDiskFreeSpaceW, for the rewrite allocation preview. The target
// must be an existing directory: GetVolumePathName can succeed even
// when the final path element does not exist, so Lstat gates first. The
// mount point's real volume root comes from GetVolumePathName, never
// from the drive letter alone — a directory may sit on a mounted
// volume.
func fsBlockSize(dir string) (int64, bool) {
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return 0, false
	}
	pathPtr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, false
	}
	root := make([]uint16, windows.MAX_PATH)
	if err := windows.GetVolumePathName(pathPtr, &root[0], uint32(len(root))); err != nil {
		return 0, false
	}
	var sectorsPerCluster, bytesPerSector, freeClusters, totalClusters uint32
	ok, _, _ := procGetDiskFreeSpaceW.Call(
		uintptr(unsafe.Pointer(&root[0])),
		uintptr(unsafe.Pointer(&sectorsPerCluster)),
		uintptr(unsafe.Pointer(&bytesPerSector)),
		uintptr(unsafe.Pointer(&freeClusters)),
		uintptr(unsafe.Pointer(&totalClusters)))
	if ok == 0 {
		return 0, false
	}
	if sectorsPerCluster == 0 || bytesPerSector == 0 {
		return 0, false
	}
	return int64(sectorsPerCluster) * int64(bytesPerSector), true
}

// diskFreeSpaceEx reads volume size via windows.GetDiskFreeSpaceEx. The
// free value is the space available to the current caller, quota
// included.
func diskFreeSpaceEx(path string) (total, freeToCaller uint64, err error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	var avail, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &avail, &totalBytes, &totalFree); err != nil {
		return 0, 0, err
	}
	return totalBytes, avail, nil
}

// statCapacity reads the volume holding path via GetDiskFreeSpaceExW:
// total bytes and the bytes available to this caller.
func statCapacity(path string) (total, free int64) {
	totalBytes, freeToCaller, err := diskFreeSpaceEx(path)
	if err != nil {
		return 0, 0
	}
	return int64(totalBytes), int64(freeToCaller)
}

// readStorageDisk reads the data-disk usage of path via
// GetDiskFreeSpaceExW. Windows has no inode counterpart, so the inode
// counters stay zero and the consumer skips inode pressure.
func readStorageDisk(path string) (p.StorageDisk, error) {
	totalBytes, freeToCaller, err := diskFreeSpaceEx(path)
	if err != nil {
		return p.StorageDisk{}, err
	}
	return p.StorageDisk{
		State: p.StorageMeasured, TotalBytes: totalBytes, FreeBytes: freeToCaller,
	}, nil
}
