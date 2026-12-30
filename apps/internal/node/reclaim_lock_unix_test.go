//go:build !windows

package node

// The Unix removeTree grant-and-retry wrapper around the plain claim-tree
// remover must recover from read-only content this user
// owns — Go module caches write 0555 directories with 0444 files — without
// ever following a symlink out of the tree, and without touching anything
// it cannot legitimately remove.

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRemoveClaimTreeRecoversReadOnlyModuleCache(t *testing.T) {
	root := t.TempDir()
	tree := filepath.Join(root, "claim")
	cache := filepath.Join(tree, "tmp", "lead", "go-mod", "golang.org", "x", "mod@v0.17.0")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	gomod := filepath.Join(cache, "go.mod")
	if err := os.WriteFile(gomod, []byte("module x\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	// The Go toolchain writes module caches read-only: the version
	// directory itself is 0555, its content 0444.
	for _, d := range []string{cache, filepath.Join(tree, "tmp", "lead", "go-mod")} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(d, 0o700) // restore for the test's own cleanup
	}
	// A plain removal fails on the read-only directory exactly as the old
	// path did, proving the fixture reproduces the failure.
	if err := os.RemoveAll(tree); err == nil {
		t.Fatal("fixture: plain RemoveAll must fail on a 0555 directory")
	} else if !errors.Is(err, syscall.EACCES) && !errors.Is(err, syscall.EPERM) {
		t.Fatalf("fixture: unexpected plain-removal cause: %v", err)
	}
	if err := removeTree(tree, os.RemoveAll); err != nil {
		t.Fatalf("removeTree must recover read-only directories of this user: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("tree must be gone: %v", err)
	}
}

func TestRemoveClaimTreeRestoresOwnerExecuteOnReadOnlyDirectory(t *testing.T) {
	root := t.TempDir()
	tree := filepath.Join(root, "claim")
	ro := filepath.Join(tree, "tmp", "readonly")
	if err := os.MkdirAll(ro, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "f"), []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o444); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(ro, 0o700)
	if err := os.RemoveAll(tree); err == nil {
		t.Fatal("fixture: plain RemoveAll must fail on a directory without owner execute")
	}
	if err := removeTree(tree, os.RemoveAll); err != nil {
		t.Fatalf("removeTree must restore write and execute on an owned directory: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("tree must be gone: %v", err)
	}
}

func TestRemoveClaimTreeNeverFollowsSymlinkOutside(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(filepath.Join(outside, "keep"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(outside, "keep"), 0o555); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(root, "claim")
	if err := os.MkdirAll(filepath.Join(tree, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree, "tmp", "link")); err != nil {
		t.Fatal(err)
	}
	if err := removeTree(tree, os.RemoveAll); err != nil {
		t.Fatalf("removeTree must succeed around a symlink: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "keep")); err != nil {
		t.Fatalf("the symlinked outside directory must be untouched: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("tree must be gone: %v", err)
	}
}

// TestRemoveClaimTreeBestEffortKeepsForeignResidue: a child this user truly
// cannot remove (simulating another account's inaccessible directory) never
// blocks restoring and freeing a read-only sibling that sorts after it —
// the removable content is freed and the original failure is reported.
func TestRemoveClaimTreeBestEffortKeepsForeignResidue(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes foreign-owned files regardless of permission bits")
	}
	root := t.TempDir()
	tree := filepath.Join(root, "claim")
	removable := filepath.Join(tree, "tmp", "lead")
	if err := os.MkdirAll(removable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(removable, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The inaccessible path sorts before the owned read-only sibling, so a
	// grant walk that aborts at the first error would leave the sibling
	// behind.
	foreign := filepath.Join(tree, "tmp", "a-foreign")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(foreign, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(foreign, 0o700)
	readonly := filepath.Join(tree, "tmp", "z-readonly")
	if err := os.MkdirAll(readonly, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(readonly, "f"), []byte("y"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readonly, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(readonly, 0o700)
	err := removeTree(tree, os.RemoveAll)
	if err == nil {
		t.Fatal("an undeletable foreign path must be reported, never silently passed")
	}
	if _, serr := os.Lstat(removable); !os.IsNotExist(serr) {
		t.Fatalf("the removable content must still be freed: %v", serr)
	}
	if _, serr := os.Lstat(readonly); !os.IsNotExist(serr) {
		t.Fatalf("the owned read-only sibling after the foreign path must still be freed: %v", serr)
	}
	if _, serr := os.Lstat(foreign); serr != nil {
		t.Fatalf("the foreign path must stay untouched: %v", serr)
	}
}
