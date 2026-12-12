package service

import (
	"bytes"
	"context"
	"errors"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// captureStandardLog routes the standard logger, without its timestamps,
// into a buffer for one test.
func captureStandardLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous, flags := log.Writer(), log.Flags()
	log.SetOutput(&buffer)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previous)
		log.SetFlags(flags)
	})
	return &buffer
}

// TestStorageSweepSweepsSocketBuckets drives one storage sweep: the socket
// buckets are swept once with it.
func TestStorageSweepSweepsSocketBuckets(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	calls := 0
	m := Maintenance{
		Repos:        Repos{Store: db},
		sweepSockets: func() (int, error) { calls++; return 0, nil },
	}

	m.sweepStorage(t.Context(), time.Now())
	if calls != 1 {
		t.Fatalf("storage sweep swept the socket buckets %d times, want once", calls)
	}
}

// TestSocketBucketSweepReportsOnlyWhatChanged covers the reporting rule
// the storage sweeps share: a sweep that worked is silent, a failure is
// one line, and shutdown neither sweeps nor reports.
func TestSocketBucketSweepReportsOnlyWhatChanged(t *testing.T) {
	logs := captureStandardLog(t)
	Maintenance{sweepSockets: func() (int, error) { return 0, nil }}.sweepSocketBuckets(t.Context())
	Maintenance{sweepSockets: func() (int, error) { return 2, nil }}.sweepSocketBuckets(t.Context())
	if logs.Len() != 0 {
		t.Fatalf("a sweep that worked was reported: %q", logs.String())
	}

	Maintenance{sweepSockets: func() (int, error) {
		return 1, errors.New("sysproc: read socket bucket root /tmp/clickvibe-501: permission denied")
	}}.sweepSocketBuckets(t.Context())
	want := "sweep socket buckets: sysproc: read socket bucket root /tmp/clickvibe-501: permission denied\n"
	if logs.String() != want {
		t.Fatalf("sweep reports %q, want %q", logs.String(), want)
	}
	reported := logs.Len()

	done, cancel := context.WithCancel(t.Context())
	cancel()
	Maintenance{sweepSockets: func() (int, error) {
		t.Error("socket buckets were swept during shutdown")
		return 0, nil
	}}.sweepSocketBuckets(done)

	// A failure the sweep met while the daemon was already stopping is
	// not news either.
	stopping, stop := context.WithCancel(t.Context())
	defer stop()
	Maintenance{sweepSockets: func() (int, error) {
		stop()
		return 0, errors.New("sysproc: read socket bucket root /tmp/clickvibe-501: permission denied")
	}}.sweepSocketBuckets(stopping)
	if logs.Len() != reported {
		t.Fatalf("a failure met during shutdown was reported: %q", logs.String()[reported:])
	}
}

// TestMaintenanceRunSweepsSocketBucketsAtStartup pins the cadence: the
// first tick already carries the storage sweep, so the buckets a previous
// process left behind go away when the daemon starts.
func TestMaintenanceRunSweepsSocketBucketsAtStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	swept := make(chan struct{}, 4)
	m := Maintenance{
		Repos:        Repos{Store: db},
		sweepSockets: func() (int, error) { swept <- struct{}{}; return 0, nil },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-swept:
	case <-time.After(3 * time.Second):
		t.Fatal("the first maintenance tick did not sweep the socket buckets")
	}
}
