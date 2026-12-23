//go:build windows

package node

import (
	"errors"
	"os"
	"strconv"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"golang.org/x/sys/windows"
)

// statfsOf samples the filesystem holding path; a Go type so the report's
// JSON stays uint-exact on both platforms. FreeBytes is the caller's own
// quota, which is what reclaim decisions can actually consume.
func statfsOf(path string) (p.StorageDisk, error) {
	path16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return p.StorageDisk{}, err
	}
	var freeToCaller, totalBytes, freeBytes uint64
	if err := windows.GetDiskFreeSpaceEx(path16, &freeToCaller, &totalBytes, &freeBytes); err != nil {
		return p.StorageDisk{}, err
	}
	return p.StorageDisk{
		State:      p.StorageMeasured,
		TotalBytes: totalBytes,
		FreeBytes:  freeToCaller,
	}, nil
}

// storageIdentity identifies one file by (volume serial number, file
// index), Windows' (device, inode) counterpart, and reports the link
// count. The file is opened without following a reparse point and only
// for attribute read, so identity probing neither traverses links nor
// collides with holders that keep the file open for writing.
func storageIdentity(path string, info os.FileInfo) (string, int, error) {
	bi, err := storageFileInfo(path, info)
	if err != nil {
		return "", 0, err
	}
	index := uint64(bi.FileIndexHigh)<<32 | uint64(bi.FileIndexLow)
	key := strconv.FormatUint(uint64(bi.VolumeSerialNumber), 10) + ":" + strconv.FormatUint(index, 10)
	return key, int(bi.NumberOfLinks), nil
}

func storageFileInfo(path string, info os.FileInfo) (bi windows.ByHandleFileInformation, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return bi, err
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return bi, err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	held, err := f.Stat()
	if err != nil {
		return bi, err
	}
	if err := windows.GetFileInformationByHandle(h, &bi); err != nil {
		return bi, err
	}
	if bi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || !os.SameFile(info, held) || bi.NumberOfLinks == 0 {
		return bi, errors.New("file identity changed or is unavailable")
	}
	return bi, nil
}
