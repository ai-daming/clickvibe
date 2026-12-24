//go:build windows

package server

// Platform-specific helpers for the filesystem-facts tests: Windows has
// no mkfifo and stat(2) exposes neither st_blocks nor st_dev, so each
// helper validates the same underlying fact through the native API.

import (
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// makeSpecialFile plants the non-regular-file stand-in at path. Windows
// has no FIFO, so a directory carries the same fact the refusal paths
// test: the path is not a regular file.
func makeSpecialFile(path string, _ uint32) error {
	return os.Mkdir(path, 0o700)
}

// expectedAllocated returns FileStandardInfo.AllocationSize — the
// Windows counterpart of st_blocks*512, also correct for compressed and
// sparse files. The struct is declared locally: windows.FileStandardInfo
// is a constant, not a type.
func expectedAllocated(t *testing.T, path string) int64 {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var si struct {
		AllocationSize, EndOfFile int64
		NumberOfLinks             uint32
		DeletePending, Directory  byte
	}
	if err := windows.GetFileInformationByHandleEx(h, windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&si)), uint32(unsafe.Sizeof(si))); err != nil {
		t.Fatal(err)
	}
	return si.AllocationSize
}

// tierDev identifies the volume of a path by its volume serial number,
// or 0 when unknown. The file id must not be merged in: two distinct
// files on the same volume would otherwise appear as different tiers.
func tierDev(path string) uint64 {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	h, err := windows.CreateFile(p, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return 0
	}
	return uint64(fi.VolumeSerialNumber)
}
