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

// lexicalOverlap is the separator-boundary prefix comparison between
// two cleaned absolute paths. A bare "/" root contains any absolute
// path.
func lexicalOverlap(t, s string) bool {
	t = strings.TrimSuffix(t, string(filepath.Separator))
	s = strings.TrimSuffix(s, string(filepath.Separator))
	ts := t + string(filepath.Separator)
	ss := s + string(filepath.Separator)
	return strings.HasPrefix(ts, ss) || strings.HasPrefix(ss, ts)
}

// canonicalPath resolves the deepest existing ancestor of a cleaned
// absolute path with EvalSymlinks and reattaches the not-yet-created
// tail as one join. Failure to resolve is reported as false so callers
// can fail closed.
func canonicalPath(p string) (string, bool) {
	cur := filepath.Clean(p)
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	real, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", false
	}
	return filepath.Clean(filepath.Join(real, strings.TrimPrefix(p, cur))), true
}

// pathsOverlap reports whether two cleaned absolute paths overlap.
// The literal separator-boundary comparison is the primary verdict; a
// canonical comparison through the resolved deepest existing ancestor
// additionally catches a target that reaches a live path through a
// directory link. Any path that cannot be resolved is treated as
// overlapping: restore fails closed instead of risking a live source.
func pathsOverlap(t, s string) bool {
	if lexicalOverlap(t, s) {
		return true
	}
	tc, tok := canonicalPath(t)
	sc, sok := canonicalPath(s)
	if !tok || !sok {
		return true
	}
	return lexicalOverlap(tc, sc)
}
