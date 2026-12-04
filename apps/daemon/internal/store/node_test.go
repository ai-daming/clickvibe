package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestNodeSettingsDefaultWhenUnset(t *testing.T) {
	db := openTestStore(t, 25)
	settings, err := db.NodeSettings(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if settings.Capacity != 7 || settings.Draining || settings.DrainMode != "" {
		t.Fatalf("unset node settings: %+v", settings)
	}
}

func TestNodeCapacityDynamicClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db := openStorePath(t, path)
	ctx := context.Background()
	seedTasks(t, db, "test/cap", Queued)
	seedTasks(t, db, "test/cap2", Queued)
	limits := []string{"test/cap", "test/cap2"}

	// Fallback capacity 2 admits two tasks.
	if _, ok, err := db.Claim(ctx, 2, limits); err != nil || !ok {
		t.Fatalf("claim 1: ok=%t err=%v", ok, err)
	}
	if _, ok, err := db.Claim(ctx, 2, limits); err != nil || !ok {
		t.Fatalf("claim 2: ok=%t err=%v", ok, err)
	}
	if _, ok, err := db.Claim(ctx, 2, limits); err != nil || ok {
		t.Fatalf("fallback limit exhausted: claimed=%t err=%v", ok, err)
	}

	// Raising the persisted limit to 4 admits two more despite the smaller
	// caller fallback.
	if err := db.Change(ctx, func(tx *Tx) error { return tx.SetNodeCapacity(4) }); err != nil {
		t.Fatal(err)
	}
	for i := 3; i <= 4; i++ {
		if _, ok, err := db.Claim(ctx, 2, limits); err != nil || !ok {
			t.Fatalf("claim %d under raised limit: ok=%t err=%v", i, ok, err)
		}
	}
	if _, ok, err := db.Claim(ctx, 2, limits); err != nil || ok {
		t.Fatalf("raised limit exhausted: claimed=%t err=%v", ok, err)
	}

	// Lowering to 1 stops all admission while the four tasks execute.
	if err := db.Change(ctx, func(tx *Tx) error { return tx.SetNodeCapacity(1) }); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.Claim(ctx, 8, limits); err != nil || ok {
		t.Fatalf("lowered limit must block admission: claimed=%t err=%v", ok, err)
	}
	settings, err := db.NodeSettings(ctx, 8)
	if err != nil || settings.Capacity != 1 {
		t.Fatalf("persisted capacity: %+v err=%v", settings, err)
	}

	// The override is durable across reopen.
	db.Close()
	reopened := openStorePath(t, path)
	defer reopened.Close()
	settings, err = reopened.NodeSettings(ctx, 8)
	if err != nil || settings.Capacity != 1 {
		t.Fatalf("capacity after reopen: %+v err=%v", settings, err)
	}
}

func TestNodeDrainBlocksEveryClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db := openStorePath(t, path)
	defer db.Close()
	ctx := context.Background()
	seedTasks(t, db, "test/drain", Queued)
	parkResume(t, db, "test/drain#1", Merging)
	limits := []string{"test/drain"}

	// Stage drain: nothing is claimed, not even the queued merge hand-off.
	if err := db.Change(ctx, func(tx *Tx) error { return tx.SetNodeDrain(DrainStage) }); err != nil {
		t.Fatal(err)
	}
	for _, cap := range []int{1, 10} {
		if _, ok, err := db.Claim(ctx, cap, limits); err != nil || ok {
			t.Fatalf("stage drain must block claims (cap=%d): claimed=%t err=%v", cap, ok, err)
		}
	}
	settings, err := db.NodeSettings(ctx, 5)
	if err != nil || !settings.Draining || settings.DrainMode != DrainStage {
		t.Fatalf("stage drain settings: %+v err=%v", settings, err)
	}

	// Task drain replaces the mode.
	if err := db.Change(ctx, func(tx *Tx) error { return tx.SetNodeDrain(DrainTask) }); err != nil {
		t.Fatal(err)
	}
	settings, err = db.NodeSettings(ctx, 5)
	if err != nil || !settings.Draining || settings.DrainMode != DrainTask {
		t.Fatalf("task drain settings: %+v err=%v", settings, err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestClaimWaitsForUnattachedRunnersEvenWithFreeSlots(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := t.Context()
	const repo = "test/unattached"
	seedTasks(t, db, repo, Queued)
	parkResume(t, db, repo+"#1", Merging)
	db.SetUnattachedRunners(1)
	if _, ok, err := db.Claim(ctx, 4, []string{repo}); err != nil || ok {
		t.Fatalf("claim before runner resolved: claimed=%t err=%v", ok, err)
	}
	db.SetUnattachedRunners(0)
	task, ok, err := db.Claim(ctx, 4, []string{repo})
	if err != nil || !ok || task.State != Merging {
		t.Fatalf("claim after runner resolved: task=%+v claimed=%t err=%v", task, ok, err)
	}
}

func TestNodeDrainPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db := openStorePath(t, path)
	ctx := context.Background()
	if err := db.Change(ctx, func(tx *Tx) error { return tx.SetNodeDrain(DrainTask) }); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStorePath(t, path)
	defer reopened.Close()
	settings, err := reopened.NodeSettings(ctx, 3)
	if err != nil || !settings.Draining || settings.DrainMode != DrainTask {
		t.Fatalf("drain after reopen: %+v err=%v", settings, err)
	}
	seedTasks(t, reopened, "test/after", Queued)
	if _, ok, err := reopened.Claim(ctx, 5, []string{"test/after"}); err != nil || ok {
		t.Fatalf("drain survives restart: claimed=%t err=%v", ok, err)
	}
	// Undrain re-enables admission and clears the mode.
	if err := reopened.Change(ctx, func(tx *Tx) error { return tx.ClearNodeDrain() }); err != nil {
		t.Fatal(err)
	}
	settings, err = reopened.NodeSettings(ctx, 3)
	if err != nil || settings.Draining || settings.DrainMode != "" {
		t.Fatalf("undrain settings: %+v err=%v", settings, err)
	}
	if _, ok, err := reopened.Claim(ctx, 5, []string{"test/after"}); err != nil || !ok {
		t.Fatalf("claim after undrain: ok=%t err=%v", ok, err)
	}
}

func TestNodeSettingsValidationFailures(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		mutate  func(tx *Tx) error
		wantErr bool
	}{
		{"zero capacity", func(tx *Tx) error { return tx.SetNodeCapacity(0) }, true},
		{"negative capacity", func(tx *Tx) error { return tx.SetNodeCapacity(-3) }, true},
		{"bad drain mode", func(tx *Tx) error { return tx.SetNodeDrain("pause") }, true},
		{"valid stage", func(tx *Tx) error { return tx.SetNodeDrain(DrainStage) }, false},
		{"conflicting etag", func(tx *Tx) error {
			settings, err := tx.NodeOverride()
			if err != nil {
				return err
			}
			settings.Draining = false
			return tx.PutNodeSettings("stale", settings)
		}, true},
	} {
		err := db.Change(ctx, tc.mutate)
		if tc.wantErr != (err != nil) {
			t.Fatalf("%s: err=%v wantErr=%t", tc.name, err, tc.wantErr)
		}
	}
	settings, err := db.NodeSettings(ctx, 9)
	if err != nil {
		t.Fatal(err)
	}
	// The valid stage drain at the end persists; capacity stays unset (fallback).
	if !settings.Draining || settings.Capacity != 9 {
		t.Fatalf("settings after mixed attempts: %+v", settings)
	}
}

func openStorePath(t *testing.T, path string) *Store {
	t.Helper()
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	return db
}
