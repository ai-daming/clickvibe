//go:build windows

package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// GetFinalPathNameByHandle flag values (not exported by x/sys):
// VOLUME_NAME_GUID asks for the canonical form with the volume GUID, so
// two spellings of the same file (case variants, 8.3 short names, joins
// and symlinks) collapse to one path; FILE_NAME_NORMALIZED is 0.
const (
	fileNameNormalized = 0x0
	volumeNameGUID     = 0x1
)

// finalPath opens the path and returns its canonical final path,
// lowercased, or false when the path cannot be resolved. Failure here
// always means "undetermined", never "independent".
func finalPath(p string) (string, bool) {
	f, err := os.Open(p)
	if err != nil {
		return "", false
	}
	defer f.Close()
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), fileNameNormalized|volumeNameGUID)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return "", false
	}
	return strings.ToLower(windows.UTF16ToString(buf[:n])), true
}

// volumeGUID returns the volume prefix (\\?\volume{guid}) of a
// lowercased final path only when it is well formed; drive letters,
// UNC paths and anything else return "" so callers fail closed.
func volumeGUID(final string) string {
	const prefix = `\\?\volume{`
	if !strings.HasPrefix(final, prefix) {
		return ""
	}
	rest := final[len(prefix):]
	end := strings.IndexByte(rest, '}')
	if end < 0 {
		return ""
	}
	guid := rest[:end]
	if _, err := windows.GUIDFromString("{" + guid + "}"); err != nil {
		return ""
	}
	return prefix + guid + "}"
}

// resolveIdentity maps an absolute path onto filesystem identity: the
// deepest existing ancestor is resolved through its final path (which
// folds case, short names and joins), and the remaining not-yet-created
// tail segments are compared case-insensitively — a tail that does not
// exist cannot yet have aliases of its own.
func resolveIdentity(p string) (string, bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	cur := filepath.Clean(abs)
	var tail []string
	for {
		if fi, err := os.Stat(cur); err == nil {
			if !fi.IsDir() && len(tail) > 0 {
				// Identity below a non-directory is not a path; refuse.
				return "", false
			}
			break
		} else if os.IsNotExist(err) {
			parent := filepath.Dir(cur)
			if parent == cur {
				return "", false
			}
			tail = append([]string{filepath.Base(cur)}, tail...)
			cur = parent
		} else {
			return "", false
		}
	}
	final, ok := finalPath(cur)
	if !ok {
		return "", false
	}
	for _, seg := range tail {
		final += "\\" + strings.ToLower(seg)
	}
	return final, true
}

// literalOverlap folds case on two cleaned absolute paths and compares
// at separator boundaries: paths that are equal or nested by spelling
// always overlap.
func literalOverlap(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	a, b = strings.TrimRight(a, `\`), strings.TrimRight(b, `\`)
	return a == b || strings.HasPrefix(a, b+`\`) || strings.HasPrefix(b, a+`\`)
}

// pathsIndependent is the Windows independence verdict behind
// CheckIndependent: the locations must not overlap by spelling, must
// not be the same existing file (os.SameFile), must not nest by
// canonical identity, and must sit on different volumes proven by
// well-formed volume GUIDs. Anything undeterminable — an unresolvable
// path or an unknown volume form — fails closed so the local source is
// never released.
func pathsIndependent(a, b string) error {
	aa, ab := a, b
	if literalOverlap(aa, ab) {
		return fmt.Errorf("%w: %s contains or is contained by %s", ErrNotIndependent, a, b)
	}
	if ai, err := os.Stat(aa); err == nil {
		if bi, err := os.Stat(ab); err == nil && os.SameFile(ai, bi) {
			return fmt.Errorf("%w: %s and %s are the same location", ErrNotIndependent, a, b)
		}
	}
	fa, oka := finalPath(aa)
	fb, okb := finalPath(ab)
	if !oka {
		return fmt.Errorf("%w: cannot resolve final path of backup destination %s", ErrNotIndependent, a)
	}
	if !okb {
		return fmt.Errorf("%w: cannot resolve final path of other location %s", ErrNotIndependent, b)
	}
	if literalOverlap(fa, fb) {
		return fmt.Errorf("%w: %s contains or is contained by %s", ErrNotIndependent, a, b)
	}
	va, vb := volumeGUID(fa), volumeGUID(fb)
	if va == "" || vb == "" {
		return fmt.Errorf("%w: volume of %s or %s is unknown", ErrNotIndependent, a, b)
	}
	if va == vb {
		return fmt.Errorf("%w: %s and %s are on the same volume %s", ErrNotIndependent, a, b, va)
	}
	return nil
}

// pathsOverlap reports whether two cleaned absolute paths overlap at
// the filesystem level: either by literal spelling (case-insensitive
// containment) or by resolved identity, which folds case aliases, 8.3
// short names and joins and also refuses cross-volume mount points
// inside a source, since a nested canonical path is containment
// regardless of which volume serves the tail. Any path that cannot be
// resolved is treated as overlapping: restore fails closed instead of
// risking a live source.
func pathsOverlap(t, s string) bool {
	if literalOverlap(t, s) {
		return true
	}
	tf, tok := resolveIdentity(t)
	sf, sok := resolveIdentity(s)
	if !tok || !sok {
		return true
	}
	return literalOverlap(tf, sf)
}
