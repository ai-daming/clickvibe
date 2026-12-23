//go:build windows

package gocache

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// installNoReplace publishes the staging file onto the marker without ever
// replacing an existing entry. The paths come from the cache root the
// os.Root validated (root.Name()) joined with the managed staging and
// marker names; os.OpenRoot on Windows holds the directory handle and
// refuses deletion, so the root stays valid for the duration of the move.
// A target that already exists fails with ERROR_ALREADY_EXISTS, which the
// publishMarkerWith retry loop handles through errors.Is(err, fs.ErrExist).
func installNoReplace(root *os.Root, staging, marker string) error {
	path := root.Name()
	from, err := windows.UTF16PtrFromString(filepath.Join(path, staging))
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(filepath.Join(path, marker))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
}
