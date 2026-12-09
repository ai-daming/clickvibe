package runner

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestPiWorkerWatchdogStartsAtAdmission(t *testing.T) {
	for _, tt := range []struct {
		name   string
		reason string
	}{
		{name: "idle timeout", reason: "worker emitted no activity for 10m0s"},
		{name: "total timeout despite recent activity", reason: "worker turn exceeded 2h0m0s"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			turns := NewPiTurns(1)
			release := sync.OnceFunc(turns.adopt())
			t.Cleanup(release)
			ds := mockPiWorkerSessions(t, turns)
			db, task, repo, root := newDetachedStore(t)
			const budget = 120 * time.Minute
			repo.WorkerTurnTimeoutMinutes = int(budget / time.Minute)
			cfg := detachedConfig(db, task, repo, root, nil)
			cfg.Detached = ds
			c := NewTaskController(cfg)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			c.ctx = ctx
			if err := c.initialize(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				cleanup, done := context.WithTimeout(context.WithoutCancel(t.Context()), 8*time.Second)
				defer done()
				if err := c.suspend(cleanup, "test finished"); err != nil {
					t.Error(err)
				}
			})

			rt, err := c.spawnWorker(WorkerSpec{Label: "queued", Prompt: "queued assignment", TargetFiles: []string{"queued"}})
			if err != nil {
				t.Fatal(err)
			}
			pumpPiWorker(t, c, func() bool {
				actor, err := db.Actor(ctx, task.ID, rt.actor.ID)
				return err == nil && actor.LastAction == errPiAdmission.Error()
			})
			if err := c.onDeadline(rt.turn.StartedAt.Add(121 * time.Minute)); err != nil {
				t.Fatal(err)
			}
			if rt.stop != nil {
				t.Fatalf("queued Pi Worker stopped before admission: %q", rt.stop.reason)
			}
			if got := piWireCount(rt.actor.WorktreePath, "prompt"); got != 0 {
				t.Fatalf("queued worker wrote %d prompts", got)
			}
			if at := c.nextDeadline(); !at.IsZero() {
				t.Fatalf("queued worker has a watchdog deadline %s", at)
			}
			queued, err := db.ActiveActorTurn(ctx, task.ID, rt.actor.ID)
			if err != nil || queued.QueueStartedAt.IsZero() || !queued.ExecutionStartedAt.IsZero() || !queued.ExecutionDeadline.IsZero() {
				t.Fatalf("persisted queued turn = %+v (%v)", queued, err)
			}
			if delay := time.Until(queued.QueueStartedAt.Add(time.Millisecond)); delay > 0 {
				time.Sleep(delay)
			}

			waiting := rt.status("")
			if waiting.Phase != "queued" || waiting.QueueWaitMS <= 0 {
				t.Fatalf("queued worker status = %+v", waiting)
			}

			releasedAt := time.Now()
			release()
			var activityAt, deadlineAtActivity time.Time
			for rt.operation != nil || activityAt.IsZero() {
				update := nextValue(t, c.ctx, c.updates)
				toolActivity := update.id == rt.actor.ID && update.event != nil &&
					update.event.Kind == SessionActivity && update.event.Trace.Action == "bash echo hi"
				if toolActivity {
					turn, err := db.ActiveActorTurn(ctx, task.ID, rt.actor.ID)
					if err != nil || turn.ExecutionDeadline.IsZero() {
						t.Fatalf("tool activity arrived without a persisted execution deadline: %+v (%v)", turn, err)
					}
					activityAt, deadlineAtActivity = update.event.EmittedAt, turn.ExecutionDeadline
				}
				if err := c.receive(update); err != nil {
					t.Fatal(err)
				}
				if toolActivity && (activityAt.IsZero() || rt.lastActivity.Before(activityAt)) {
					t.Fatalf("tool activity at %s did not refresh the idle anchor %s", activityAt, rt.lastActivity)
				}
			}
			admitted, err := db.ActiveActorTurn(ctx, task.ID, rt.actor.ID)
			if err != nil || admitted.ExecutionStartedAt.Before(releasedAt) ||
				admitted.ExecutionDeadline.Sub(admitted.ExecutionStartedAt) != budget ||
				!admitted.ExecutionDeadline.Equal(deadlineAtActivity) {
				t.Fatalf("admitted turn = %+v (%v), released slot at %s, deadline at tool activity %s",
					admitted, err, releasedAt, deadlineAtActivity)
			}
			running := rt.status("")
			if running.Phase != "executing" || running.QueueWaitMS < waiting.QueueWaitMS {
				t.Fatalf("admitted worker status = %+v, previously %+v", running, waiting)
			}
			if got := piWireCount(rt.actor.WorktreePath, "prompt"); got != 1 {
				t.Fatalf("admitted worker wrote %d prompts, want one", got)
			}

			deadline := rt.lastActivity.Add(10 * time.Minute)
			if tt.name == "total timeout despite recent activity" {
				deadline = admitted.ExecutionDeadline
				rt.lastActivity = deadline.Add(-time.Minute)
			}
			if at := c.nextDeadline(); !at.Equal(deadline) {
				t.Fatalf("armed deadline %s, want %s", at, deadline)
			}
			if err := c.onDeadline(deadline.Add(-time.Nanosecond)); err != nil {
				t.Fatal(err)
			}
			if rt.stop != nil {
				t.Fatalf("worker stopped early: %q", rt.stop.reason)
			}
			if err := c.onDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			if rt.stop == nil || !strings.Contains(rt.stop.reason, tt.reason) {
				t.Fatalf("worker stop at %s = %+v, want %q", deadline, rt.stop, tt.reason)
			}
			pumpPiWorker(t, c, func() bool { return rt.turn == nil })
			closed, err := db.ActorTurns(ctx, task.ID, rt.actor.ID)
			if err != nil || len(closed) != 1 || closed[0].Status != store.TurnAborted ||
				!strings.Contains(closed[0].Summary, tt.reason) || !closed[0].ExecutionDeadline.Equal(admitted.ExecutionDeadline) {
				t.Fatalf("durable timed-out turns = %+v (%v), want %q", closed, err, tt.reason)
			}
		})
	}
}

// Run controller updates on the test goroutine so the watchdog can be driven
// with synthetic time without racing a live controller loop.
func pumpPiWorker(t *testing.T, c *TaskController, until func() bool) {
	t.Helper()
	for !until() {
		update := nextValue(t, c.ctx, c.updates)
		if err := c.receive(update); err != nil {
			t.Fatal(err)
		}
	}
}
