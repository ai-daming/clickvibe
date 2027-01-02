//go:build linux || darwin

package gocache

import (
	"os"

	"golang.org/x/sys/unix"
)

// Reject redirected entries and avoid a blocking open if a regular file was
// replaced with a pipe between enumeration and open.
func openHomeFile(src *os.Root, name string) (*os.File, error) {
	return src.OpenFile(name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}
