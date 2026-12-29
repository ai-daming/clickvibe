// Managed-path hygiene helpers for provisioning: interrupt-safe removal
// of read-only staged trees, and verification that every managed cache
// path component is a real directory. These run under the per-release
// lock and the shared tool-cache lease taken by Acquire.
package provision

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// forceRemoveAll removes path even when parts of the tree are read-only.
// An interruption after tightenModes (or any failure past it) can leave a
// staged tree at 0444/0555, which a plain RemoveAll cannot unlink:
// directories need the write bit to unlink their entries, and Windows
// also refuses to unlink files carrying the read-only attribute. Every
// non-symlink entry is made writable first; symlinks inside the tree are
// removed as entries, never followed.
func forceRemoveAll(path string) error {
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // best effort: RemoveAll reports the real failure
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil // never follow a symlink to chmod its target
		}
		// Clear read-only on every non-symlink entry: Unix needs writable
		// parent directories to unlink children, and Windows also refuses
		// to delete files carrying the read-only attribute.
		_ = os.Chmod(p, 0o700)
		return nil
	})
	return os.RemoveAll(path)
}

// verifyRealDirPath checks that every path component from base down to
// dir exists and is a real directory, creating missing ones with plain
// Mkdir. A swapped-in symlink anywhere between the managed cache root and
// a release parent must never carry lock, staging or release files
// outside the managed cache, so every component is Lstat'ed and refused
// unless it is a real directory. base itself is trusted: Acquire runs on
// a managed layout whose ownership gocache Ensure has validated.
func verifyRealDirPath(base, dir string) error {
	rel, err := filepath.Rel(base, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path %s is not inside the managed cache root %s", dir, base)
	}
	cur := base
	for _, part := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
		if part == "." || part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			if mkErr := os.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				return fmt.Errorf("create managed cache directory %s: %w", cur, mkErr)
			}
			if fi, err = os.Lstat(cur); err != nil {
				return fmt.Errorf("inspect managed cache directory %s: %w", cur, err)
			}
		} else if err != nil {
			return fmt.Errorf("inspect managed cache directory %s: %w", cur, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("managed cache path %s traverses %s, which is not a real directory", dir, cur)
		}
	}
	return nil
}
