//go:build windows

package node

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"
)

// TestGitlockWindowsBusyThenFree uses two handles to simulate
// concurrency: while the first holds the byte-range lock, a second
// non-blocking acquisition must report busy (EWOULDBLOCK); after the
// holder closes, the lock must become acquirable.
func TestGitlockWindowsBusyThenFree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.lock")

	first, err := gitlockOpen(path)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	defer first.Close()
	if err := gitlockTry(first); err != nil {
		t.Fatalf("first try: %v", err)
	}

	second, err := gitlockOpen(path)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer second.Close()
	if err := gitlockTry(second); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("want EWOULDBLOCK while held, got %v", err)
	}

	first.Close()
	if err := gitlockTry(second); err != nil {
		t.Fatalf("want lock after release, got %v", err)
	}
}

// TestGitlockWindowsRejectsDirectory confirms a directory cannot stand
// in for the lock file.
func TestGitlockWindowsRejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	if _, err := gitlockOpen(dir); err == nil {
		t.Fatal("directory must not open as a git lock file")
	}
}
