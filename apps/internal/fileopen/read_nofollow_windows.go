//go:build windows

package fileopen

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// ReadNoFollow opens path for reading without traversing the final path
// element if it is a reparse point (the Windows analogue of O_NOFOLLOW and
// O_NONBLOCK on Unix). GENERIC_READ with read/write/delete sharing keeps
// concurrent writers from failing the open; FILE_FLAG_OPEN_REPARSE_POINT
// makes CreateFile open the reparse point itself instead of its target and
// FILE_FLAG_BACKUP_SEMANTICS allows opening directories, so the same handle
// can be checked and every reparse point — symlinks, mount points and the
// rest — rejected in one place. The caller closes the file.
func ReadNoFollow(path string) (*os.File, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(
		ptr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: fmt.Errorf("refusing to open reparse point: %w", syscall.ELOOP)}
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EISDIR}
	}
	return os.NewFile(uintptr(h), path), nil
}
