//go:build !linux

package runlog

import (
	"errors"
	"os"
)

// copyDataExtents is unavailable outside Linux. The numbers of the
// SEEK_DATA/SEEK_HOLE lseek whences are not portable: darwin names them the
// other way round (SEEK_HOLE 3, SEEK_DATA 4), so a probe with the Linux
// numbers there asks for a hole first and copies nothing. Returning the
// sentinel before any seek is the only faithful option: the caller falls
// back to one dense pass whose content is exact on every platform.
func copyDataExtents(dst, src *os.File, size int64) (int64, error) {
	return 0, errArtifactExtentsUnavailable
}

var errArtifactExtentsUnavailable = errors.New("runlog: extent discovery is unavailable on this platform")
