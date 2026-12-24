//go:build windows

package server

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// reflockOpen opens the artifact reflock via CreateFile: read/write
// sharing without FILE_SHARE_DELETE keeps another contender from pulling
// the lock file out from under a held lock, FILE_FLAG_OPEN_REPARSE_POINT
// keeps the open from following a link, and a reparse point or a
// directory is rejected outright by its file attributes.
func reflockOpen(path string) (*os.File, error) {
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
		return nil, fmt.Errorf("reflock identity: %w", err)
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		file.Close()
		return nil, fmt.Errorf("reflock identity: %s is not a plain file", path)
	}
	return file, nil
}

// reflockLock takes the reflock exclusively via LockFileEx on the first
// byte. Without nonblocking it waits — every holder finishes a short,
// bounded critical section. With nonblocking, ERROR_LOCK_VIOLATION —
// another holder keeps the range — is wrapped as syscall.EWOULDBLOCK so
// busy mapping treats it exactly like a Unix flock; every other error is
// returned unchanged, so EWOULDBLOCK means true contention and nothing
// else.
func reflockLock(f *os.File, nonblocking bool) error {
	h := windows.Handle(f.Fd())
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if nonblocking {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	err := windows.LockFileEx(h, flags, 0, 1, 0, &windows.Overlapped{})
	if err != nil && errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return fmt.Errorf("%w: %w", syscall.EWOULDBLOCK, err)
	}
	return err
}
