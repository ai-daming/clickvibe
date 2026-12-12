package scheduler

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func claimFinalizationFixture(t *testing.T) (*store.Store, store.Task) {
	t.Helper()
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	const repo = "fixture/reconcile"
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{
		Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	return db, task
}

func steerFinalizationFixture(ctx context.Context, db *store.Store, id string) error {
	return db.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, id, "steer", hitl.ChannelControlAPI, []byte(`{"text":"Keep this direction"}`))
		return err
	})
}

func TestAdoptedFinalizationProtectsConcurrentTransitions(t *testing.T) {
	for _, name := range []string{"park", "successor", "phase", "pending effect", "operation", "phase round trip", "generic wait round trip", "effect round trip", "operation round trip", "conflict", "failed pause for prior claim"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, adopted := claimFinalizationFixture(t)
			if err := steerFinalizationFixture(ctx, db, adopted.ID); err != nil {
				t.Fatal(err)
			}
			update := func(fn func(*store.Task)) {
				t.Helper()
				if _, err := db.UpdateTask(ctx, adopted.ID, store.Running, func(task *store.Task) error {
					fn(task)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			exit := error(context.DeadlineExceeded)
			switch name {
			case "park", "successor", "failed pause for prior claim":
				update(func(task *store.Task) { task.State, task.ResumeState = store.Queued, store.Running })
				if name != "park" {
					successor, ok, err := db.Claim(ctx, 1, []string{adopted.Repo})
					if err != nil || !ok || successor.ID != adopted.ID || successor.Revision <= adopted.Revision {
						t.Fatalf("successor claim: %+v, %t (%v)", successor, ok, err)
					}
					if err := steerFinalizationFixture(ctx, db, adopted.ID); err != nil {
						t.Fatal(err)
					}
				}
				if name == "failed pause for prior claim" {
					exit = store.PausePersistenceError{ExecutionGeneration: adopted.ExecutionGeneration, Diagnostic: "running stage: local persistence failed"}
				}
			case "phase":
				update(func(task *store.Task) { task.State = store.Reviewing })
			case "pending effect":
				update(func(task *store.Task) { task.PendingEffect = "push:new-head" })
			case "operation":
				update(func(task *store.Task) { task.ReconcileAction = "resume" })
			case "phase round trip":
				update(func(task *store.Task) { task.State = store.Reviewing })
				if _, err := db.UpdateTask(ctx, adopted.ID, store.Reviewing, func(task *store.Task) error {
					task.State = store.Running
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			case "generic wait round trip":
				update(func(task *store.Task) { task.State, task.ResumeState = store.NeedsInput, store.Running })
				if _, err := db.UpdateTask(ctx, adopted.ID, store.NeedsInput, func(task *store.Task) error {
					task.State, task.ResumeState = store.Running, ""
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			case "operation round trip":
				update(func(task *store.Task) { task.ReconcileAction = "resume" })
				update(func(task *store.Task) { task.ReconcileAction = "" })
			case "effect round trip":
				update(func(task *store.Task) { task.PendingEffect = "push:new-head" })
				update(func(task *store.Task) { task.PendingEffect = "" })
			case "conflict":
				exit = errors.Join(context.DeadlineExceeded, store.ErrConflict)
			}

			before, err := db.Task(ctx, adopted.ID)
			if err != nil {
				t.Fatal(err)
			}
			finishTask(ctx, db, adopted, exit, false, nil)
			after, err := db.Task(ctx, adopted.ID)
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("stale exit changed the current task: before=%+v after=%+v (%v)", before, after, err)
			}
			if att, err := db.OpenAttention(ctx, adopted.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("stale exit created an Attention: %+v (%v)", att, err)
			}
			wantSlots := 1
			if name == "park" {
				wantSlots = 0
			}
			if slots, err := db.ActiveCount(ctx); err != nil || slots != wantSlots {
				t.Fatalf("current slot count = %d (%v), want %d", slots, err, wantSlots)
			}
		})
	}
}

func TestAdoptedEffectExitProtectsSuccessor(t *testing.T) {
	ctx := t.Context()
	db, adopted := claimFinalizationFixture(t)
	journaled, err := db.UpdateTask(ctx, adopted.ID, store.Running, func(task *store.Task) error {
		task.PendingEffect = "push:fixture-head"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	exit := store.EffectExecutionError{
		TaskID: adopted.ID, ClaimGeneration: adopted.ExecutionGeneration,
		EffectGeneration: journaled.ExecutionGeneration, Cause: context.DeadlineExceeded,
	}
	if _, err := db.UpdateTask(ctx, adopted.ID, store.Running, func(task *store.Task) error {
		task.State, task.ResumeState = store.Queued, store.Running
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	successor, ok, err := db.Claim(ctx, 1, []string{adopted.Repo})
	if err != nil || !ok || successor.ID != adopted.ID || successor.State != journaled.State ||
		successor.PendingEffect != journaled.PendingEffect || successor.ExecutionGeneration <= journaled.ExecutionGeneration {
		t.Fatalf("successor did not reclaim the same journal: claimed=%t err=%v", ok, err)
	}
	assertUnchanged := func(expected store.Task) {
		t.Helper()
		current, err := db.Task(ctx, expected.ID)
		if err != nil || !reflect.DeepEqual(current, expected) {
			t.Fatalf("unowned journal exit changed successor: %v", err)
		}
		if _, err := db.OpenAttention(ctx, expected.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unowned journal exit changed Attention: %v", err)
		}
		if slots, err := db.ActiveCount(ctx); err != nil || slots != 1 {
			t.Fatalf("unowned journal exit changed successor's slot: %d (%v)", slots, err)
		}
	}
	// An old exit cannot settle an untracked successor or a scheduler-owned
	// parked reclaim, even if the successor has the same phase and intent.
	finishTask(ctx, db, adopted, exit, false, nil)
	assertUnchanged(successor)
	finishTask(ctx, db, successor, exit, true, nil)
	assertUnchanged(successor)

	// Proof of a committed journal only counts when the scheduler also
	// knows its originating claim.
	newJournal, err := db.UpdateTask(ctx, successor.ID, store.Running, func(task *store.Task) error {
		task.PendingEffect = "push:successor-head"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	exit.ClaimGeneration, exit.EffectGeneration = successor.ExecutionGeneration, newJournal.ExecutionGeneration
	finishTask(ctx, db, adopted, exit, false, nil)
	assertUnchanged(newJournal)
	finishTask(ctx, db, successor, exit, true, nil)
	current, err := db.Task(ctx, successor.ID)
	if err != nil || current.State != store.Reconcile || current.PendingEffect != newJournal.PendingEffect {
		t.Fatalf("registered reclaim did not pause its own journal: %v", err)
	}
}

func TestAdoptedExitWhileWaitingLeavesReplyForNewClaim(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit error
	}{
		{"normal park", nil},
		{"failure before reply", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, adopted := claimFinalizationFixture(t)
			if err := db.Change(ctx, func(tx *store.Tx) error {
				waiting := adopted
				waiting.State, waiting.ResumeState = store.NeedsInput, store.Running
				if err := tx.SaveLeadWait(&waiting); err != nil {
					return err
				}
				return tx.NewAttention(waiting, store.NeedsInput, "Which option?")
			}); err != nil {
				t.Fatal(err)
			}
			blocker, err := db.OpenAttention(ctx, adopted.ID)
			if err != nil {
				t.Fatal(err)
			}
			finishTask(ctx, db, adopted, tc.exit, false, nil)
			var queued store.Task
			if err := db.Change(ctx, func(tx *store.Tx) error {
				var err error
				queued, err = hitl.Apply(ctx, tx, adopted.ID, "reply", hitl.ChannelControlAPI, []byte(`{"text":"Continue"}`))
				return err
			}); err != nil || queued.State != store.Queued {
				t.Fatalf("exit did not leave a replyable wait: state=%s (%v)", queued.State, err)
			}
			successor, ok, err := db.Claim(ctx, 1, []string{adopted.Repo})
			if err != nil || !ok || successor.ID != adopted.ID || successor.ExecutionGeneration <= queued.ExecutionGeneration {
				t.Fatalf("parked reply did not get a fresh claim: %+v, %t (%v)", successor, ok, err)
			}
			// A stale completion racing the new dispatch cannot change its row or blocker.
			finishTask(ctx, db, adopted, tc.exit, false, nil)
			current, err := db.Task(ctx, adopted.ID)
			if err != nil || !reflect.DeepEqual(current, successor) {
				t.Fatalf("old exit changed the successor: %+v (%v)", current, err)
			}
			open, err := db.OpenAttention(ctx, adopted.ID)
			if err != nil || !reflect.DeepEqual(open, blocker) {
				t.Fatalf("old exit changed the original blocker: %+v (%v)", open, err)
			}
		})
	}
}

type blockedFinalizationCause struct {
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (e *blockedFinalizationCause) Error() string {
	e.once.Do(func() {
		close(e.entered)
		<-e.release
	})
	return "Lead execution: context deadline exceeded"
}

func (*blockedFinalizationCause) Unwrap() error { return context.DeadlineExceeded }

func TestAdoptedFinalizationSerializesPauseWithSteering(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, adopted := claimFinalizationFixture(t)
	if err := steerFinalizationFixture(ctx, db, adopted.ID); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	cause := &blockedFinalizationCause{entered: make(chan struct{}), release: release}
	finalized := make(chan struct{})
	go func() {
		defer close(finalized)
		finishTask(ctx, db, adopted, cause, false, nil)
	}()
	// Wait for prompt rendering, after the ownership check and before saving
	// the pause. A competing steer must wait for this SQLite transaction.
	select {
	case <-cause.entered:
	case <-ctx.Done():
		close(release)
		<-finalized
		t.Fatal("finalizer never reached the checked pause")
	}
	competingCtx, stopCompeting := context.WithTimeout(ctx, 50*time.Millisecond)
	err := steerFinalizationFixture(competingCtx, db, adopted.ID)
	stopCompeting()
	close(release)
	<-finalized
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("competing steer entered the finalization transaction window: %v", err)
	}
	if err := steerFinalizationFixture(ctx, db, adopted.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("steer after pause should see the paused task: %v", err)
	}
	current, err := db.Task(ctx, adopted.ID)
	if err != nil || current.State != store.Reconcile || !reflect.DeepEqual(current.Steering, []string{"Keep this direction"}) {
		t.Fatalf("pause must preserve the committed steering: %+v (%v)", current, err)
	}
}
