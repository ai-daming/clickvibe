//go:build windows

package tempwrite

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSameUserAtRejectsReplacedFileIdentity(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	if err := os.WriteFile(a, []byte("x"), 0o600); err != nil {
		t.Fatalf("write a: %v", err)
	}
	// Bind the identity at open time, before the file is replaced, so
	// Windows cannot lazily re-read a stale file ID.
	f, err := os.Open(a)
	if err != nil {
		t.Fatalf("open a: %v", err)
	}
	stA, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatalf("stat a: %v", err)
	}
	f.Close()
	// Replace a while keeping the old identity under a different name.
	if err := os.Rename(a, a+".old"); err != nil {
		t.Fatalf("rename a: %v", err)
	}
	if err := os.WriteFile(a, []byte("y"), 0o600); err != nil {
		t.Fatalf("rewrite a: %v", err)
	}
	if SameUserAt(a, stA) {
		t.Fatal("SameUserAt must reject a path whose identity no longer matches info")
	}
	if SameUserAt(filepath.Join(dir, "missing"), stA) {
		t.Fatal("SameUserAt must reject a missing path")
	}
}

func TestSameUserFileHeldHandle(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()
	if !SameUserFile(f) {
		t.Fatal("SameUserFile must accept a file owned by the current user")
	}
}

func TestSameUserFileInfoUnknown(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if SameUser(info) {
		t.Fatal("SameUser must return false: a FileInfo cannot prove the owner on Windows")
	}
}
