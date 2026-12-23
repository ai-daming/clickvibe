//go:build windows

package node

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// gitlockOpen opens the Git cache lock file via CreateFile. The handle
// is shared for read and write so concurrent lock contenders can all
// hold open descriptors, FILE_FLAG_OPEN_REPARSE_POINT keeps the open
// from following a link, and reparse points and directories are
// rejected outright. No inheritance is needed for a Git cache lock and
// no hard-link count is enforced.
func gitlockOpen(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_ALWAYS, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(h), path)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		file.Close()
		return nil, fmt.Errorf("git lock identity: %w", err)
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		file.Close()
		return nil, fmt.Errorf("git lock identity: %s is not a plain file", path)
	}
	return file, nil
}

// gitlockTry takes the Git cache lock exclusively and without blocking
// via LockFileEx on the first byte. ERROR_LOCK_VIOLATION — another
// holder keeps the range — is wrapped as syscall.EWOULDBLOCK so the
// shared claim loop treats it exactly like a busy Unix flock; every
// other error is returned unchanged.
func gitlockTry(f *os.File) error {
	h := windows.Handle(f.Fd())
	err := windows.LockFileEx(h,
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{})
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return fmt.Errorf("%w: %w", syscall.EWOULDBLOCK, err)
		}
		return err
	}
	return nil
}
