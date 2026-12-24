//go:build windows

package team

// The Windows checkout-fidelity refusals (#904 C): a case-conflicting tree
// collapses on a case-insensitive volume and a symlink entry materializes
// as a plain text file under core.symlinks=false — both must fail the
// private copy explicitly instead of silently breaking the
// copy-equals-commit premise. Every fixture is plumbing-only, so the tests
// run as an ordinary Windows user without symlink privilege and without
// Skip.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckoutFidelityRefusesCaseCollapse(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	conflict := stage2PlumbingCommit(t, repo, "case conflict", stage2CaseConflictSpec(t, repo))

	wt := stage2SharedClone(t, repo)
	err := preparePrivateRepo(t.Context(), repo, wt, conflict)
	if err == nil {
		t.Fatal("a case-conflicting tree was checked out on a case-insensitive volume without an explicit failure")
	}
	if !strings.Contains(err.Error(), "case") {
		t.Fatalf("failure must name the case conflict: %v", err)
	}
}

func TestCheckoutFidelityRefusesPlainFileSymlink(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	symlink := stage2PlumbingCommit(t, repo, "symlink entry", stage2SymlinkSpec(t, repo))

	wt := stage2SharedClone(t, repo)
	// Reproduce git's no-symlink-support materialization explicitly: the
	// clone checks the symlink entry out as a plain text file.
	stage2Git(t, wt, "config", "core.symlinks", "false")
	err := preparePrivateRepo(t.Context(), repo, wt, symlink)
	if err == nil {
		t.Fatal("a symlink entry materialized as a plain file must fail the checkout fidelity check")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("failure must name the symlink inaccuracy: %v", err)
	}
}

func TestCheckoutFidelityRefusesSameContentCaseCollapse(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	conflict := stage2PlumbingCommit(t, repo, "same-content case conflict", stage2SameContentCaseConflictSpec(t, repo))

	wt := stage2SharedClone(t, repo)
	stage2Git(t, wt, "config", "core.ignorecase", "false")
	err := preparePrivateRepo(t.Context(), repo, wt, conflict)
	if err == nil {
		t.Fatal("same-content differing-case paths collapsing into one file must fail even when git status looks clean")
	}
	if !strings.Contains(err.Error(), "case") {
		t.Fatalf("failure must name the case collision: %v", err)
	}
}

func TestCheckoutFidelityRefusesParentDirectoryCaseAlias(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	alias := stage2PlumbingCommit(t, repo, "parent directory case alias", stage2ParentAliasSpec(t, repo))

	wt := stage2SharedClone(t, repo)
	err := preparePrivateRepo(t.Context(), repo, wt, alias)
	if err == nil {
		t.Fatal("parent directories differing only in case aliasing one directory must fail")
	}
	if !strings.Contains(err.Error(), "case") {
		t.Fatalf("failure must name the directory case alias: %v", err)
	}
}

func TestCheckoutFidelityFoldedPathsRejectSameFileAndMissingPath(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("same\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries := []checkoutTreeEntry{{mode: "100644", path: "a.txt"}, {mode: "100644", path: "A.txt"}}
	err := verifyCheckoutFoldedPaths(root, entries)
	if err == nil || !strings.Contains(err.Error(), "case") {
		t.Fatalf("same physical file for folded paths must be refused: %v", err)
	}

	empty := t.TempDir()
	err = verifyCheckoutFoldedPaths(empty, entries)
	if err == nil {
		t.Fatal("a folded path that resolves to no file must fail verification")
	}
}
