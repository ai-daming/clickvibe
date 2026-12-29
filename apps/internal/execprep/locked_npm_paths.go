package execprep

// Filesystem-safe helpers for the locked npm restoration planner. Every
// metadata path and lock key must stay inside the current worktree: paths
// are walked component by component with Lstat, symlink targets are
// resolved and checked against the canonical worktree root, and reads go
// through checkenv's shared bounded worktree reader rather than
// os.ReadFile.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

func lockedJoin(base string, elems ...string) string {
	parts := append([]string{base}, elems...)
	return filepath.Join(parts...)
}

func lockedLstat(path string) (os.FileInfo, error) {
	return os.Lstat(path)
}

// resolveLockedWorktree canonicalizes the worktree root once. A missing
// worktree is not a malformed request: the caller simply has no provable
// checkout to inspect and the entry is returned unchanged. A worktree that
// exists but cannot be canonicalized is reported.
func resolveLockedWorktree(worktree string) (rootAbs, rootReal string, exists bool, err error) {
	rootAbs = filepath.Clean(worktree)
	if !filepath.IsAbs(rootAbs) {
		abs, absErr := filepath.Abs(rootAbs)
		if absErr != nil {
			return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: worktree %q: %w", worktree, absErr)
		}
		rootAbs = abs
	}
	resolved, evalErr := filepath.EvalSymlinks(rootAbs)
	if evalErr != nil {
		if errors.Is(evalErr, fs.ErrNotExist) {
			return rootAbs, "", false, nil
		}
		return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: worktree %q: %w", worktree, evalErr)
	}
	fi, statErr := os.Stat(resolved)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return rootAbs, "", false, nil
		}
		return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: worktree %q: %w", worktree, statErr)
	}
	if !fi.IsDir() {
		return rootAbs, "", false, nil
	}
	return rootAbs, resolved, true, nil
}

// resolveLockedEntryDir validates the entry's working directory. The
// returned lexical path is what the caller received before (root joined
// with the cleaned relative directory); the real path is the canonical
// target used for all reads and containment checks. A lexical escape or a
// symlink component resolving outside the worktree is a malformed request
// and returns an error. A missing directory is not an escape: the planner
// has no provable lockfile there and returns the entry unchanged.
func resolveLockedEntryDir(rootAbs, rootReal string, rootExists bool, entryDir string) (lexical, real string, exists bool, err error) {
	rel := entryDir
	if rel == "" {
		rel = "."
	}
	rel = filepath.FromSlash(rel)
	if filepath.IsAbs(rel) {
		return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: entry working directory %q escapes the worktree", entryDir)
	}
	clean := filepath.Clean(rel)
	if clean == ".." || !filepath.IsLocal(clean) {
		return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: entry working directory %q escapes the worktree", entryDir)
	}
	lexical = filepath.Join(rootAbs, clean)
	if !rootExists {
		return lexical, "", false, nil
	}
	cur := rootReal
	if clean == "." {
		return lexical, cur, true, nil
	}
	for _, seg := range strings.Split(clean, string(filepath.Separator)) {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: entry working directory %q escapes the worktree", entryDir)
		}
		next := filepath.Join(cur, seg)
		fi, lerr := os.Lstat(next)
		if lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				return lexical, "", false, nil
			}
			return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: entry working directory %q: %w", entryDir, lerr)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			resolved, rerr := filepath.EvalSymlinks(next)
			if rerr != nil {
				return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: entry working directory %q: %w", entryDir, rerr)
			}
			if !lockedWithin(rootReal, resolved) {
				return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: entry working directory %q escapes the worktree", entryDir)
			}
			rfi, serr := os.Stat(resolved)
			if serr != nil {
				if errors.Is(serr, fs.ErrNotExist) {
					return lexical, "", false, nil
				}
				return "", "", false, fmt.Errorf("execprep: LockedNPMInstall: entry working directory %q: %w", entryDir, serr)
			}
			if !rfi.IsDir() {
				return lexical, "", false, nil
			}
			cur = resolved
			continue
		}
		if !fi.IsDir() {
			return lexical, "", false, nil
		}
		cur = next
	}
	return lexical, cur, true, nil
}

