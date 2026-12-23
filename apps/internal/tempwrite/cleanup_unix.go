//go:build !windows

package tempwrite

import (
	"errors"
	"io/fs"
	"os"
)

// finishCleanup is the Unix tail of CleanupWith: the marker — the last
// line of ownership evidence — is unlinked first, then the empty
// directory is removed by name only. The directory must still be the
// very inode this cleanup opened, and RemoveAll is deliberately avoided
// so a swapped-in directory is never descended. The lock stays with the
// caller; on Unix the deletion needs no part of it.
func finishCleanup(tmp string, root *os.Root, info fs.FileInfo, lock *os.File, remove func(*os.Root, string) error) error {
	// The production removal unlinks the marker — never descends into
	// it — while an injected remove stays on the same path for the
	// failure tests.
	if err := remove(root, MarkerName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return redact(err)
	}
	// The final step removes an empty directory by name only: it must
	// still be the very inode this cleanup opened, and RemoveAll is
	// deliberately avoided so a swapped-in directory is never descended.
	fresh, err := os.Lstat(tmp)
	if err != nil {
		return redact(err)
	}
	if !os.SameFile(info, fresh) {
		return fail("changed")
	}
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return redact(err)
	}
	return nil
}

// removeMarker unlinks the ownership marker through the anchored root,
// never descending into it.
func removeMarker(root *os.Root) error {
	return root.Remove(MarkerName)
}
