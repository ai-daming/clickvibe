package runner

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestWorkerSpawnRechecksLeadInputAfterPreparingWorktree(t *testing.T) {
	const stop = "Stop. Do not start another Worker."
	var prepared Workspace
	var preparedID string
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		create := h.c.config.CreateWorker
		h.c.config.CreateWorker = func(ctx context.Context, id string) (Workspace, error) {
			ws, err := create(ctx, id)
			if err != nil {
				return ws, err
			}
			if preparedID == "" {
				prepared, preparedID = ws, id
				return ws, dialogueReply(ctx, h.db, h.task.ID, stop)
			}
			return ws, nil
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan"}); !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn after committed reply: %v", err)
	}
	if preparedID == "" {
		t.Fatal("test did not reach worktree preparation")
	}
	if _, err := os.Stat(prepared.Dir); !os.IsNotExist(err) {
		t.Fatalf("prepared worktree was not removed: %v", err)
	}
	if _, err := h.db.Actor(h.ctx, h.task.ID, preparedID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale worker actor was committed: %v", err)
	}
	if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, preparedID); err != nil || len(turns) != 0 || len(h.worker) != 0 {
		t.Fatalf("stale spawn admitted %d turns and %d drivers: %v", len(turns), len(h.worker), err)
	}
	if prompt := nextValue(t, h.ctx, lead.steers); !strings.Contains(prompt, stop) {
		t.Fatalf("Lead steer omitted the stop: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	h.startWorker(t, "updated plan", "allowed.txt")
}

func TestWorkerAdmissionRejectsUnseenReplyAndAllowsRecovery(t *testing.T) {
	h := newControllerHarness(t, time.Minute)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	idle, idleDriver := h.startWorker(t, "idle", "idle.txt")
	idleDriver.finish(t, "completed")
	h.awaitActor(t, idle.WorkerID, store.ActorIdle)
	h.awaitLeadMailboxEmpty(t)
	active, activeDriver := h.startWorker(t, "active", "active.txt")
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()

	const stop = "Stop assigning Workers until you have reviewed this."
	if err := dialogueReply(h.ctx, h.db, h.task.ID, stop); err != nil {
		t.Fatal(err)
	}
	nextValue(t, h.ctx, lead.rejected)
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan", TargetFiles: []string{"new.txt"}}); !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn with unseen input: %v", err)
	}
	for _, worker := range []WorkerStatus{idle, active} {
		if _, err := h.c.Send(h.ctx, worker.WorkerID, "Stale steering", true); !errors.Is(err, errUndeliveredLeadInput) {
			t.Fatalf("send to %s with unseen input: %v", worker.WorkerID, err)
		}
		if pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, worker.WorkerID); err != nil || len(pending) != 0 {
			t.Fatalf("stale send was enqueued: %+v (%v)", pending, err)
		}
		if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID); err != nil || len(turns) != 1 {
			t.Fatalf("stale send started another turn: %+v (%v)", turns, err)
		}
	}
	if len(idleDriver.initial)+len(activeDriver.initial)+len(activeDriver.aborts)+len(activeDriver.steers)+len(h.worker) != 0 {
		t.Fatal("stale request started, steered, or interrupted a worker")
	}
	if _, err := h.c.Abort(h.ctx, active.WorkerID); err != nil {
		t.Fatalf("abort during pending stop: %v", err)
	}
	nextValue(t, h.ctx, activeDriver.aborts)
	if _, err := h.c.Close(h.ctx, active.WorkerID); err != nil {
		t.Fatalf("close during pending stop: %v", err)
	}
	h.awaitActor(t, active.WorkerID, store.ActorClosed)

	lead.finish(t, `{"status":"needs_input","question":"This stale decision must wait."}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, stop) {
		t.Fatalf("next Lead turn omitted the stop: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	if _, err := h.c.Send(h.ctx, idle.WorkerID, "Updated assignment", false); err != nil {
		t.Fatalf("send after Lead received input: %v", err)
	}
	if prompt := nextValue(t, h.ctx, idleDriver.initial); prompt != "Updated assignment" {
		t.Fatalf("resumed worker received %q", prompt)
	}
}

func TestWorkerReplacementDefersStartWhileLeadInputIsPending(t *testing.T) {
	const stop = "Stop before starting the replacement turn."
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.WorkerChanges = func(ctx context.Context, _ store.Actor, _ bool, _ []PeerScope) ([]string, []string, error) {
			// An admitted interrupt can finish just as a new human reply arrives.
			return nil, nil, dialogueReply(ctx, h.db, h.task.ID, stop)
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, session := h.startWorker(t, "interruptible", "work.txt")
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()

	status, err := h.c.Send(h.ctx, worker.WorkerID, "Replacement assignment", true)
	if err != nil || status.Delivery != "queued" {
		t.Fatalf("replacement did not stay queued: %+v (%v)", status, err)
	}
	nextValue(t, h.ctx, session.aborts)
	nextValue(t, h.ctx, lead.rejected)
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID)
	if err != nil || len(turns) != 1 || turns[0].Status != store.TurnAborted || len(session.initial) != 0 {
		t.Fatalf("replacement started before the stop reached Lead: %+v (%v)", turns, err)
	}
	if pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, store.LeadActorID(h.task.ID)); err != nil ||
		len(pending) != 1 || pending[0].Kind != store.MailboxHumanReply {
		t.Fatalf("deferred start emitted a Worker failure or dropped the reply: %+v (%v)", pending, err)
	}

	lead.finish(t, `{"status":"needs_input","question":"This stale decision must wait."}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, stop) {
		t.Fatalf("Lead did not receive stop: %q", prompt)
	}
	if prompt := nextValue(t, h.ctx, session.initial); prompt != "Replacement assignment" {
		t.Fatalf("replacement prompt: %q", prompt)
	}
}

func TestWorkerSpawnBlockedCleanupFailureIsRedacted(t *testing.T) {
	const secret = "ghp_fixtureSecretToken123456789"
	const detail = "fixture worktree removal denied"
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		create := h.c.config.CreateWorker
		h.c.config.CreateWorker = func(ctx context.Context, id string) (Workspace, error) {
			ws, err := create(ctx, id)
			if err != nil {
				return ws, err
			}
			return ws, dialogueReply(ctx, h.db, h.task.ID, "Stop before starting work.")
		}
		h.c.config.RemoveWorker = func(context.Context, store.Actor) error {
			return errors.New(detail + "\n" + secret + strings.Repeat(" extra", 500))
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan"})
	if !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn lost its admission failure: %v", err)
	}
	message := err.Error()
	if !strings.Contains(message, "Worker turn admission") || !strings.Contains(message, detail) ||
		strings.ContainsAny(message, "\r\n") || strings.Contains(message, secret) || len(message) > 500 {
		t.Fatalf("cleanup cause was missing or unsafe: %q", message)
	}
	if len(h.worker) != 0 {
		t.Fatal("blocked spawn started a Worker driver")
	}
}
