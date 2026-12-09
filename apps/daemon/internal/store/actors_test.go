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
		if _, err := tx.ResolveActorModel(workerTurn, "gpt-fixture"); err != nil {
			return err
		}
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
	_, cursor, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error { return finish(tx, rollback) }); !errors.Is(err, rollback) {
		t.Fatalf("rollback: %v", err)
	}
	events, latest, _, err := db.Events(ctx, cursor)
	if err != nil || len(events) != 0 || latest != cursor {
		t.Fatalf("rolled-back completion published events: %+v, %v", events, err)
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
	if err != nil || workerRunning.State != ActorRunning || workerRunning.LastAction != "tests" || workerRunning.Model != "" {
		t.Fatalf("rolled-back actor: %+v, %v", workerRunning, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error { return finish(tx, nil) }); err != nil {
		t.Fatal(err)
	}
	events, _, _, err = db.Events(ctx, cursor)
	if err != nil || len(events) != 1 {
		t.Fatalf("terminal-only model resolution should publish only run.finished: %+v, %v", events, err)
	}
	requireRunFinished(t, events[0], Run{
		ID: workerTurn.ID, TaskID: task.ID, ActorID: worker.ID, Role: "worker",
		Status: TurnDone, Model: "gpt-fixture", TokensIn: 120, TokensOut: 23,
	})
	select {
	case <-watch:
	default:
		t.Fatal("no notification for committed message")
	}
	projected, err := db.Run(ctx, task.ID, workerTurn.ID)
	if err != nil || projected.ActorID != worker.ID || projected.Status != "done" ||
		projected.ParentRunID == nil || *projected.ParentRunID != leadTurn.ID || projected.TokensIn != 120 ||
		projected.SessionID != "thread" || projected.Model != "gpt-fixture" ||
		len(projected.ChangedFiles) != 1 || projected.ChangedFiles[0] != "src/main.go" {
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
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.ResolveActorModel(workerTurn, "too-late")
		return err
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("model update from a finished turn: %v", err)
	}
	second := ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "steer"}
	if err := db.Change(ctx, func(tx *Tx) error { return tx.StartActorTurn(&second, nil) }); err != nil ||
		second.ID <= legacy.ID || second.ResumedFrom == nil || *second.ResumedFrom != workerTurn.ID {
		t.Fatalf("follow-up turn: %+v, %v", second, err)
	}
}

