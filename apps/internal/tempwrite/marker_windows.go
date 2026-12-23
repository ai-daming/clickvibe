//go:build windows

package tempwrite

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// markerAccess is the reclaiming access set: read and write the marker,
// delete it once the residue is recycled. Only FILE_SHARE_READ is
// granted, so the very open takes the lock: no second exclusive handle
// can exist until this one closes.
const markerAccess = windows.GENERIC_READ | windows.GENERIC_WRITE | windows.DELETE

// markerShare is what a lock-holding marker handle shares: readers stay
// allowed, another occupant is not.
const markerShare = windows.FILE_SHARE_READ

// createMarker exclusively creates the marker with CreateFile; the lock
// is held by this handle from creation until it closes. CREATE_NEW
// refuses to reuse an existing marker.
func createMarker(path string) (*os.File, error) {
	return createMarkerFile(path, windows.CREATE_NEW)
}

// claimMarker opens an existing marker for reclaim through the
// exclusive access set; a marker still held by its writer reports
// windows.ERROR_SHARING_VIOLATION.
func claimMarker(path string) (*os.File, error) {
	return createMarkerFile(path, windows.OPEN_EXISTING)
}

// createMarkerFile is the one CreateFile wrapper for marker occupancy:
// the reparse-point flag keeps a linked marker from being followed.
func createMarkerFile(path string, disposition uint32) (*os.File, error) {
	pathp, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(pathp, markerAccess, markerShare, nil,
		disposition, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// openMarkerRO opens an existing marker for bounded reads only. The
// full share set keeps readers from blocking the holder or a reclaimer.
func openMarkerRO(path string) (*os.File, error) {
	pathp, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(pathp, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if attr, ok := info.Sys().(*syscall.Win32FileAttributeData); ok &&
		attr.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		f.Close()
		return nil, fmt.Errorf("marker is a reparse point or directory")
	}
	return f, nil
}

// lockMarker is a no-op on Windows: the lock already took effect when
// the exclusive handle was opened and is released only when the last
// handle closes; no explicit unlock exists.
func lockMarker(f *os.File) error {
	return nil
}

// isLockErr reports whether err means the marker is held by another
// writer.
func isLockErr(err error) bool {
	return err != nil && errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