// lockedWithin reports whether p is root itself or lies under root. Both
// paths are already resolved; this is the same containment rule the shared
// checkenv worktree reader applies.
func lockedWithin(root, p string) bool {
	if root == "" || p == "" {
		return false
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	if strings.EqualFold(rel, ".") {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// lockedReaderPath converts one in-worktree file path to the slash form
// checkenv's reader requires.
func lockedReaderPath(rootReal, full string) (string, error) {
	if !lockedWithin(rootReal, full) {
		return "", fmt.Errorf("path escapes the worktree")
	}
	rel, err := filepath.Rel(rootReal, full)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == "" {
		return "", fmt.Errorf("path is the worktree root")
	}
	return filepath.ToSlash(rel), nil
}

// readWorktreeFile reads one in-worktree file through the shared bounded
// checkenv worktree reader, refusing path/symlink escapes and FIFOs or
// other non-regular files. An incomplete (truncated) read is reported as
// an error because a partial metadata file never proves anything.
func readWorktreeFile(ctx context.Context, reader checkenv.Reader, rootReal, full string) ([]byte, error) {
	rel, err := lockedReaderPath(rootReal, full)
	if err != nil {
		return nil, err
	}
	f, err := reader.Read(ctx, rel)
	if err != nil {
		return nil, err
	}
	if !f.Complete {
		return nil, fmt.Errorf("%s: complete metadata read required (cap %d bytes)", rel, checkenv.ReadCap)
	}
	return f.Data, nil
}

// resolveLockedContained walks one lock/file path component by component
// beneath baseReal. Every existing symlink component is resolved and must
// stay inside rootReal; a missing suffix is reported as not existing while
// still proving the existing prefix stays inside the worktree. Any
// escaping, dangling or unreadable component returns an error, which the
// planner treats as unsupported state (no automatic install).
func resolveLockedContained(baseReal, rootReal, relSlash string) (real string, exists, isDir bool, err error) {
	if relSlash == "" {
		return "", false, false, fmt.Errorf("empty metadata path")
	}
	if strings.ContainsRune(relSlash, '\\') {
		return "", false, false, fmt.Errorf("metadata path %q contains a backslash", relSlash)
	}
	if path.IsAbs(relSlash) || filepath.IsAbs(relSlash) {
		return "", false, false, fmt.Errorf("metadata path %q is absolute", relSlash)
	}
	clean := path.Clean(relSlash)
	if clean != relSlash || clean == "." || clean == ".." {
		return "", false, false, fmt.Errorf("metadata path %q is not a clean relative path", relSlash)
	}
	cur := baseReal
	for _, seg := range strings.Split(relSlash, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false, false, fmt.Errorf("metadata path %q escapes the worktree", relSlash)
		}
		next := filepath.Join(cur, seg)
		fi, lerr := os.Lstat(next)
		if lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				return "", false, false, nil
			}
			return "", false, false, lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			resolved, rerr := filepath.EvalSymlinks(next)
			if rerr != nil {
				return "", false, false, fmt.Errorf("metadata path %q symlink: %w", relSlash, rerr)
			}
			if !lockedWithin(rootReal, resolved) {
				return "", false, false, fmt.Errorf("metadata path %q escapes the worktree", relSlash)
			}
			cur = resolved
			continue
		}
		cur = next
	}
	fi, serr := os.Stat(cur)
	if serr != nil {
		if errors.Is(serr, fs.ErrNotExist) {
			return "", false, false, nil
		}
		return "", false, false, serr
	}
	return cur, true, fi.IsDir(), nil
}

// lockPathsContained validates every key in a lock tree stays beneath the
// entry directory and the current worktree, including through existing
// symlink components. It never opens or reads any of these paths.
func lockPathsContained(baseReal, rootReal string, tree lockTree) bool {
	for key := range tree {
		if _, _, _, err := resolveLockedContained(baseReal, rootReal, key); err != nil {
			return false
		}
	}
	return true
}

// nodeModulesDirectorySafe reports whether node_modules is absent or a
// real directory inside the entry directory. A symlink (even one pointing
// elsewhere inside the worktree), file, FIFO or unreadable directory is
// unsafe: npm ci removes entries beneath node_modules, so the planner
// declines automatic installation rather than risk following it.
func nodeModulesDirectorySafe(realDir string) (safe, present bool) {
	fi, err := os.Lstat(filepath.Join(realDir, "node_modules"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, false
		}
		return false, false
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false, true
	}
	return true, true
}
