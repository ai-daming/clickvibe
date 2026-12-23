//go:build !windows

package gocache

import (
	"os"
	"syscall"
)

// singleLink reports whether the already-open file f, as described by
// info, carries exactly one directory entry. A file whose platform stat
// is unavailable is treated as singly linked, matching the historical
// behaviour.
func singleLink(_ *os.File, info os.FileInfo) (bool, error) {
	return lstatSingle(info), nil
}

// lstatSingle reports whether a Lstat'ed info describes a singly linked
// file. It backs the lease's pre-open check, which cannot consult an
// open descriptor.
func lstatSingle(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	return st.Nlink == 1
}

// singleEntry reports whether the entry rel under root is singly linked,
// judged from the already-obtained info.
func singleEntry(root *os.Root, rel string, info os.FileInfo) bool {
	return lstatSingle(info)
}

// executable reports whether a regular entry is executable: on Unix by
// its permission bits.
func executable(name string, info os.FileInfo) bool {
	return info.Mode().Perm()&0o111 != 0
}
