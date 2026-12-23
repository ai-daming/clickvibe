//go:build windows

package node

import (
	"os"

	"golang.org/x/sys/windows"
)

// The callers check the open handle for a regular file before reading.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// The directory-relative open shares delete access. Rotation keeps the
// append handle until a successful archive has replaced the live log.
func openLiveLog(dir string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.OpenFile(teamLogName, os.O_WRONLY|os.O_CREATE|os.O_APPEND|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0600)
}
