//go:build windows

package node

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// These tests exercise only the platform functions defined in this
// package's Windows slot files, so they build standalone:
//
//	go test -c -o slots-os.test.exe internal/node/slots_windows{,_test}.go

// A second concurrent opener must be refused as lock contention
// (EWOULDBLOCK), not as an opaque failure.
func TestSlotWindowsRejectsConcurrentOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slot.team")
	f, err := openSlotFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	defer f.Close()
	_, err = openSlotFile(path, os.O_RDWR, 0)
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("second open: got %v, want EWOULDBLOCK", err)
	}
	if !slotOpenBusy(err) {
		t.Fatalf("second open: slotOpenBusy(%v) = false, want true", err)
	}
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("second open: got %v, want sharing violation", err)
	}
}

// After the holder closes, the slot becomes occupyable again.
func TestSlotWindowsReusableAfterClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slot.team")
	f, err := openSlotFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	f.Close()
	second, err := openSlotFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("reopen after close: %v", err)
	}
	second.Close()
}

// A missing lock file is reported as os.ErrNotExist — never as lock
// contention — so capacity is not overstated or misreported.
func TestSlotWindowsMissingNotBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.team")
	_, err := openSlotFile(path, os.O_RDWR, 0)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: got %v, want ErrNotExist", err)
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("missing file must not report contention: %v", err)
	}
}

// Probing an absent path with OPEN_EXISTING semantics must not create
// the file.
func TestSlotWindowsProbeDoesNotCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.team")
	if _, err := openSlotFile(path, os.O_RDWR, 0); err == nil {
		t.Fatal("probe of absent file unexpectedly succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("probe created the file: %v", err)
	}
}

// trySlotLock on Windows never blocks: the open already holds the slot.
func TestSlotWindowsTryLockNoOp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "held.team")
	f, err := openSlotFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()
	if err := trySlotLock(f); err != nil {
		t.Fatalf("trySlotLock: %v", err)
	}
}

// isQueueLinkRejection reports whether a queue slot open failed
// because CreateFile without FILE_FLAG_BACKUP_SEMANTICS refused a
// junction used as a directory lock path.
func isQueueLinkRejection(err error) bool { return errors.Is(err, windows.ERROR_ACCESS_DENIED) }
