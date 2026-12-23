//go:build darwin

package gocache

import "golang.org/x/sys/unix"

// noReplaceSupported reports whether this platform has an atomic
// no-replace move for marker publication.
const noReplaceSupported = true

// openCacheDir opens the cache root's directory descriptor: the path was
// validated immediately before, and O_NOFOLLOW refuses a directory
// swapped for a symlink between validation and open. The published marker
// and the staging file both stay anchored to this descriptor, so nothing
// can resolve outside the cache root.
func openCacheDir(path string) (int, error) {
	return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

// renameNoReplace installs newname under the open directory dirfd without
// ever replacing an existing entry: renamex_np's RENAME_EXCL (through
// renameatx_np, on directory descriptors) is an atomic create-or-fail
// move, so the marker appears fully formed with exactly one link or not
// at all — there is no two-link window and an interrupted publisher
// leaves at most a harmless staging file.
func renameNoReplace(dirfd int, oldname, newname string) error {
	return unix.RenameatxNp(dirfd, oldname, dirfd, newname, unix.RENAME_EXCL)
}
