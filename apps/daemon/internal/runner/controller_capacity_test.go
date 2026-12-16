package runner

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func parseLeadCapacityPrompt(t *testing.T, prompt string) WorkerCapacity {
	t.Helper()
	var turnID int64
	var capacity WorkerCapacity
	n, err := fmt.Sscanf(prompt,
		"Current Lead turn %d. Worker concurrency limit for this task is %d (currently active: %d, available slots: %d).",
		&turnID, &capacity.Limit, &capacity.Running, &capacity.Available)
	if err != nil || n != 4 || turnID <= 0 {
		t.Fatalf("lead prompt missing turn/capacity header: %q (%v)", prompt, err)
	}
	if !strings.Contains(prompt, "cv-worker team") {
		t.Fatalf("lead prompt does not document cv-worker team refresh: %q", prompt)
	}
	return capacity
}

func requireWorkerCapacity(t *testing.T, what string, got, want WorkerCapacity) {
	t.Helper()
	if got != want {
		t.Fatalf("%s capacity = %+v, want %+v", what, got, want)
	}
}

func workerInitialSnapshot(t *testing.T, prompt string) TeamSnapshot {
	t.Helper()
	const marker = "Current team snapshot:\n"
	idx := strings.LastIndex(prompt, marker)
	if idx < 0 {
		t.Fatalf("worker prompt missing team snapshot: %q", prompt)
	}
	var snapshot TeamSnapshot
	decoder := json.NewDecoder(strings.NewReader(prompt[idx+len(marker):]))
	if err := decoder.Decode(&snapshot); err != nil {
		t.Fatalf("decode worker team snapshot: %v", err)
	}
	return snapshot
}

func requireTeamCapacity(t *testing.T, h *controllerHarness, what string, want WorkerCapacity) TeamSnapshot {
	t.Helper()
	snapshot, err := h.c.Team(h.ctx, "")
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	requireWorkerCapacity(t, what, snapshot.WorkerCapacity, want)
	return snapshot
}

func hSpawnWorkerWithPrompt(t *testing.T, h *controllerHarness, label, path string) (WorkerStatus, *mockSession, string) {
	t.Helper()
	status, err := h.c.Spawn(h.ctx, WorkerSpec{Label: label, Prompt: "implement " + label})
	if err != nil {
		t.Fatalf("spawn %s: %v", label, err)
	}
	h.reportedChanges.Store(status.WorkerID, path)
	driver := nextValue(t, h.ctx, h.worker)
	return status, driver, nextValue(t, h.ctx, driver.initial)
}

