//go:build windows

package tempwrite

import (
	"io/fs"
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
)

// SameUser reports whether info belongs to the current user. On Windows
// a plain fs.FileInfo carries no owner SID, so ownership cannot be
// determined from it and this must conservatively return false. Use
// SameUserAt or SameUserFile instead, which hold an open handle.
func SameUser(info fs.FileInfo) bool {
	return false
}

// SameUserAt reports whether path still is the very file info describes
// and that file is owned by the current user. The path is opened without
// following a reparse point; any failure conservatively reports false.
func SameUserAt(path string, info fs.FileInfo) bool {
	pathp, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(pathp,
		windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	held, err := f.Stat()
	if err != nil || !os.SameFile(held, info) {
		return false
	}
	// A reparse point is never the plain file the caller bound the
	// identity of, whatever its stat reports.
	if attr, ok := held.Sys().(*syscall.Win32FileAttributeData); ok &&
		attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	return SameUserFile(f)
}

// SameUserFile reports whether the file held open by f is owned by the
// current process token's user. Any failure conservatively reports false.
func SameUserFile(f *os.File) bool {
	if f == nil {
		return false
	}
	sec, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	runtime.KeepAlive(f)
	if err != nil {
		return false
	}
	owner, _, err := sec.Owner()
	if err != nil || owner == nil {
		return false
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	return windows.EqualSid(owner, user.User.Sid)
}
