//go:build windows

package gocache

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// singleLink reports whether the already-open file f, as described by
// info, carries exactly one directory entry and is not a reparse point.
func singleLink(f *os.File, _ os.FileInfo) (bool, error) {
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &data); err != nil {
		return false, err
	}
	if data.NumberOfLinks != 1 {
		return false, nil
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, nil
	}
	return true, nil
}

// lstatSingle reports whether a Lstat'ed info describes a singly linked
// file. Windows Lstat carries no link count, so the pre-open lease check
// cannot refuse hard links here; the open-descriptor re-check below
// still does.
func lstatSingle(info os.FileInfo) bool {
	return info.Mode().IsRegular()
}

// singleEntry reports whether the entry rel under root is singly linked
// and not a reparse point. The entry is opened directly, with reparse
// point traversal suppressed; an unopenable entry is kept, never removed.
func singleEntry(root *os.Root, rel string, info os.FileInfo) bool {
	f, err := root.OpenFile(rel, os.O_RDONLY|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, info) {
		return false
	}
	single, err := singleLink(f, fi)
	return err == nil && single
}

// executable reports whether a regular entry is executable: on Windows
// only a .exe name is.
func executable(name string, info os.FileInfo) bool {
	return strings.EqualFold(filepath.Ext(name), ".exe")
}