func TestWorkerCapacityVisibleInLeadPromptAndTeamUpdates(t *testing.T) {
	h := newControllerHarnessWithReview(t, 0, "", 5)
	lead := nextValue(t, h.ctx, h.lead)
	initial := nextValue(t, h.ctx, lead.initial)
	requireWorkerCapacity(t, "initial lead prompt", parseLeadCapacityPrompt(t, initial),
		WorkerCapacity{Limit: 5, Running: 0, Available: 5})

	// Dispatch Workers before the Lead sleeps, then reuse the same Lead
	// session across wake-ups without recreating its driver.
	first, firstDriver, firstPrompt := hSpawnWorkerWithPrompt(t, h, "first", "a.txt")
	firstSnapshot := workerInitialSnapshot(t, firstPrompt)
	requireWorkerCapacity(t, "first worker initial snapshot", firstSnapshot.WorkerCapacity,
		WorkerCapacity{Limit: 5, Running: 1, Available: 4})
	if len(firstSnapshot.Workers) != 1 || firstSnapshot.Self.ActorID != first.WorkerID {
		t.Fatalf("first worker initial snapshot = %+v, want self included", firstSnapshot)
	}

	_, secondDriver, secondPrompt := hSpawnWorkerWithPrompt(t, h, "second", "b.txt")
	secondSnapshot := workerInitialSnapshot(t, secondPrompt)
	requireWorkerCapacity(t, "second worker initial snapshot", secondSnapshot.WorkerCapacity,
		WorkerCapacity{Limit: 5, Running: 2, Available: 3})

	if snapshot := requireTeamCapacity(t, h, "team with two workers",
		WorkerCapacity{Limit: 5, Running: 2, Available: 3}); snapshot.WorkerCount != 2 || len(snapshot.Workers) != 2 {
		t.Fatalf("team worker count = %d/%d, want 2", snapshot.WorkerCount, len(snapshot.Workers))
	}

	lead.finish(t, "plain current-turn text")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)

	firstDriver.finish(t, "first done")
	h.awaitActor(t, first.WorkerID, store.ActorIdle)

	wakePrompt := nextValue(t, h.ctx, lead.initial)
	requireWorkerCapacity(t, "wake lead prompt after idle", parseLeadCapacityPrompt(t, wakePrompt),
		WorkerCapacity{Limit: 5, Running: 1, Available: 4})
	if snapshot := requireTeamCapacity(t, h, "team after first idle",
		WorkerCapacity{Limit: 5, Running: 1, Available: 4}); snapshot.WorkerCount != 2 {
		t.Fatalf("worker_count = %d, want idle member still counted (2)", snapshot.WorkerCount)
	}

	lead.finish(t, "plain current-turn text")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	secondDriver.finish(t, "second done")
	h.awaitActor(t, secondSnapshot.Self.ActorID, store.ActorIdle)

	finalPrompt := nextValue(t, h.ctx, lead.initial)
	requireWorkerCapacity(t, "wake lead prompt after all idle/finished", parseLeadCapacityPrompt(t, finalPrompt),
		WorkerCapacity{Limit: 5, Running: 0, Available: 5})
}

func TestWorkerCapacityDefaultsAndDesignResetLimit(t *testing.T) {
	t.Run("default limit", func(t *testing.T) {
		h := newControllerHarness(t, 0)
		lead := nextValue(t, h.ctx, h.lead)
		initial := nextValue(t, h.ctx, lead.initial)
		requireWorkerCapacity(t, "default lead prompt", parseLeadCapacityPrompt(t, initial),
			WorkerCapacity{Limit: 3, Running: 0, Available: 3})
		requireTeamCapacity(t, h, "default team", WorkerCapacity{Limit: 3, Running: 0, Available: 3})
	})

	t.Run("design reset caps at one", func(t *testing.T) {
		h := newControllerHarnessWithReview(t, 0, designResetReport, 5)
		lead := nextValue(t, h.ctx, h.lead)
		initial := nextValue(t, h.ctx, lead.initial)
		requireWorkerCapacity(t, "design reset lead prompt", parseLeadCapacityPrompt(t, initial),
			WorkerCapacity{Limit: 1, Running: 0, Available: 1})
		requireTeamCapacity(t, h, "design reset team", WorkerCapacity{Limit: 1, Running: 0, Available: 1})

		worker, driver, workerPrompt := hSpawnWorkerWithPrompt(t, h, "reset", "a.txt")
		snapshot := workerInitialSnapshot(t, workerPrompt)
		requireWorkerCapacity(t, "design reset worker self snapshot", snapshot.WorkerCapacity,
			WorkerCapacity{Limit: 1, Running: 1, Available: 0})
		if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "second", Prompt: "implement second"}); err == nil ||
			!strings.Contains(err.Error(), "DESIGN_TRIPPED") || !strings.Contains(err.Error(), "limit 1") {
			t.Fatalf("second design reset spawn error = %v, want DESIGN_TRIPPED limit 1", err)
		}

		lead.finish(t, "plain current-turn text")
		h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
		driver.finish(t, "done")
		h.awaitActor(t, worker.WorkerID, store.ActorIdle)
		wakePrompt := nextValue(t, h.ctx, lead.initial)
		requireWorkerCapacity(t, "design reset wake prompt after idle", parseLeadCapacityPrompt(t, wakePrompt),
			WorkerCapacity{Limit: 1, Running: 0, Available: 1})
	})
}
