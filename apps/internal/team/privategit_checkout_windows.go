//go:build windows

package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// privateGitOverrides pin the private clone's checkout semantics on every
// invocation (issue #904 C): hooks, fsmonitor and signing stay off
// regardless of the member's own configuration, binary content never meets
// a text conversion, and representable long paths stay checkable — each as
// a per-command override, never a change to the user's global Git
// configuration.
var privateGitOverrides = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=false",
	"-c", "commit.gpgsign=false",
	"-c", "core.autocrlf=false",
	"-c", "core.longpaths=true",
}

// checkoutPrivateCopy materializes the detached checkout with the same
// per-command checkout semantics the private operations carry, so the copy
// starts from the pinned semantics instead of whatever the member's global
// Git configuration dictates.
func checkoutPrivateCopy(ctx context.Context, wt, at string) error {
	checkout := append(append([]string{"git", "-C", wt}, privateGitOverrides...), "checkout", "--detach", at)
	if _, err := runCmd(ctx, checkout, wt, ""); err != nil {
		return fmt.Errorf("detach checkout: %v", err)
	}
	return nil
}

// verifyPrivateCheckout refuses a private copy whose checkout could not be
// represented exactly. Git status supplies the normal modification check;
// the actual filesystem attributes independently refuse folded case
// collisions (including parent-directory aliases) and plain-file symlinks.
func verifyPrivateCheckout(ctx context.Context, wt string) error {
	tree, err := privateGit(ctx, wt, "", "ls-tree", "-r", "-z", "HEAD")
	if err != nil {
		return fmt.Errorf("checkout fidelity check: %s", privateGitCommandFailure("ls-tree", err, tree))
	}
	entries := checkoutTreeEntries(tree)
	if err := verifyCheckoutFoldedPaths(wt, entries); err != nil {
		return err
	}
	st, err := privateGit(ctx, wt, "", "status", "--porcelain", "-z", "--untracked-files=no")
	if err != nil {
		return fmt.Errorf("checkout fidelity check: %s", privateGitCommandFailure("status", err, st))
	}
	if strings.TrimSpace(st) != "" {
		if conflict, want, got := checkoutCaseConflict(tree); conflict {
			return fmt.Errorf("checkout cannot represent the tree exactly on this filesystem: paths differing only in case (%s and %s) collapse into one file", oneLine(want), oneLine(got))
		}
		return fmt.Errorf("checkout cannot represent the commit exactly: git reports unexplained state %s", oneLine(statusEntries(st)))
	}
	for _, entry := range entries {
		if entry.mode != "120000" {
			continue
		}
		fi, lerr := os.Lstat(filepath.Join(wt, filepath.FromSlash(entry.path)))
		if lerr != nil {
			return fmt.Errorf("checkout fidelity check: %v", lerr)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("checkout cannot represent the tree exactly on this filesystem: entry %s is a symlink in the commit but was checked out as a regular file", oneLine(entry.path))
		}
	}
	return nil
}

type checkoutTreeEntry struct {
	mode string
	path string
}

func checkoutTreeEntries(tree string) []checkoutTreeEntry {
	var entries []checkoutTreeEntry
	for _, entry := range strings.Split(tree, "\x00") {
		// "<mode> <type> <sha>\t<path>": the tab sits after mode, type and
		// a full 40- or 64-hex object name (52 or 76 leading characters).
		tab := strings.IndexByte(entry, '\t')
		if tab != 6+1+4+1+40 && tab != 6+1+4+1+64 {
			continue
		}
		entries = append(entries, checkoutTreeEntry{mode: entry[:6], path: entry[tab+1:]})
	}
	return entries
}

// verifyCheckoutFoldedPaths verifies that every pair of tree paths and
// parent-directory prefixes differing only in case resolves to distinct
// filesystem objects. Git status alone can report clean when two same-content
// names fold onto one existing file.
func verifyCheckoutFoldedPaths(wt string, entries []checkoutTreeEntry) error {
	for _, group := range checkoutFoldedGroups(entries) {
		if len(group) < 2 {
			continue
		}
		for i := 0; i < len(group); i++ {
			for j := i + 1; j < len(group); j++ {
				left, right := group[i], group[j]
				fi, err := os.Stat(filepath.Join(wt, filepath.FromSlash(left.path)))
				if err != nil {
					return fmt.Errorf("checkout fidelity check: %s %s: %v", checkoutPathKind(left), oneLine(left.path), err)
				}
				fj, err := os.Stat(filepath.Join(wt, filepath.FromSlash(right.path)))
				if err != nil {
					return fmt.Errorf("checkout fidelity check: %s %s: %v", checkoutPathKind(right), oneLine(right.path), err)
				}
				if !os.SameFile(fi, fj) {
					continue
				}
				switch {
				case left.directory && right.directory:
					return fmt.Errorf("checkout cannot represent the tree exactly on this filesystem: parent directories differing only in case (%s and %s) alias the same directory", oneLine(left.path), oneLine(right.path))
				case !left.directory && !right.directory:
					return fmt.Errorf("checkout cannot represent the tree exactly on this filesystem: paths differing only in case (%s and %s) collapse into one file", oneLine(left.path), oneLine(right.path))
				default:
					return fmt.Errorf("checkout cannot represent the tree exactly on this filesystem: paths differing only in case (%s and %s) alias one file or directory", oneLine(left.path), oneLine(right.path))
				}
			}
		}
	}
	return nil
}

func checkoutPathKind(node checkoutFoldedNode) string {
	if node.directory {
		return "parent directory"
	}
	return "path"
}

type checkoutFoldedNode struct {
	path      string
	directory bool
}

// checkoutFoldedGroups groups every leaf path and parent-directory prefix by
// its case-folded spelling, retaining each distinct original spelling once.
func checkoutFoldedGroups(entries []checkoutTreeEntry) [][]checkoutFoldedNode {
	index := map[string]int{}
	var groups [][]checkoutFoldedNode
	add := func(path string, directory bool) {
		key := strings.ToLower(path)
		i, ok := index[key]
		if !ok {
			index[key] = len(groups)
			groups = append(groups, []checkoutFoldedNode{{path: path, directory: directory}})
			return
		}
		for k := range groups[i] {
			if groups[i][k].path == path {
				if !directory {
					groups[i][k].directory = false
				}
				return
			}
		}
		groups[i] = append(groups[i], checkoutFoldedNode{path: path, directory: directory})
	}
	for _, entry := range entries {
		add(entry.path, false)
		parts := strings.Split(entry.path, "/")
		for i := 1; i < len(parts); i++ {
			add(strings.Join(parts[:i], "/"), true)
		}
	}
	return groups
}

// statusEntries renders the NUL-separated porcelain status for diagnostics.
func statusEntries(st string) string {
	var names []string
	for _, entry := range strings.Split(st, "\x00") {
		if entry == "" {
			continue
		}
		names = append(names, entry)
	}
	return strings.Join(names, "; ")
}

// checkoutCaseConflict reports whether the NUL-separated ls-tree listing
// holds two paths that differ only in case, and returns the first such pair.
func checkoutCaseConflict(list string) (bool, string, string) {
	seen := map[string]string{}
	for _, entry := range strings.Split(list, "\x00") {
		tab := strings.IndexByte(entry, '\t')
		if tab <= 0 {
			continue
		}
		path := entry[tab+1:]
		lower := strings.ToLower(path)
		if prev, ok := seen[lower]; ok {
			return true, prev, path
		}
		seen[lower] = path
	}
	return false, "", ""
}
