//go:build !linux

package runlog

import (
	"errors"
	"os"
)

// copyDataExtents is unavailable outside Linux: the SEEK_DATA/SEEK_HOLE
// lseek whences are a Linux facility, and darwin — the other development
// platform — silently reinterprets them (whence 3 as SEEK_END, whence 4 as
// SEEK_SET) instead of failing. Returning the sentinel before any seek is
// the only faithful option: the caller falls back to one dense pass whose
// content is exact on every platform.
func copyDataExtents(dst, src *os.File, size int64) (int64, error) {
	return 0, errArtifactExtentsUnavailable
}

var errArtifactExtentsUnavailable = errors.New("runlog: extent discovery is unavailable on this platform")
