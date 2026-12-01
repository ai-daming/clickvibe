package recovery

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRestartRetainsUncertainEffectAndChecksProcessIdentity(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := store.Open(database, 100)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "acme/test", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "acme/test", now, []store.Task{{
		Repo: "acme/test", IssueKey: "acme/test#1", IssueNumber: 1, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []store.RepoLimit{{Repo: "acme/test", Limit: 1}})
	if err != nil || !ok {
		t.Fatalf("claim: %v, %t", err, ok)
	}
	const effect = "push:fixed-head"
	task, err = db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.State, task.PendingEffect = store.Running, effect
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	marker, err := runner.ProcessMarker(ctx, child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	run, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Role: "worker", Stage: "wave"}, func(run *store.Run) error {
		run.LogPath = filepath.Join(filepath.Dir(database), "worker.ndjson")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProcess(ctx, run.ID, child.Process.Pid, marker); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(database, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	task, err = db.Task(ctx, task.ID)
	if err != nil || task.State != store.Reconcile || task.PendingEffect != effect ||
		task.ResumeState != store.Running || !strings.Contains(task.ReconcileReason, "from worker is still running") {
		t.Fatalf("recovery evidence: %+v err=%v", task, err)
	}
	check := func() error {
		return db.Change(ctx, func(tx *store.Tx) error { return CheckTask(ctx, tx, task.ID) })
	}
	if err := check(); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("live process should block resume: %v", err)
	}
	if current, err := db.Run(ctx, task.ID, run.ID); err != nil || current.Status != "running" {
		t.Fatalf("live process was changed by the blocked check: %+v (%v)", current, err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if err := check(); err != nil {
		t.Fatalf("dead process should allow explicit reconcile: %v", err)
	}
	if current, err := db.Run(ctx, task.ID, run.ID); err != nil || current.Status != "interrupted" || current.FinishedAt.IsZero() {
		t.Fatalf("exited worker was not finalized: %+v (%v)", current, err)
	}
	if err := check(); err != nil {
		t.Fatalf("repeated check after reconciliation: %v", err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	finished := 0
	for _, event := range events {
		if event.Type == "run.finished" && event.RunID != nil && *event.RunID == run.ID {
			finished++
		}
	}
	if finished != 1 {
		t.Fatalf("published %d finish events for the interrupted run", finished)
	}
	if _, ok, err := db.Claim(ctx, 1, []store.RepoLimit{{Repo: "acme/test", Limit: 1}}); err != nil || ok {
		t.Fatalf("reconcile unexpectedly reran without explicit action: %t %v", ok, err)
	}
}
