//go:build windows

package posixrename

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Replace renames src onto dst, replacing an existing dst atomically.
// A plain rename is tried first; when it fails — typically because a
// reader holds the destination open — the NT POSIX-semantics rename
// replaces it anyway. An owner that denies delete still fails the
// replacement, and a read-only destination is never overwritten.
func Replace(src, dst string) error {
	err := os.Rename(src, dst)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	// Limit the fallback to a writable file whose readers permit deletion.
	// Keep the original LinkError when another handle denies replacement.
	info, statErr := os.Lstat(dst)
	if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 == 0 {
		return err
	}
	ptr, convErr := windows.UTF16PtrFromString(longPath(dst))
	if convErr != nil {
		return err
	}
	held, openErr := windows.CreateFile(ptr, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if openErr != nil {
		return err
	}
	defer windows.CloseHandle(held)
	if nerr := posixReplace(src, dst, false); nerr != nil {
		return fmt.Errorf("%w (POSIX replacement: %v)", err, nerr)
	}
	return nil
}

// ReplaceIgnoreReadonly keeps the backup archiver's semantics: only an
// existing read-only regular destination engages the NT replace path,
// with the readonly attribute ignored but never cleared. Any other
// failure surfaces as the original rename error.
func ReplaceIgnoreReadonly(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	info, serr := os.Lstat(dst)
	if serr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
		return err
	}
	if nerr := posixReplace(src, dst, true); nerr != nil {
		return fmt.Errorf("replace %s: %w (rename: %v)", dst, nerr, err)
	}
	return nil
}

// fileRenameInfo mirrors FILE_RENAME_INFO as SetFileInformationByHandle
// expects it: the replace flags sit at offset 0 and the file name is a
// variable-length UTF-16 tail whose byte length is recorded without the
// terminating NUL. unsafe.Offsetof keeps the layout correct on both
// 64-bit and 32-bit builds.
type fileRenameInfo struct {
	Flags          uint32
	RootDirectory  windows.Handle
	FileNameLength uint32
	FileName       [1]uint16
}

// posixReplace asks NT to rename src onto dst with POSIX semantics: the
// replacement is atomic (the original stays intact on failure) and never
// touches other hard links to the replaced file. ignoreReadonly, set
// only by the backup archiver, additionally lets the replacement land
// on a read-only target.
func posixReplace(src, dst string, ignoreReadonly bool) error {
	sp, err := windows.UTF16PtrFromString(longPath(src))
	if err != nil {
		return fmt.Errorf("source path %s: %w", src, err)
	}
	h, err := windows.CreateFile(sp, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer windows.CloseHandle(h)

	dst16, err := windows.UTF16FromString(longPath(dst))
	if err != nil {
		return fmt.Errorf("destination path %s: %w", dst, err)
	}
	nameOff := unsafe.Offsetof(fileRenameInfo{}.FileName)
	size := nameOff + uintptr(len(dst16))*unsafe.Sizeof(dst16[0])
	buf := make([]byte, size)
	fi := (*fileRenameInfo)(unsafe.Pointer(&buf[0]))
	flags := uint32(windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS)
	if ignoreReadonly {
		flags |= windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE
	}
	fi.Flags = flags
	fi.FileNameLength = uint32((len(dst16) - 1) * 2) // bytes, without the NUL
	name := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[nameOff])), len(dst16))
	copy(name, dst16)

	if err := windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, &buf[0], uint32(size)); err != nil {
		return fmt.Errorf("posix rename of %s onto %s: %w", src, dst, err)
	}
	return nil
}

// longPath extends an absolute local drive path with the \\?\ prefix so
// names beyond MAX_PATH resolve; already-extended and non-drive forms
// pass through unchanged, so the prefix is never duplicated.
func longPath(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if strings.HasPrefix(a, `\\?\`) {
		return a
	}
	if len(a) >= 2 && a[1] == ':' && a[0] != '\\' {
		return `\\?\` + a
	}
	return a
}
