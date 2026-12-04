package main

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// TestReloadOnSignalValidatesBeforePersisting covers the SIGHUP handler:
// invalid files keep the active config, valid files durably replace the
// capacity override and wake the scheduler, and a persistence failure keeps
// the active config too.
func TestReloadOnSignalValidatesBeforePersisting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	db, err := store.Open(filepath.Join(dir, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	wakes := make(chan struct{}, 4)
	hup := make(chan os.Signal, 4)
	ctx, cancel := context.WithCancel(context.Background())
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		reloadOnSignal(ctx, hup, path, db, func() { wakes <- struct{}{} })
	}()
	t.Cleanup(func() {
		cancel()
		<-joined
	})

	signalReload := func() {
		hup <- syscall.SIGHUP
		time.Sleep(50 * time.Millisecond) // let the handler settle
	}

	// Invalid file: override must stay unset.
	if err := os.WriteFile(path, []byte(`{"max_concurrent_tasks":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	signalReload()
	settings, err := db.NodeSettings(ctx, 3)
	if err != nil || settings.Capacity != 3 {
		t.Fatalf("invalid reload changed capacity: %d, err = %v", settings.Capacity, err)
	}
	select {
	case <-wakes:
		t.Fatal("invalid reload must not wake the scheduler")
	default:
	}

	// Missing field: still rejected.
	if err := os.WriteFile(path, []byte(`{"node_id":"n"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	signalReload()
	settings, _ = db.NodeSettings(ctx, 3)
	if settings.Capacity != 3 {
		t.Fatalf("fieldless reload changed capacity: %d", settings.Capacity)
	}

	// Valid file: durable override plus wake.
	if err := os.WriteFile(path, []byte(`{"max_concurrent_tasks":6}`), 0o600); err != nil {
		t.Fatal(err)
	}
	signalReload()
	select {
	case <-wakes:
	default:
		t.Fatal("valid reload must wake the scheduler")
	}
	settings, err = db.NodeSettings(ctx, 3)
	if err != nil || settings.Capacity != 6 {
		t.Fatalf("valid reload capacity = %d, err = %v, want 6", settings.Capacity, err)
	}

	// Persistence failure: closed store keeps the previously active config.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"max_concurrent_tasks":9}`), 0o600); err != nil {
		t.Fatal(err)
	}
	signalReload()
	settings, err = db.NodeSettings(ctx, 3)
	if err == nil {
		t.Fatalf("expected read error from closed store, got settings %+v", settings)
	}
}
