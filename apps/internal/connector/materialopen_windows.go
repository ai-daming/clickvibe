//go:build windows

package connector

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// materialReadFlags is a plain read open: O_NONBLOCK has no Windows
// meaning and the scoped root already refuses non-regular entries.
func materialReadFlags() int { return os.O_RDONLY }

// materialBlocked refuses entries whose reparse attribute or missing stat
// detail means the content cannot be proven to live only inside the root;
// unknown files are never read. Symlinks and junctions surface as
// non-regular or reparse points and are rejected before the open.
func materialBlocked(info os.FileInfo) bool {
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return true
	}
	return attrs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// openedMaterialBlocked re-checks the reparse state and the link count
// from the opened handle itself; a handle whose information cannot be
// read is reported as a transient error, never as an honest gap.
func openedMaterialBlocked(f *os.File, _ os.FileInfo) (bool, error) {
	var byh windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &byh); err != nil {
		return false, err
	}
	return byh.NumberOfLinks != 1 ||
		byh.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}

// reclaimBlocked reuses the shared openMaterialFile verification instead
// of a second judgement: a transient error or an honest gap keeps the
// file, and the opened handle must still match the caller's Lstat info
// before deletion.
func reclaimBlocked(root *os.Root, id string, info os.FileInfo) bool {
	f, missing, err := openMaterialFile(root, id)
	if err != nil || missing {
		return true
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return true
	}
	return false
}