// TestActorTurnEventsProjectActorMetadata pins the store contract that the
// run_history projection and persisted run.started/run.resumed/run.finished
// payloads of a non-first actor turn carry actor_id and attempt = turn_index,
// while legacy runs keep their lifecycle attempt without actor identity.
func TestActorTurnEventsProjectActorMetadata(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 100)
	seedTasks(t, db, "test/actors-meta", Running)
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil || len(tasks) == 0 {
		t.Fatalf("seed: %v (%d)", err, len(tasks))
	}
	task := tasks[0]
	lead := Actor{ID: LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "pi"}
	finish := func(turn *ActorTurn, summary string) error {
		return db.Change(ctx, func(tx *Tx) error {
			pending, err := tx.Actor(turn.TaskID, turn.ActorID)
			if err != nil {
				return err
			}
			pending.State = ActorIdle
			turn.Status, turn.Summary = TurnDone, summary
			return tx.FinishActorTurn(turn, pending)
		})
	}
	first := ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		return tx.StartActorTurn(&first, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if err := finish(&first, "first"); err != nil {
		t.Fatal(err)
	}
	second := ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "steer"}
	if err := db.Change(ctx, func(tx *Tx) error { return tx.StartActorTurn(&second, nil) }); err != nil {
		t.Fatal(err)
	}
	if second.TurnIndex != 2 || second.ResumedFrom == nil || *second.ResumedFrom != first.ID {
		t.Fatalf("second turn ancestry: index=%d resumed=%v", second.TurnIndex, second.ResumedFrom)
	}
	if err := finish(&second, "second"); err != nil {
		t.Fatal(err)
	}

	projected, err := db.Run(ctx, task.ID, second.ID)
	if err != nil || projected.ActorID != lead.ID || projected.Attempt != 2 || projected.TriggerKind != "steer" ||
		projected.ResumedFrom == nil || *projected.ResumedFrom != first.ID {
		t.Fatalf("projection lost actor metadata: %+v (%v)", projected, err)
	}
	type payload struct {
		ID      int64  `json:"id"`
		RunID   int64  `json:"run_id"`
		ActorID string `json:"actor_id"`
		Attempt int    `json:"attempt"`
	}
	seen := map[string]bool{}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.RunID == nil || *event.RunID != second.ID {
			continue
		}
		var got payload
		if err := json.Unmarshal(event.Payload, &got); err != nil {
			t.Fatalf("event %s: %v", event.Type, err)
		}
		if got.ID != second.ID || got.RunID != second.ID || got.ActorID != lead.ID || got.Attempt != 2 {
			t.Fatalf("%s lost actor metadata: %s", event.Type, event.Payload)
		}
		seen[event.Type] = true
	}
	for _, typ := range []string{"run.started", "run.resumed", "run.finished"} {
		if !seen[typ] {
			t.Fatalf("missing %s event for the second actor turn", typ)
		}
	}

	// Legacy lifecycle attempt contract: attempt stays >= 1 with no actor_id.
	// Production legacy runs emit run.started through the logged start path.
	legacy, err := db.StartLoggedRun(ctx, Run{TaskID: task.ID, Role: "reviewer", Attempt: task.ReviewRounds + 1},
		func(*Run) error { return nil })
	if err != nil || legacy.ActorID != "" || legacy.Attempt != task.ReviewRounds+1 {
		t.Fatalf("legacy run identity: %+v (%v)", legacy, err)
	}
	events, _, _, err = db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != "run.started" || event.RunID == nil || *event.RunID != legacy.ID {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal(event.Payload, &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["actor_id"]; ok {
			t.Fatalf("legacy run.started carries actor_id: %s", event.Payload)
		}
		if attempt, ok := raw["attempt"].(float64); !ok || attempt != float64(task.ReviewRounds+1) {
			t.Fatalf("legacy run.started lost attempt: %s", event.Payload)
		}
		return
	}
	t.Fatal("missing run.started event for the legacy run")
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
}

