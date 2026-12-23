//go:build windows

package tempwrite

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestFinishRemovesMarkerAndDir(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, PayloadName), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Finish(lock, tmp); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("marked temp directory still present: %v", err)
	}
}

func TestCleanupWithAnchorsSwappedInDirectory(t *testing.T) {
	root := t.TempDir()
	lockA, tmpA, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lockA)
	if err := os.WriteFile(filepath.Join(tmpA, PayloadName), []byte(filepath.Base(tmpA)), 0o600); err != nil {
		t.Fatal(err)
	}
	lockB, tmpB, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lockB)
	if err := os.WriteFile(filepath.Join(tmpB, PayloadName), []byte(filepath.Base(tmpB)), 0o600); err != nil {
		t.Fatal(err)
	}
	// B's marker is verified against A's lock and differs: the cleanup
	// must refuse, and both directories keep their exact contents.
	if err := CleanupWith(tmpB, lockA, rootRemove); err == nil {
		t.Fatal("CleanupWith accepted a foreign lock")
	}
	for _, tmp := range []string{tmpA, tmpB} {
		if _, err := os.Lstat(tmp); err != nil {
			t.Fatalf("directory %s vanished: %v", filepath.Base(tmp), err)
		}
		if !MarkMatches(tmp) {
			t.Fatalf("marker of %s no longer matches", filepath.Base(tmp))
		}
		want := filepath.Base(tmp)
		data, err := os.ReadFile(filepath.Join(tmp, PayloadName))
		if err != nil || string(data) != want {
			t.Fatalf("payload of %s altered: %q %v", filepath.Base(tmp), data, err)
		}
	}
}

func TestDirectoryBusyKeepsMarkerForRetry(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	// A handle on the directory itself that does not share DELETE blocks
	// the deletion step; the cleanup must fail and keep the marker.
	pathp, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(pathp,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	busy := os.NewFile(uintptr(h), tmp)
	// A later delete-capable handle that does not share DELETE must hit
	// the sharing violation while the busy handle stays open.
	deletep, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		busy.Close()
		t.Fatal(err)
	}
	dh, err := windows.CreateFile(deletep,
		windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err == nil {
		windows.CloseHandle(dh)
		busy.Close()
		t.Fatal("a delete-capable handle must be refused while busy")
	}
	if errno, ok := err.(syscall.Errno); !ok || errno != windows.ERROR_SHARING_VIOLATION {
		busy.Close()
		t.Fatalf("delete handle must fail with ERROR_SHARING_VIOLATION: %v", err)
	}
	if err := Finish(lock, tmp); err == nil {
		busy.Close()
		t.Fatal("Finish succeeded while the directory was busy")
	}
	if _, err := os.Lstat(tmp); err != nil {
		busy.Close()
		t.Fatalf("marked directory removed despite busy handle: %v", err)
	}
	busy.Close()
	if !MarkMatches(tmp) {
		t.Fatal("marker no longer matches after failed Finish")
	}
	if n := Reclaim(root, time.Now().Add(ReclaimAfter+time.Hour), nil); n != 1 {
		t.Fatalf("reclaimed %d directories, want 1", n)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("busy residue still present: %v", err)
	}
}

func TestReclaimWithRecyclesStaleModelDir(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, "cv-model-")
	if err != nil {
		t.Fatal(err)
	}
	Unlock(lock)
	n := ReclaimWith(root, "cv-model-", nil,
		func(r *os.Root, name string) error { return r.RemoveAll(name) },
		time.Now().Add(ReclaimAfter+time.Hour), nil)
	if n != 1 {
		t.Fatalf("reclaimed %d directories, want 1", n)
	}
	if _, err := os.Lstat(filepath.Join(root, filepath.Base(tmp))); !os.IsNotExist(err) {
		t.Fatalf("stale directory still present: %v", err)
	}
}
