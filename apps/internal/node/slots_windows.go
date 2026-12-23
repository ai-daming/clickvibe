//go:build windows

package node

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// slotNoFollow: Windows opens never follow a reparse point here —
// FILE_FLAG_OPEN_REPARSE_POINT plus the identity check in openSlotFile
// reject linked names, so no separate flag is needed.
const slotNoFollow = 0

// slotOpenBusy reports whether an open failure is a Windows sharing
// violation, i.e. a live holder refused the open itself — the only
// open-stage conflict countable as occupancy. The wrapper below also
// unwraps to syscall.EWOULDBLOCK, so the shared claim logic treats the
// conflict exactly like a held Unix flock while the original CreateFile
// error stays reachable for diagnostics.
func slotOpenBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// openSlotFile opens a slot lock file via CreateFile with read-only
// sharing, so a second writer or deleter gets ERROR_SHARING_VIOLATION
// (wrapped as EWOULDBLOCK contention) while plain readers can still
// inspect the file. FILE_FLAG_OPEN_REPARSE_POINT stops the open from
// following a link, and the identity check below rejects reparse points
// and directories outright.
func openSlotFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	var mode uint32 // Windows uses the default security descriptor; no mode bits.
	switch {
	case flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0:
		mode = windows.CREATE_NEW
	case flag&os.O_CREATE != 0:
		mode = windows.OPEN_ALWAYS
	default:
		mode = windows.OPEN_EXISTING
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ|windows.GENERIC_WRITE|windows.DELETE,
		windows.FILE_SHARE_READ, nil, mode, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		if slotOpenBusy(err) {
			return nil, fmt.Errorf("%w: %w", syscall.EWOULDBLOCK, err)
		}
		return nil, err
	}
	file := os.NewFile(uintptr(h), path)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		file.Close()
		return nil, fmt.Errorf("slot identity: %w", err)
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		file.Close()
		return nil, fmt.Errorf("slot identity: %s is not a plain file", path)
	}
	return file, nil
}

// trySlotLock is a no-op on Windows: openSlotFile already took the
// exclusive share mode, so re-locking the handle is unnecessary.
func trySlotLock(f *os.File) error {
	_ = f
	return nil
}

// touchTime refreshes a held lock's activity timestamps through the
// descriptor itself, matching the Unix Futimes refresh.
func touchTime(lock *os.File) error {
	h := windows.Handle(lock.Fd())
	now := time.Now()
	ft := windows.NsecToFiletime(now.UnixNano())
	return windows.SetFileTime(h, nil, &ft, &ft)
}
