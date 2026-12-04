// Package sysproc centralizes the OS primitives shared by the daemon
// control plane and its detached execution plane (design doc
// docs/design/hot-upgrade.md §4): non-blocking file locks, detached
// session / process group exec setup, process-group signalling, pid
// identity inspection that survives pid reuse, and private Unix domain
// sockets.
//
// Errors always wrap the underlying OS cause; typed sentinels
// (ErrLockBusy, ErrProcessAbsent) let callers distinguish contention
// and definite absence from real inspection failures, which surface as
// errors so callers can fail closed. No helper retries on its own.
package sysproc

import "errors"

// ErrLockBusy reports that an exclusive file lock is held by another
// process. Returned (wrapped) by TryLock.
var ErrLockBusy = errors.New("file lock is held by another process")

// ErrProcessAbsent reports that a pid definitely does not exist (it
// exited and was reaped, or was never valid) or has definitively
// completed as an unreaped zombie. It is distinct from an inspection
// failure, which surfaces as a plain error so callers fail closed.
var ErrProcessAbsent = errors.New("process is absent")
