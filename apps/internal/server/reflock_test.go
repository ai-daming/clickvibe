package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestReflockContentionClosesAllFiles covers both failure paths of the
// reflock through the product entry point: a nonblocking contender
// against a held lock fails with EWOULDBLOCK, a blocking waiter stays
// blocked while the holder keeps the lock, and acquires promptly once
// the holder's file closes.
func TestReflockContentionClosesAllFiles(t *testing.T) {
	adir := t.TempDir()

	holder, err := acquireReflock(adir, false)
	if err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	t.Cleanup(func() { holder.Close() })

	// A nonblocking contender must fail with EWOULDBLOCK on true
	// contention.
	contender, err := acquireReflock(adir, true)
	if err == nil {
		t.Cleanup(func() { contender.Close() })
		t.Fatal("nonblocking contender unexpectedly acquired the held lock")
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("nonblocking contender error = %v, want EWOULDBLOCK", err)
	}

	// A blocking contender waits in a goroutine; the probe then proves
	// the lock is still held before the release assertion.
	started := make(chan struct{})
	acquired := make(chan *os.File, 1)
	go func() {
		close(started)
		f, err := acquireReflock(adir, false)
		if err != nil {
			acquired <- nil
			return
		}
		acquired <- f
	}()
	<-started
	probe, err := acquireReflock(adir, true)
	if err == nil {
		t.Cleanup(func() { probe.Close() })
		t.Fatal("nonblocking probe unexpectedly acquired the held lock")
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("probe during blocking wait error = %v, want EWOULDBLOCK", err)
	}

	// The waiter must still be blocked while the holder keeps the lock.
	select {
	case f := <-acquired:
		if f != nil {
			t.Cleanup(func() { f.Close() })
			t.Fatal("blocking waiter acquired before release")
		}
		t.Fatal("blocking waiter failed before release")
	default:
	}

	// Closing the holder's file releases the lock; the blocking waiter
	// must acquire it promptly, and its handle is registered with
	// t.Cleanup so it is closed even if a later assertion fails.
	if err := holder.Close(); err != nil {
		t.Fatalf("holder release: %v", err)
	}
	select {
	case f := <-acquired:
		if f == nil {
			t.Fatal("blocking waiter failed after release")
		}
		t.Cleanup(func() { f.Close() })
	case <-time.After(10 * time.Second):
		t.Fatal("blocking waiter did not acquire after release")
	}
}

// TestReflockNonRegularRefused verifies acquireReflock refuses to take
// the lock when the lock path holds a non-regular file: the attempt
// fails with a dedicated refusal, never with plain contention.
func TestReflockNonRegularRefused(t *testing.T) {
	adir := t.TempDir()
	if err := makeSpecialFile(reflockPath(adir), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := acquireReflock(adir, true)
	if err == nil {
		t.Cleanup(func() { f.Close() })
		t.Fatal("acquireReflock on non-regular file unexpectedly succeeded")
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("acquireReflock(non-regular) error = %v, want refusal not contention", err)
	}
}

// TestReadFactFileRegularFileAndFailure covers readFactFile's contract:
// a plain regular file reads back verbatim, while a directory, a missing
// path and an over-limit file all yield the absent fact (nil, false).
func TestReadFactFileRegularFileAndFailure(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "storage")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("regular", func(t *testing.T) {
		path := filepath.Join(dir, "deploy.json")
		want := []byte(`{"at":"2025-01-01T00:00:00Z"}`)
		if err := os.WriteFile(path, want, 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := readFactFile(path)
		if !ok {
			t.Fatal("readFactFile regular file = absent, want present")
		}
		if string(got) != string(want) {
			t.Fatalf("readFactFile = %q, want %q", got, want)
		}
	})

	t.Run("directory", func(t *testing.T) {
		if got, ok := readFactFile(dir); ok || got != nil {
			t.Fatalf("readFactFile(directory) = (%v, %v), want absent", got, ok)
		}
	})

	t.Run("missing", func(t *testing.T) {
		if got, ok := readFactFile(filepath.Join(dir, "absent.json")); ok || got != nil {
			t.Fatalf("readFactFile(missing) = (%v, %v), want absent", got, ok)
		}
	})

	t.Run("over-limit", func(t *testing.T) {
		path := filepath.Join(dir, "huge.json")
		if err := os.WriteFile(path, make([]byte, storageMaxFactBytes+1), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := readFactFile(path); ok || got != nil {
			t.Fatalf("readFactFile(over-limit) = (%d bytes, %v), want absent", len(got), ok)
		}
	})
}

// TestReadRegFileLimitRefusesNonRegular covers readRegFileLimit: a
// directory in place of the metadata file is an error, a missing file is
// an error, a file beyond the cap is an error naming the limit, and a
// regular file exactly at the cap reads back verbatim.
func TestReadRegFileLimitRefusesNonRegular(t *testing.T) {
	root := t.TempDir()

	t.Run("directory", func(t *testing.T) {
		_, err := readRegFileLimit(root, 4096)
		if err == nil {
			t.Fatal("readRegFileLimit(directory) unexpectedly succeeded")
		}
		if !errors.Is(err, syscall.EISDIR) && !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("readRegFileLimit(directory) error = %v, want not-a-regular-file cause", err)
		}
	})

	t.Run("regular", func(t *testing.T) {
		path := filepath.Join(root, "exact")
		want := make([]byte, 4096)
		for i := range want {
			want[i] = byte(i % 251)
		}
		if err := os.WriteFile(path, want, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := readRegFileLimit(path, 4096)
		if err != nil {
			t.Fatalf("readRegFileLimit(exact 4096) = %v, want content", err)
		}
		if string(got) != string(want) {
			t.Fatalf("readRegFileLimit(exact 4096) read %d bytes, want original content", len(got))
		}
	})

	t.Run("missing", func(t *testing.T) {
		if _, err := readRegFileLimit(filepath.Join(root, "absent"), 4096); err == nil {
			t.Fatal("readRegFileLimit(missing) unexpectedly succeeded")
		}
	})

	t.Run("over-limit", func(t *testing.T) {
		path := filepath.Join(root, "big")
		if err := os.WriteFile(path, make([]byte, 4097), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readRegFileLimit(path, 4096); err == nil {
			t.Fatal("readRegFileLimit(over-limit) unexpectedly succeeded")
		} else if !strings.Contains(err.Error(), "4096") {
			t.Fatalf("readRegFileLimit(over-limit) error = %v, want limit named", err)
		}
	})
}
