//go:build !windows

package node

import (
	"os"
	"syscall"
	"time"
)

// slotNoFollow keeps a symlinked lock name from standing in for a real
// lock file on Unix, matching the historical O_NOFOLLOW behavior.
const slotNoFollow = syscall.O_NOFOLLOW

// openSlotFile opens a slot lock file with the historical os.OpenFile
// semantics: O_CREATE materializes the file, O_NOFOLLOW (when requested)
// rejects symlinked names.
func openSlotFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag, perm)
}

// trySlotLock takes the slot exclusively and without blocking, returning
// syscall.EWOULDBLOCK when another holder keeps it.
func trySlotLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// touchTime refreshes a held lock's activity timestamps through the
// descriptor itself — Futimes never follows a symlink out of the runtime
// root.
func touchTime(lock *os.File) error {
	tv := syscall.NsecToTimeval(time.Now().UnixNano())
	return syscall.Futimes(int(lock.Fd()), []syscall.Timeval{tv, tv})
}

// slotOpenBusy reports whether an open failure is a lock-contention
// conflict countable as occupancy. On Unix contention only surfaces
// through flock, never the open itself, so this is always false: an
// open that fails here is an unknown error and must be reported, not
// counted as an active holder.
func slotOpenBusy(err error) bool {
	return false
}
