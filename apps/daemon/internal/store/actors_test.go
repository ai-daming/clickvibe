package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestActorTurnAndWorkerEventCommitTogether(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 100)
	seedTasks(t, db, "test/actors", Running)
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	lead := Actor{ID: LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "pi"}
	worker := Actor{ID: "w-1", TaskID: task.ID, Role: "worker", Backend: "codex", BaseSHA: "baseline"}
	leadTurn := ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "initial"}
	workerTurn := ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		if err := tx.StartActorTurn(&leadTurn, nil); err != nil {
			return err
		}
		workerTurn.ParentRunID = &leadTurn.ID
		return tx.StartActorTurn(&workerTurn, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		second := ActorTurn{TaskID: task.ID, ActorID: worker.ID}
		return tx.StartActorTurn(&second, nil)
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second active turn: %v", err)
	}
	if err := db.RecordActorProgress(ctx, workerTurn, "tests", 120, 23, map[string]string{"action": "tests"}); err != nil {
		t.Fatal(err)
	}

	worker.State, worker.SessionID, worker.ChangedFiles = ActorIdle, "thread", []string{"src/main.go"}
	worker.LastAction = "worker_finished"
	workerTurn.Status, workerTurn.Summary = TurnDone, "done"
	workerFinished := ActorMessage{TaskID: task.ID, FromActorID: worker.ID, ToActorID: lead.ID,
		Kind: "worker_finished", Payload: json.RawMessage(`{"summary":"done"}`)}
	rollback := errors.New("roll back event and turn")
	finish := func(tx *Tx, after error) error {
		if err := tx.FinishActorTurn(&workerTurn, worker); err != nil {
			return err
		}
		if _, err := tx.EnqueueActorMessage(workerFinished); err != nil {
			return err
		}
		return after
	}
	watch, unsubscribe := db.WatchTask(task.ID)
	defer unsubscribe()
	if err := db.Change(ctx, func(tx *Tx) error { return finish(tx, rollback) }); !errors.Is(err, rollback) {
		t.Fatalf("rollback: %v", err)
	}
	select {
	case <-watch:
		t.Fatal("subscriber was notified of a rollback")
	default:
	}
	pending, err := db.PendingActorMessages(ctx, task.ID, lead.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("rolled-back mailbox: %v, %v", pending, err)
	}
	workerRunning, err := db.Actor(ctx, task.ID, worker.ID)
	if err != nil || workerRunning.State != ActorRunning || workerRunning.LastAction != "tests" {
		t.Fatalf("rolled-back actor: %+v, %v", workerRunning, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error { return finish(tx, nil) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-watch:
	default:
		t.Fatal("no notification for committed message")
	}
	projected, err := db.Run(ctx, task.ID, workerTurn.ID)
	if err != nil || projected.ActorID != worker.ID || projected.Status != "done" ||
		projected.ParentRunID == nil || *projected.ParentRunID != leadTurn.ID || projected.TokensIn != 120 ||
		projected.SessionID != "thread" || len(projected.ChangedFiles) != 1 || projected.ChangedFiles[0] != "src/main.go" {
		t.Fatalf("run projection: %+v, %v", projected, err)
	}
	if workerTurn.FinishedAt.IsZero() || workerTurn.TokensOut != 23 {
		t.Fatalf("finished turn does not include final audit counters: %+v", workerTurn)
	}
	workerIdle, err := db.Actor(ctx, task.ID, worker.ID)
	if err != nil || workerIdle.State != ActorIdle || workerIdle.LastAction != "worker_finished" {
		t.Fatalf("committed worker lifecycle: %+v, %v", workerIdle, err)
	}
	legacy, err := db.StartRun(ctx, Run{TaskID: task.ID, Role: "reviewer"})
	if err != nil || legacy.ID <= workerTurn.ID {
		t.Fatalf("public ID overlaps an actor turn: %+v, %v", legacy, err)
	}
	second := ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "steer"}
	if err := db.Change(ctx, func(tx *Tx) error { return tx.StartActorTurn(&second, nil) }); err != nil ||
		second.ID <= legacy.ID || second.ResumedFrom == nil || *second.ResumedFrom != workerTurn.ID {
		t.Fatalf("follow-up turn: %+v, %v", second, err)
	}
}

func TestActorMailboxPreservesOrderAcrossRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedTasks(t, db, "test/mailbox", Running)
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	task, other := tasks[0], tasks[1]
	lead := Actor{ID: LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "pi"}
	otherLead := Actor{ID: LeadActorID(other.ID), TaskID: other.ID, Role: "lead", Backend: "pi"}
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		return tx.CreateActor(&otherLead)
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"worker_finished", "worker_stalled", "human_reply"} {
		_, err := db.EnqueueActorMessage(ctx, ActorMessage{TaskID: task.ID, ToActorID: lead.ID,
			Kind: kind, Payload: json.RawMessage(`{"text":"input"}`)})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	pending, err := reopened.PendingActorMessages(ctx, task.ID, lead.ID)
	if err != nil || len(pending) != 3 || pending[0].Kind != "worker_finished" ||
		pending[1].Kind != "worker_stalled" || pending[2].Kind != "human_reply" {
		t.Fatalf("pending order after startup: %+v, %v", pending, err)
	}
	if err := reopened.MarkActorMessagesDelivered(ctx, other.ID, otherLead.ID, []int64{pending[0].ID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("delivery was not scoped to its mailbox: %v", err)
	}
	ids := []int64{pending[0].ID, pending[1].ID, pending[2].ID}
	if err := reopened.MarkActorMessagesDelivered(ctx, task.ID, lead.ID, ids); err != nil {
		t.Fatal(err)
	}
	pending, err = reopened.PendingActorMessages(ctx, task.ID, lead.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("delivered messages still pending: %+v, %v", pending, err)
	}
	count, err := reopened.ActorTurnCount(ctx, task.ID, time.Time{})
	if err != nil || count != 0 {
		t.Fatalf("mailbox items consume no turns: %d, %v", count, err)
	}
}
