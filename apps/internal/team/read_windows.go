//go:build windows

package team

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// nonblockFlag is the no-op on Windows: opening a named pipe there does not
// block the way a Unix FIFO open does, so nothing needs clearing. The
// regular-file check after the open still rejects non-regular files.
const nonblockFlag = 0

// openReadNoFollow opens path for reading without traversing the final path
// element if it is a reparse point (the Windows analogue of O_NOFOLLOW and
// O_NONBLOCK on Unix). GENERIC_READ with read/write/delete sharing keeps
// concurrent writers from failing the open; FILE_FLAG_OPEN_REPARSE_POINT
// makes CreateFile open the reparse point itself instead of its target and
// FILE_FLAG_BACKUP_SEMANTICS allows opening directories, so the same handle
// can be checked and every reparse point — symlinks, mount points and the
// rest — rejected in one place. The caller closes the file.
func openReadNoFollow(path string) (*os.File, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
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
		return nil, err
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("get file information for %s: %w", path, err)
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("refusing to open reparse point %s", path)
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("refusing to open directory %s", path)
	}
	return os.NewFile(uintptr(h), path), nil
}
