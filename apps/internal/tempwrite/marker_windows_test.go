//go:build windows

package tempwrite

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestCreateMarksAndHolds covers the happy path: Create produces a
// marker carrying the directory's own name, the lock is held by the
// returned handle, and readers can still read the marker through
// MarkMatches while the lock is held.
func TestCreateMarksAndHolds(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer Unlock(lock)
	markerPath := filepath.Join(tmp, MarkerName)
	reader, err := openMarkerRO(markerPath)
	if err != nil {
		t.Fatalf("open marker for read: %v", err)
	}
	raw, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if string(raw) != filepath.Base(tmp) {
		t.Fatalf("marker content %q, want %q", raw, filepath.Base(tmp))
	}
	if !MarkMatches(tmp) {
		t.Fatal("MarkMatches must succeed while the creator holds the lock")
	}
}

// TestOccupiedMarkerRefusesReclaimAndRemove: while a creator holds the
// marker, a reclaiming open reports the Windows sharing-violation lock
// category and the residue cannot be removed underneath the holder.
func TestOccupiedMarkerRefusesReclaimAndRemove(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer Unlock(lock)
	markerPath := filepath.Join(tmp, MarkerName)
	_, err = claimMarker(markerPath)
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("claimMarker error %v, want ERROR_SHARING_VIOLATION", err)
	}
	if !isLockErr(err) {
		t.Fatal("sharing violation must classify as a lock error")
	}
	if err := os.Remove(markerPath); err == nil {
		t.Fatal("os.Remove must fail while the marker is held")
	}
}

// TestDuplicateHandleHandoff simulates a handle handover: a duplicated
// handle keeps the lock after the original is closed, and only the last
// copy closing frees the marker for reoccupation.
func TestDuplicateHandleHandoff(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	markerPath := filepath.Join(tmp, MarkerName)
	var dup windows.Handle
	if err := windows.DuplicateHandle(windows.CurrentProcess(),
		windows.Handle(lock.Fd()), windows.CurrentProcess(), &dup,
		0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		t.Fatalf("DuplicateHandle: %v", err)
	}
	Unlock(lock)
	if _, err := claimMarker(markerPath); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("claimMarker after handoff error %v, want ERROR_SHARING_VIOLATION", err)
	}
	if err := windows.CloseHandle(dup); err != nil {
		t.Fatalf("CloseHandle: %v", err)
	}
	relock, err := claimMarker(markerPath)
	if err != nil {
		t.Fatalf("claimMarker after last close: %v", err)
	}
	Unlock(relock)
}

// TestReclaimNeverBlocksOnInvalidMarker: a marker that is a directory
// carries no ownership evidence and must not wedge the reclaimer — the
// reclaim round returns within seconds and the residue stays untouched.
func TestReclaimNeverBlocksOnInvalidMarker(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, DirPrefix+"invalid")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir residue: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, MarkerName), 0o700); err != nil {
		t.Fatalf("mkdir marker: %v", err)
	}
	at := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(dir, at, at); err != nil {
		t.Fatalf("age residue: %v", err)
	}
	done := make(chan int, 1)
	go func() { done <- Reclaim(root, time.Now(), nil) }()
	select {
	case n := <-done:
		if n != 0 {
			t.Fatalf("reclaimed %d, want 0", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reclaim blocked on a directory marker")
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("unowned residue with an invalid marker must stay: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, MarkerName)); err != nil {
		t.Fatalf("directory marker must stay: %v", err)
	}
}
