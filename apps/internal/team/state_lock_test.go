package team

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openLockFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "state-lock-*.lock")
	if err != nil {
		t.Fatalf("create temp lock file: %v", err)
	}
	t.Cleanup(func() {
		f.Close()
		os.Remove(f.Name())
	})
	return f
}

func TestStateLockMutexBetweenHandles(t *testing.T) {
	t.Parallel()
	f1 := openLockFile(t)
	f2, err := os.OpenFile(f1.Name(), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open second handle: %v", err)
	}

	if err := lockStateFile(f1); err != nil {
		t.Fatalf("first lock: %v", err)
	}

	acquired := make(chan error, 1)
	go func() {
		acquired <- lockStateFile(f2)
	}()
	select {
	case err := <-acquired:
		t.Fatalf("second handle acquired lock while held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	if err := unlockStateFile(f1); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("second handle acquire after release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second handle acquire after release did not complete within 2s")
	}

	f2.Close()
}

func TestStateLockReleaseAllowsAcquire(t *testing.T) {
	t.Parallel()
	f1 := openLockFile(t)
	f2, err := os.OpenFile(f1.Name(), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open second handle: %v", err)
	}
	defer f2.Close()

	if err := lockStateFile(f1); err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if err := unlockStateFile(f1); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if err := lockStateFile(f2); err != nil {
		t.Fatalf("second handle lock after release: %v", err)
	}
	defer func() { _ = unlockStateFile(f2) }()
}

func TestStateLockUnlockBeforeLock(t *testing.T) {
	t.Parallel()
	f := openLockFile(t)
	// Unlocking an unlocked file must not block or hang; error is
	// platform-dependent and tolerated here.
	done := make(chan error, 1)
	go func() { done <- unlockStateFile(f) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("unlock on unlocked file blocked")
	}
}

func TestStateLockNilFile(t *testing.T) {
	t.Parallel()
	if err := lockStateFile(nil); err == nil {
		t.Fatal("lockStateFile(nil) returned nil error")
	}
	if err := unlockStateFile(nil); err == nil {
		t.Fatal("unlockStateFile(nil) returned nil error")
	}
}

func TestStateLockConcurrentHolders(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state-lock-concurrent.lock")
	var inside, total atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			defer f.Close()
			if err := lockStateFile(f); err != nil {
				t.Errorf("lock: %v", err)
				return
			}
			n := inside.Add(1)
			total.Add(1)
			time.Sleep(10 * time.Millisecond)
			inside.Add(-1)
			if err := unlockStateFile(f); err != nil {
				t.Errorf("unlock: %v", err)
			}
			if n != 1 {
				t.Errorf("critical section entered concurrently: inside=%d, want 1", n)
			}
		}()
	}
	wg.Wait()
	if total.Load() != 4 {
		t.Fatalf("critical sections executed: %d, want 4", total.Load())
	}
}
