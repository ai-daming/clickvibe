//go:build darwin

package gocache

import "golang.org/x/sys/unix"

// renameNoReplace installs newname under the open directory dirfd without
// ever replacing an existing entry: renamex_np's RENAME_EXCL (through
// renameatx_np, on directory descriptors) is an atomic create-or-fail
// move, so the marker appears fully formed with exactly one link or not
// at all — there is no two-link window and an interrupted publisher
// leaves at most a harmless staging file.
func renameNoReplace(dirfd int, oldname, newname string) error {
	return unix.RenameatxNp(dirfd, oldname, dirfd, newname, unix.RENAME_EXCL)
}
