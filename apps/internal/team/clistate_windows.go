//go:build windows

package team

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// installCLIState places one privateCLI manifest entry into the private
// state directory as an independent copy. Normal Windows accounts cannot
// create symlinks, and a copy keeps every private edit from reaching the
// host original. Untrusted state links are never followed: symlinks,
// junctions and every other reparse or irregular entry (Go reports them
// as ModeSymlink or ModeIrregular instead of a regular file or directory)
// fail the preparation with a sanitized error instead of being silently
// omitted — a clearly existing entry that cannot be prepared is a failed
// preparation, never a hidden hole that still reports success. Regular
// files are copied by content and real directories are copied recursively
// under the same rule.
func installCLIState(name, file, path, dest string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s: refusing to copy reparse point", file)
	}
	if info.Mode().IsRegular() {
		return copyCLIFile(path, dest, info.Mode().Perm())
	}
	if !info.IsDir() {
		return fmt.Errorf("%s: not a regular file or directory", file)
	}
	return copyCLIDir(path, dest)
}

// copyCLIDir copies a host state directory below dest with the same
// never-follow-links rule as installCLIState. WalkDir reports each entry
// with Lstat semantics, so a junction or symlink inside the tree is a
// non-directory entry that fails the copy with the entry's own name instead
// of being descended into or silently dropped.
func copyCLIDir(src, dest string) error {
	if err := os.Mkdir(dest, 0700); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if full == src {
			return nil
		}
		rel, err := filepath.Rel(src, full)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s: refusing to copy reparse point", rel)
		}
		if d.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: not a regular file", rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return copyCLIFile(full, target, info.Mode().Perm())
	})
}

// copyCLIFile copies one regular file by content. The source is opened
// without following a reparse point, so a link swapped in after the
// directory walk is rejected instead of read through.
func copyCLIFile(src, dest string, perm fs.FileMode) error {
	in, err := openReadNoFollow(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// captureStateAuthDigest records the content digest of the freshly prepared
// private state auth.json, after the state exists and before the model runs.
// Windows state entries are plain copies, so this baseline is the only way
// syncBackCodexOAuth can tell an untouched copy (nothing rotated: never
// write back) from a copy the CLI rewrote during the run. The read never
// follows a reparse point and stays within the auth.json size cap.
func captureStateAuthDigest(argv []string, state string) string {
	if state == "" || !isCodexCLI(argv) {
		return ""
	}
	data, err := readPrivateStateAuth(filepath.Join(state, "auth.json"))
	if err != nil {
		return ""
	}
	return stateAuthDigest(data)
}
