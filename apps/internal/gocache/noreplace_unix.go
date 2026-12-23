//go:build darwin || linux

package gocache

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openCacheDir opens the cache root's directory descriptor: the path was
// validated immediately before, and O_NOFOLLOW refuses a directory
// swapped for a symlink between validation and open. The published marker
// and the staging file both stay anchored to this descriptor, so nothing
// can resolve outside the cache root.
func openCacheDir(path string) (int, error) {
	return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

// installNoReplace publishes the staging file onto the marker through the
// platform's atomic no-replace move. The production publication never
// injects a seam: the move and the staging removal both stay anchored to
// the directory descriptor opened with O_NOFOLLOW.
func installNoReplace(root *os.Root, staging, marker string) error {
	path := root.Name()
	dirfd, err := openCacheDir(path)
	if err != nil {
		return fmt.Errorf("mark go build cache %s: %w", path, err)
	}
	defer unix.Close(dirfd)
	return renameNoReplace(dirfd, staging, marker)
}
