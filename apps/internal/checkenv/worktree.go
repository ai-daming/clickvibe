// Worktree-side checkenv Reader (issue #1020 wave 2, shared half): exact,
// bounded, read-only access to the files of one checkout copy — the same
// copy the command about to run actually executes in, so a formal local
// check, a re-verification, a synthesized candidate or an uncommitted copy
// is judged from its own files every time. No repository code is executed;
// the reader only reads bytes.
//
// This is the single shared implementation (issue #1021): the Team entry
// and the shared execution preparation both derive their facts through it,
// so there is never a second parser or a second path-escape rule.
package checkenv

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ReadCap bounds one file read (issue #1020: bounded original-file reads).
// A file at or under the cap is served complete; a larger file returns its
// first readCap bytes with Complete=false, which the contract classifies as
// an unknown with cause truncated — never as a missing hard constraint.
// ReadCap is the per-file read bound: a larger file is served as its
// first ReadCap bytes with Complete=false (an unknown with cause
// truncated, never a missing hard constraint).
const ReadCap = 1 << 20

// NewWorktreeReader builds the Reader for the copy rooted at root. The root
// itself is resolved once per read; a root that cannot be resolved yields a
// reader whose every read fails — callers treat that as unknowns, not as a
// check failure.
func NewWorktreeReader(root string) Reader {
	return worktreeReader{root: root}
}

// worktreeReader serves Reader over one checkout root. All reads stay
// inside that root: absolute paths, "..", empty paths and any path whose
// symlink resolution escapes the root are refused, so a declared version
// file can never pull bytes from outside the copy being judged.
type worktreeReader struct {
	root string
}

// Read implements Reader. Missing files return ErrNotFound (unknown, cause
// missing); a truncated read returns partial bytes with Complete=false
// (unknown, cause truncated); any other failure — path escape, symlink
// escape, unreadable file — returns the error (unknown, cause error). Read
// state is never lost: the caller can always tell what it actually
// received.
func (r worktreeReader) Read(_ context.Context, name string) (File, error) {
	clean, err := relPath(name)
	if err != nil {
		return File{}, err
	}
	full := filepath.Join(r.root, filepath.FromSlash(clean))
	// Resolve symlinks on both sides so an in-repo symlink pointing outside
	// the copy is refused, while a symlink inside the copy reads normally.
	realRoot, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		return File{}, err
	}
	real, err := filepath.EvalSymlinks(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return File{}, ErrNotFound
		}
		return File{}, err
	}
	if !containsPath(realRoot, real) {
		return File{}, errors.New("checkenv: path escapes the snapshot copy: " + clean)
	}
	info, err := os.Lstat(real)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return File{}, ErrNotFound
		}
		return File{}, err
	}
	if !info.Mode().IsRegular() {
		return File{}, errors.New("checkenv: not a regular file in the snapshot copy: " + clean)
	}
	f, err := os.Open(real)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	data := make([]byte, ReadCap)
	n, err := io.ReadFull(f, data)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return File{Data: data[:n], Complete: true}, nil
	}
	if err != nil {
		return File{}, err
	}
	// The buffer filled exactly: read one more byte to decide complete vs
	// truncated, keeping the first cap bytes as the partial state.
	var probe [1]byte
	if _, perr := f.Read(probe[:]); perr == nil {
		return File{Data: data, Complete: false}, nil
	} else if !errors.Is(perr, io.EOF) {
		return File{}, perr
	}
	return File{Data: data, Complete: true}, nil
}

// Dirs implements DirLister: it lists the repository-relative directories
// under dir (excluding dir itself) up to maxDepth levels. Symlinked
// directories are followed only while they stay inside the copy root, the
// same containment rule Read applies; anything escaping the root is skipped.
//
// The walk is bounded by the caller's maxDepth and context, and it never
// descends into a generated, vendored or tool-owned tree (skippedDeclDirs)
// nor into a directory it has already visited: an in-repo symlink that points
// at an ancestor or a sibling is reported once and not re-walked, so a cycle
// can neither duplicate nor loop. Every directory costs at most one visit;
// a closed directory is skipped rather than reported. The cap maxDiscoverDirs
// bounds the result, so a large repository stays a bounded cost: the walk
// stops descending once the cap is reached and the rest of the tree is
// never stat'ed.
func (r worktreeReader) Dirs(ctx context.Context, dir string, maxDepth int) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rel, err := relPath(dir)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		return nil, err
	}
	start := filepath.Join(realRoot, filepath.FromSlash(rel))
	info, err := os.Lstat(start)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}
	if maxDepth < 0 {
		maxDepth = 0
	}
	max := maxDiscoverDirs
	if max < 1 {
		max = 1
	}
	var out []string
	visited := map[string]bool{realRoot: true, start: true}
	var walk func(abs, relDir string, depth int)
	walk = func(abs, relDir string, depth int) {
		if depth > maxDepth || len(out) >= max || ctx.Err() != nil {
			return
		}
		entries, err := os.ReadDir(abs)
		if err != nil {
			return
		}
		for _, e := range entries {
			if len(out) >= max {
				return
			}
			if ctx.Err() != nil {
				return
			}
			if e.IsDir() && skippedDeclDirs[e.Name()] {
				continue
			}
			if !e.IsDir() && e.Type()&os.ModeSymlink == 0 {
				continue
			}
			childAbs := filepath.Join(abs, e.Name())
			realChild, err := filepath.EvalSymlinks(childAbs)
			if err != nil || !containsPath(realRoot, realChild) {
				continue
			}
			ci, err := os.Stat(realChild)
			if err != nil || !ci.IsDir() {
				continue
			}
			if skippedDeclDirs[e.Name()] {
				continue
			}
			if visited[realChild] {
				continue
			}
			visited[realChild] = true
			childRel := e.Name()
			if relDir != "." && relDir != "" {
				childRel = path.Join(relDir, e.Name())
			}
			out = append(out, childRel)
			walk(realChild, childRel, depth+1)
		}
	}
	walk(start, ".", 1)
	return out, ctx.Err()
}

// relPath normalizes a snapshot-relative file reference: the path must be
// slash-separated, non-empty, non-absolute and local to the copy root. The
// returned path is the cleaned slash form used for Join and for
// diagnostics, so every refusal names the original reference.
func relPath(name string) (string, error) {
	if name == "" {
		return "", errors.New("checkenv: empty file path")
	}
	if path.IsAbs(name) || filepath.IsAbs(name) {
		return "", errors.New("checkenv: absolute file path: " + name)
	}
	clean := path.Clean(name)
	if clean == ".." || path.IsAbs(clean) || !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", errors.New("checkenv: path escapes the snapshot copy: " + name)
	}
	return clean, nil
}

// containsPath reports whether path is root itself or lies under root
// (both cleaned; on Windows the comparison is case-insensitive). It is a
// lexical containment check over already-resolved paths.
func containsPath(root, p string) bool {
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
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." && !filepath.IsAbs(rel)
}