// TestActorTurnExecutionTimestampsPersistAndStayFirst covers the queue and
// execution clocks behind issue #411: stamps reload, cannot be reset, a late
// queue event leaves execution intact, and wait-only runs report zero duration.
func TestActorTurnExecutionTimestampsPersistAndStayFirst(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	seedTasks(t, db, "test/actors-clocks", Running)
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil || len(tasks) == 0 {
		t.Fatalf("seed: %v (%d)", err, len(tasks))
	}
	task := tasks[0]
	worker := Actor{ID: "pi-worker", TaskID: task.ID, Role: "worker", Backend: "pi"}
	turn := ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if !turn.QueueStartedAt.IsZero() || !turn.ExecutionStartedAt.IsZero() || !turn.ExecutionDeadline.IsZero() {
		t.Fatalf("fresh turn carries clocks: %+v", turn)
	}
	// Backdate the legacy start clock so a duration taken from it instead of
	// the execution clock cannot coincide with the expected value.
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("UPDATE actor_turns SET started_at=? WHERE id=?", ns(turn.StartedAt.Add(-2*time.Hour)), turn.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	queuedAt := time.Now().UTC().Add(-2 * time.Second)
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.RecordActorTurnQueueStart(task.ID, worker.ID, turn.ID, queuedAt)
	}); err != nil {
		t.Fatal(err)
	}
	// A second queue event must not move the first admission time.
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.RecordActorTurnQueueStart(task.ID, worker.ID, turn.ID, queuedAt.Add(-time.Second))
	}); err != nil {
		t.Fatal(err)
	}
	startedAt := time.Now().UTC()
	deadline := startedAt.Add(time.Minute)
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.RecordActorTurnExecution(task.ID, worker.ID, turn.ID, startedAt, deadline)
	}); err != nil {
		t.Fatal(err)
	}
	// Re-stamping execution must fail rather than overwrite the first run.
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.RecordActorTurnExecution(task.ID, worker.ID, turn.ID, startedAt.Add(time.Hour), deadline.Add(time.Hour))
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second execution stamp: %v", err)
	}
	// A late queue event after execution persisted keeps execution clocks.
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.RecordActorTurnQueueStart(task.ID, worker.ID, turn.ID, queuedAt.Add(-2*time.Second))
	}); err != nil {
		t.Fatal(err)
	}
	// Wrong turn identity is rejected.
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.RecordActorTurnExecution(task.ID, worker.ID, turn.ID+1000, startedAt, deadline)
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("unknown turn stamp: %v", err)
	}

	running, err := db.ActiveActorTurn(ctx, task.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !running.QueueStartedAt.Equal(queuedAt) || !running.ExecutionStartedAt.Equal(startedAt) ||
		!running.ExecutionDeadline.Equal(deadline) || !running.StartedAt.Equal(turn.StartedAt.Add(-2*time.Hour)) {
		t.Fatalf("reloaded clocks = queue %s execution %s deadline %s start %s", running.QueueStartedAt,
			running.ExecutionStartedAt, running.ExecutionDeadline, running.StartedAt)
	}

	if err := db.Change(ctx, func(tx *Tx) error {
		actor, err := tx.Actor(task.ID, worker.ID)
		if err != nil {
			return err
		}
		actor.State = ActorIdle
		running.Status = TurnDone
		return tx.FinishActorTurn(&running, actor)
	}); err != nil {
		t.Fatal(err)
	}
	wantDuration := max(int64(0), running.FinishedAt.Sub(startedAt).Milliseconds())
	if running.DurationMS != wantDuration {
		t.Fatalf("duration measured from execution start: %d, want %d", running.DurationMS, wantDuration)
	}
	finished, err := db.ActorTurns(ctx, task.ID, worker.ID)
	if err != nil || len(finished) != 1 {
		t.Fatalf("persisted turns: %+v (%v)", finished, err)
	}
	if !finished[0].QueueStartedAt.Equal(queuedAt) || !finished[0].ExecutionStartedAt.Equal(startedAt) ||
		!finished[0].ExecutionDeadline.Equal(deadline) {
		t.Fatalf("finished clocks = %+v", finished[0])
	}

	// A queued turn that never executes reports zero duration.
	waiter := ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "steer"}
	if err := db.Change(ctx, func(tx *Tx) error { return tx.StartActorTurn(&waiter, nil) }); err != nil {
		t.Fatal(err)
	}
	waitQueued := time.Now().UTC().Add(-5 * time.Second)
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.RecordActorTurnQueueStart(task.ID, worker.ID, waiter.ID, waitQueued)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		actor, err := tx.Actor(task.ID, worker.ID)
		if err != nil {
			return err
		}
		actor.State = ActorIdle
		waiter.Status = TurnAborted
		return tx.FinishActorTurn(&waiter, actor)
	}); err != nil {
		t.Fatal(err)
	}
	if waiter.DurationMS != 0 || !waiter.ExecutionStartedAt.IsZero() {
		t.Fatalf("wait-only duration = %d (execution %s)", waiter.DurationMS, waiter.ExecutionStartedAt)
	}

	// Clocks survive a reopen of the database file.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	reloaded, err := reopened.ActorTurns(ctx, task.ID, worker.ID)
	if err != nil || len(reloaded) != 2 {
		t.Fatalf("reopened turns: %+v (%v)", reloaded, err)
	}
	if !reloaded[0].ExecutionStartedAt.Equal(startedAt) || !reloaded[0].ExecutionDeadline.Equal(deadline) {
		t.Fatalf("reopened execution clocks = %+v", reloaded[0])
	}
}
