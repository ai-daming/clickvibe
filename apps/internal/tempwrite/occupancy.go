package tempwrite

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// ErrOccupied reports that another live holder owns the marker: the
// caller must skip the entry without touching, sending or removing it.
var ErrOccupied = errors.New("tempwrite: occupancy held elsewhere")

// TryOccupy claims a cross-process occupancy lock on path: it claims the
// existing marker, creates it when it does not exist yet, and takes the
// non-blocking exclusive lock. Contention — a holder on another
// descriptor or in another process — is reported as ErrOccupied; every
// other error is returned as it is. The lock is released by closing the
// returned file — the last close drops it — never by an explicit unlock.
func TryOccupy(path string) (*os.File, error) {
	f, err := claimMarker(path)
	if errors.Is(err, fs.ErrNotExist) {
		f, err = createMarker(path)
	}
	if err != nil {
		if isLockErr(err) {
			return nil, ErrOccupied
		}
		return nil, err
	}
	if err := lockMarker(f); err != nil {
		f.Close()
		if isLockErr(err) || errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrOccupied
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("tempwrite: occupancy marker is not a regular file")
	}
	return f, nil
}
