package runner

import (
	"context"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestPiSlotCancellationKeepsTalkQueued(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	slots := NewPiTurns(1)
	c, db, task := startPiWorkerController(t, mockPiWorkerSessions(t, slots))
	worker := spawnPiWorker(t, c, "fixture")
	waitPiWireCount(t, worker.WorktreePath, "prompt", 1)

	if _, err := c.Abort(ctx, worker.WorkerID); err != nil {
		t.Fatal(err)
	}

	resume := slots.PauseAdmission()
	defer resume()

	receipt, err := c.Talk(ctx, "", worker.WorkerID, "queued-chat", "retained chat")
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if receipt.Delivery != "queued" {
		t.Fatalf("talk delivery = %q, want queued", receipt.Delivery)
	}

	if _, err := c.Send(ctx, worker.WorkerID, "discarded formal input", false); err != nil {
		t.Fatalf("send while paused: %v", err)
	}
	waitPiWorkerAction(t, c, worker.WorkerID, errPiAdmission.Error())

	stopped, err := c.Abort(ctx, worker.WorkerID)
	if err != nil {
		t.Fatalf("abort: %v", err)
	}
	if stopped.State != store.ActorFailed {
		t.Fatalf("actor status = %v, want %v", stopped, store.ActorFailed)
	}

	pending, err := db.PendingActorMessages(ctx, task.ID, worker.WorkerID)
	if err != nil {
		t.Fatalf("pending messages: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending messages = %d, want 1", len(pending))
	}
	if pending[0].ID != receipt.MessageID {
		t.Fatalf("pending ID = %d, want %d", pending[0].ID, receipt.MessageID)
	}
	if pending[0].Kind != store.MailboxTalk {
		t.Fatalf("pending kind = %v, want %v", pending[0].Kind, store.MailboxTalk)
	}

	waitPiWireCount(t, worker.WorktreePath, "prompt", 1)

	resume()

	if _, err := c.Send(ctx, worker.WorkerID, "new formal input", false); err != nil {
		t.Fatalf("send after resume: %v", err)
	}
	waitPiWireCount(t, worker.WorktreePath, "prompt", 2)
}
