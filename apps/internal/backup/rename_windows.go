//go:build windows

package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// renameReplace atomically replaces dst with src. Ordinary targets keep
// the plain os.Rename path; only when the rename fails while the
// destination is an existing read-only regular file does the NT replace
// path engage.
func renameReplace(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	info, serr := os.Lstat(dst)
	if serr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
		return err
	}
	if nerr := ntReplace(src, dst); nerr != nil {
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

// ntReplace asks NT to rename src onto dst with POSIX semantics: the
// replacement is atomic (the original stays intact on failure), may
// land on a read-only target and never touches other hard links to the
// replaced file.
func ntReplace(src, dst string) error {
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
	fi.Flags = uint32(windows.FILE_RENAME_REPLACE_IF_EXISTS |
		windows.FILE_RENAME_POSIX_SEMANTICS |
		windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE)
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
