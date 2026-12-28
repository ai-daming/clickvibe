package team

// Worktree-side checkenv Reader (issue #1020 wave 2, Team half): exact,
// bounded, read-only access to the files of the current copy — the same
// worktree the formal local checks actually run in, so a re-verification,
// recovery run, synthesized candidate or an uncommitted copy is judged from
// its own files every time. No repository code is executed; the reader only
// reads bytes.

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

// checkenvReadCap bounds one file read (issue #1020: bounded original-file
// reads). A file at or under the cap is served complete; a larger file
// returns its first checkenvReadCap bytes with Complete=false, which the
// contract classifies as an unknown with cause truncated — never as a
// missing hard constraint.
const checkenvReadCap = 1 << 20

// worktreeReader serves checkenv.Reader over one checkout root. All reads
// stay inside that root: absolute paths, "..", empty paths and any path
// whose symlink resolution escapes the root are refused, so a declared
// version file can never pull bytes from outside the copy being judged.
type worktreeReader struct {
	root string
}

// newWorktreeReader builds the Reader for the copy rooted at root. The root
// itself is resolved once at construction; a root that cannot be resolved
// yields a reader whose every read fails — callers treat that as unknowns,
// not as a check failure.
func newWorktreeReader(root string) worktreeReader {
	return worktreeReader{root: root}
}

// Read implements checkenv.Reader. Missing files return checkenv.ErrNotFound
// (unknown, cause missing); a truncated read returns partial bytes with
// Complete=false (unknown, cause truncated); any other failure — path
// escape, symlink escape, unreadable file — returns the error (unknown,
// cause error). Read state is never lost: the caller can always tell what
// it actually received.
func (r worktreeReader) Read(_ context.Context, name string) (checkenv.File, error) {
	clean, err := checkenvRelPath(name)
	if err != nil {
		return checkenv.File{}, err
	}
	full := filepath.Join(r.root, filepath.FromSlash(clean))
	// Resolve symlinks on both sides so an in-repo symlink pointing outside
	// the copy is refused, while a symlink inside the copy reads normally.
	realRoot, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		return checkenv.File{}, err
	}
	real, err := filepath.EvalSymlinks(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return checkenv.File{}, checkenv.ErrNotFound
		}
		return checkenv.File{}, err
	}
	if !containsPath(realRoot, real) {
		return checkenv.File{}, errors.New("checkenv: path escapes the snapshot copy: " + clean)
	}
	info, err := os.Lstat(real)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return checkenv.File{}, checkenv.ErrNotFound
		}
		return checkenv.File{}, err
	}
	if !info.Mode().IsRegular() {
		return checkenv.File{}, errors.New("checkenv: not a regular file in the snapshot copy: " + clean)
	}
	f, err := os.Open(real)
	if err != nil {
		return checkenv.File{}, err
	}
	defer f.Close()
	data := make([]byte, checkenvReadCap)
	n, err := io.ReadFull(f, data)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return checkenv.File{Data: data[:n], Complete: true}, nil
	}
	if err != nil {
		return checkenv.File{}, err
	}
	// The buffer filled exactly: read one more byte to decide complete vs
	// truncated, keeping the first cap bytes as the partial state.
	var probe [1]byte
	if _, perr := f.Read(probe[:]); perr == nil {
		return checkenv.File{Data: data, Complete: false}, nil
	} else if !errors.Is(perr, io.EOF) {
		return checkenv.File{}, perr
	}
	return checkenv.File{Data: data, Complete: true}, nil
}

// checkenvRelPath normalizes a snapshot-relative file reference: the path
// must be slash-separated, non-empty, non-absolute and local to the copy
// root. The returned path is the cleaned slash form used for Join and for
// diagnostics, so every refusal names the original reference.
func checkenvRelPath(name string) (string, error) {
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
