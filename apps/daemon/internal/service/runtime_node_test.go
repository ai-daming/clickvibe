package service

import (
	"encoding/json"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func newTestRuntime(t *testing.T) (*Runtime, *store.Store) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rt := NewRuntime(Repos{
		Config: configForTest(), Store: db,
	})
	return rt, db
}

func configForTest() config.Config {
	return config.Config{NodeID: "node-test", MaxConcurrentTasks: 3}
}

// TestDrainModeResolvesPersistedSettings covers the runner-facing hook.
func TestDrainModeResolvesPersistedSettings(t *testing.T) {
	ctx := t.Context()
	rt, db := newTestRuntime(t)

	mode, err := rt.DrainMode(ctx)
	if err != nil || mode != "" {
		t.Fatalf("initial drain mode = %q, err = %v, want empty", mode, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeDrain(store.DrainTask) }); err != nil {
		t.Fatal(err)
	}
	mode, err = rt.DrainMode(ctx)
	if err != nil || mode != store.DrainTask {
		t.Fatalf("drain mode = %q, err = %v, want task", mode, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.ClearNodeDrain() }); err != nil {
		t.Fatal(err)
	}
	if mode, _ = rt.DrainMode(ctx); mode != "" {
		t.Fatalf("drain mode after undrain = %q, want empty", mode)
	}
}

func TestRequestWakeIsBufferedAndNonBlocking(t *testing.T) {
	rt, _ := newTestRuntime(t)
	for i := 0; i < 10; i++ {
		rt.RequestWake() // must never block even though the buffer holds one
	}
	select {
	case <-rt.wake:
	default:
		t.Fatal("wake signal missing")
	}
}

// TestActiveRunnersUsesClaimedState verifies the claimed-state leg of the
// max(claimed, live) computation using a real running task fixture.
func TestActiveRunnersUsesClaimedState(t *testing.T) {
	ctx := t.Context()
	rt, db := newTestRuntime(t)

	active, err := rt.ActiveRunners(ctx)
	if err != nil || active != 0 {
		t.Fatalf("initial active runners = %d, err = %v, want 0", active, err)
	}

	repo := "org/repo"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Running, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	active, err = rt.ActiveRunners(ctx)
	if err != nil || active != 1 {
		t.Fatalf("active runners with a claimed task = %d, err = %v, want 1", active, err)
	}
}

// TestHeartbeatUsesResolvedSlotSettings verifies the heartbeat reports the
// persisted override and zero effective capacity while draining.
func TestHeartbeatUsesResolvedSlotSettings(t *testing.T) {
	ctx := t.Context()
	rt, db := newTestRuntime(t)

	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeCapacity(5) }); err != nil {
		t.Fatal(err)
	}
	if err := rt.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeDrain(store.DrainStage) }); err != nil {
		t.Fatal(err)
	}
	if err := rt.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}

	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var capacities []any
	var drainings []any
	for _, event := range events {
		if event.Type != "node.heartbeat" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(event.Payload, &data); err != nil {
			t.Fatal(err)
		}
		slots, _ := data["slots"].(map[string]any)
		capacities = append(capacities, slots["capacity"])
		drainings = append(drainings, data["draining"])
	}
	if len(capacities) != 2 {
		t.Fatalf("heartbeats recorded = %d, want 2", len(capacities))
	}
	if capacities[0] != float64(5) {
		t.Fatalf("heartbeat capacity with override = %v, want 5", capacities[0])
	}
	if capacities[1] != float64(0) || drainings[1] != true {
		t.Fatalf("heartbeat while draining = capacity %v draining %v, want 0/true", capacities[1], drainings[1])
	}
}
