package recovery

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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

func TestActorStartupRestoresWorkerEvidenceAndRespectsHumanPause(t *testing.T) {
	for _, paused := range []bool{false, true} {
		name := "running"
		if paused {
			name = "needs_input"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			now := time.Now().UTC()
			const repo = "fixture/restart"
			if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
				t.Fatal(err)
			}
			if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{
				Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, CreatedAt: now, State: store.Queued,
			}}, nil); err != nil {
				t.Fatal(err)
			}
			limits := []store.RepoLimit{{Repo: repo, Limit: 1}}
			task, ok, err := db.Claim(ctx, 1, limits)
			if err != nil || !ok {
				t.Fatalf("claim: %v, %t", err, ok)
			}
			child := exec.Command("sleep", "30")
			child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
			marker, err := runner.ProcessMarker(ctx, child.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "codex", SessionID: "lead-saved"}
			worker := store.Actor{ID: "w-fixture", TaskID: task.ID, Role: "worker", Backend: "pi", Label: "worker",
				SessionID: "saved-session", WorktreePath: "/fixture/work", BaseSHA: "unchanged-base",
				PID: child.Process.Pid, ProcessStartTime: marker}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				if err := tx.CreateActor(&lead); err != nil {
					return err
				}
				if err := tx.CreateActor(&worker); err != nil {
					return err
				}
				turn := store.ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}
				if err := tx.StartActorTurn(&turn, nil); err != nil {
					return err
				}
				worker.State = store.ActorRunning
				if err := tx.SaveActor(&worker); err != nil {
					return err
				}
				if !paused {
					leadTurn := store.ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "initial"}
					return tx.StartActorTurn(&leadTurn, nil)
				}
				task.State, task.ResumeState = store.NeedsInput, store.Running
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				return tx.NewAttention(task, "needs_input", "Which requirement?")
			}); err != nil {
				t.Fatal(err)
			}
			if err := Startup(ctx, db); err != nil {
				t.Fatal(err)
			}
			if runner.ProcessAlive(ctx, worker.PID, marker) {
				t.Fatal("identified orphan survived recovery")
			}
			got, err := db.Actor(ctx, task.ID, worker.ID)
			if err != nil || got.State != store.ActorFailed || got.PID != 0 || got.SessionID != worker.SessionID ||
				got.WorktreePath != worker.WorktreePath || got.BaseSHA != worker.BaseSHA {
				t.Fatalf("worker recovery: %+v (%v)", got, err)
			}
			got, err = db.Actor(ctx, task.ID, lead.ID)
			if err != nil || got.State != store.ActorIdle || got.SessionID != lead.SessionID {
				t.Fatalf("lead recovery: %+v (%v)", got, err)
			}
			messages, err := db.PendingActorMessages(ctx, task.ID, lead.ID)
			if err != nil || len(messages) != 1 || messages[0].Kind != "worker_failed" ||
				!strings.Contains(string(messages[0].Payload), `"worker_id":"w-fixture"`) ||
				!strings.Contains(string(messages[0].Payload), restartReason) {
				t.Fatalf("recovery mailbox: %+v (%v)", messages, err)
			}
			current, err := db.Task(ctx, task.ID)
			want := store.Queued
			if paused {
				want = store.NeedsInput
			}
			if err != nil || current.State != want {
				t.Fatalf("task after restart: %+v (%v)", current, err)
			}
			if _, claimed, err := db.Claim(ctx, 1, limits); err != nil || claimed == paused {
				t.Fatalf("claim after restart: %t (%v)", claimed, err)
			}
		})
	}
}
