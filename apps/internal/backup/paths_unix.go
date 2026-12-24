//go:build !windows

package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// pathsIndependent is the Unix independence verdict behind
// CheckIndependent: both locations must exist and sit on different
// filesystem devices. Two plain directories of one filesystem share a
// device, so independence cannot be determined and the source is
// preserved. A device that cannot be read is treated as unknown and
// keeps the existing Unix behaviour of falling through to the caller.
func pathsIndependent(a, b string) error {
	ia, err := os.Stat(a)
	if err != nil {
		return fmt.Errorf("%w: backup destination %s: %v", ErrNotIndependent, a, err)
	}
	ib, err := os.Stat(b)
	if err != nil {
		return fmt.Errorf("%w: other location %s: %v", ErrNotIndependent, b, err)
	}
	da, db := deviceID(ia), deviceID(ib)
	if da != 0 && db != 0 && da == db {
		return fmt.Errorf("%w: %s and %s are on the same filesystem device %d", ErrNotIndependent, a, b, da)
	}
	return nil
}

// deviceID extracts the st_dev of a stat'ed path; 0 means unknown.
func deviceID(info os.FileInfo) uint64 {
	if s, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(s.Dev)
	}
	return 0
}

// pathsOverlap reports whether two cleaned absolute paths overlap.
// The comparison is literal: on Linux there is no case folding, short
// names or joins to fold away, so a plain separator-boundary prefix
// comparison is the verdict.
func pathsOverlap(t, s string) bool {
	ts := t + string(filepath.Separator)
	ss := s + string(filepath.Separator)
	return strings.HasPrefix(ts, ss) || strings.HasPrefix(ss, ts)
}
