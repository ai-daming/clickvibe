package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDispatchReadmitsParkedLeadAfterWorkerSlotIsReleased(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "org/repo"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now},
		{Repo: repo, IssueKey: repo + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now.Add(time.Second)},
	}, nil); err != nil {
		t.Fatal(err)
	}

	started := make(chan store.Task, 2)
	checkAdmission := make(chan struct{})
	observedQueued := make(chan struct{})
	readmitted := make(chan []store.ActorMessage, 1)
	releaseSecondTask := make(chan struct{})
	var firstExecutions atomic.Int32
	execute := func(ctx context.Context, task store.Task) error {
		if task.IssueNumber == 2 {
			started <- task
			select {
			case <-releaseSecondTask:
				_, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
					task.State = store.Merged
					return nil
				})
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if n := firstExecutions.Add(1); n != 1 {
			return fmt.Errorf("parked task entered execute %d times", n)
		}
		watch, unsubscribe := db.WatchTask(task.ID)
		defer unsubscribe()
		started <- task
		select {
		case <-checkAdmission:
		case <-ctx.Done():
			return ctx.Err()
		}
		current, err := db.Task(ctx, task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Queued {
			return fmt.Errorf("parked task expected queued state, got %s", current.State)
		}
		close(observedQueued)
		for {
			select {
			case <-watch:
				current, err := db.Task(ctx, task.ID)
				if err != nil {
					return err
				}
				if current.State != store.Running {
					continue
				}
				pending, err := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
				if err != nil {
					return err
				}
				readmitted <- pending
				<-ctx.Done()
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	limits := []string{repo}
	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		Dispatch(ctx, db, 1, func(context.Context) ([]string, error) { return limits, nil }, execute)
	}()
	defer func() {
		cancel()
		<-dispatched
	}()

	awaitStart := func(issue int) store.Task {
		t.Helper()
		select {
		case task := <-started:
			if task.IssueNumber != issue {
				t.Fatalf("started #%d, expected #%d", task.IssueNumber, issue)
			}
			return task
		case <-ctx.Done():
			t.Fatalf("issue #%d did not start: %v", issue, ctx.Err())
			return store.Task{}
		}
	}
	first := awaitStart(1)
	lead := store.Actor{ID: store.LeadActorID(first.ID), TaskID: first.ID, Role: "lead", Backend: "pi"}
	worker := store.Actor{ID: "w-scheduler-test", TaskID: first.ID, Role: "worker", Backend: "pi"}
	turn := store.ActorTurn{TaskID: first.ID, ActorID: worker.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, nil)
	}); err != nil {
		t.Fatal(err)
	}

	human := hitl.ControlAPI{Store: db}
	needInput := func() {
		t.Helper()
		if err := human.Notify(ctx, store.Attention{Kind: hitl.KindNeedsInput, Prompt: "Which option?"}, first); err != nil {
			t.Fatal(err)
		}
	}
	reply := func(text, wantState string) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			t.Fatal(err)
		}
		var updated store.Task
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			updated, err = hitl.Apply(ctx, tx, first.ID, "reply", human.Name(), body)
			return err
		}); err != nil || updated.State != wantState {
			t.Fatalf("reply %q returned %s, expected %s: %v", text, updated.State, wantState, err)
		}
	}
	needInput()
	if active, err := db.ActiveCount(ctx); err != nil || active != 1 {
		t.Fatalf("running Worker should hold the only slot: count=%d, %v", active, err)
	}
	if task, claimed, err := db.Claim(ctx, 1, limits); err != nil || claimed {
		t.Fatalf("queued task claimed a slot still held by the Worker: %+v, claimed=%t, %v", task, claimed, err)
	}
	reply("reply with Worker still running", store.Running)
	pending, err := db.PendingActorMessages(ctx, first.ID, lead.ID)
	if err != nil || len(pending) != 1 || pending[0].Kind != "human_reply" {
		t.Fatalf("retained-slot reply mailbox: %+v, %v", pending, err)
	}
	if err := db.MarkActorMessagesDelivered(ctx, first.ID, lead.ID, []int64{pending[0].ID}); err != nil {
		t.Fatal(err)
	}

	needInput()
	worker.State, turn.Status = store.ActorIdle, store.TurnDone
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.FinishActorTurn(&turn, worker); err != nil {
			return err
		}
		_, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: first.ID, ToActorID: lead.ID, FromActorID: worker.ID,
			Kind: "worker_finished", Payload: json.RawMessage(`{"summary":"Worker done"}`),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	awaitStart(2)
	reply("reply while slot is full", store.Queued)
	close(checkAdmission)
	select {
	case <-observedQueued:
	case <-ctx.Done():
		t.Fatalf("existing execution did not observe queued state: %v", ctx.Err())
	}

	close(releaseSecondTask)
	select {
	case messages := <-readmitted:
		if len(messages) != 2 || messages[0].Kind != "worker_finished" || messages[1].Kind != "human_reply" ||
			string(messages[1].Payload) != `{"message":"reply while slot is full"}` {
			t.Fatalf("readmitted Lead mailbox: %+v", messages)
		}
	case <-ctx.Done():
		t.Fatalf("parked Lead did not receive re-admission: %v", ctx.Err())
	}
	cancel()
	<-dispatched
	if n := firstExecutions.Load(); n != 1 {
		t.Fatalf("parked task entered execute %d times", n)
	}
}

// Regression: a queued merge hand-off must be executed by the dispatch loop
// even when an actual dispatch session already holds the sole coding slot,
// while other coding tasks stay parked. Dispatch production code is unchanged:
// it always calls Claim, and Claim now re-admits queued merge hand-offs ahead
// of the capacity check.
func TestDispatchExecutesParkedMergeWhileCodingSlotIsHeld(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "org/repo"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now},
		{Repo: repo, IssueKey: repo + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now.Add(time.Second)},
		{Repo: repo, IssueKey: repo + "#3", IssueNumber: 3, State: store.Queued, CreatedAt: now.Add(2 * time.Second)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var third store.Task
	for _, task := range tasks {
		if task.IssueNumber == 3 {
			third = task
		}
	}
	if third.ID == "" {
		t.Fatal("task #3 not seeded")
	}

	codingStarted := make(chan store.Task, 2)
	mergeStarted := make(chan store.Task, 1)
	releaseCoding := make(chan struct{})
	releaseMerge := make(chan struct{})
	var codingExecutions atomic.Int32
	execute := func(ctx context.Context, task store.Task) error {
		switch task.IssueNumber {
		case 1:
			if task.State != store.Running {
				return fmt.Errorf("coding session expected running, got %s", task.State)
			}
			codingExecutions.Add(1)
			codingStarted <- task
			select {
			case <-releaseCoding:
				_, err := db.UpdateTask(ctx, task.ID, store.Running, func(t *store.Task) error {
					t.State = store.Merged
					return nil
				})
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		case 2:
			if n := codingExecutions.Add(1); n != 2 {
				return fmt.Errorf("coding task #2 started as execution %d, slot was not held", n)
			}
			codingStarted <- task
			<-ctx.Done()
			return ctx.Err()
		case 3:
			if task.State != store.Merging || task.ResumeState != "" {
				return fmt.Errorf("merge hand-off expected merging, got %s resume=%q", task.State, task.ResumeState)
			}
			mergeStarted <- task
			select {
			case <-releaseMerge:
				_, err := db.UpdateTask(ctx, task.ID, store.Merging, func(t *store.Task) error {
					t.State = store.Merged
					return nil
				})
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		default:
			return fmt.Errorf("unexpected execution of task #%d in state %s", task.IssueNumber, task.State)
		}
	}
	limits := []string{repo}
	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		Dispatch(ctx, db, 1, func(context.Context) ([]string, error) { return limits, nil }, execute)
	}()
	defer func() {
		cancel()
		<-dispatched
	}()

	awaitStart := func(started chan store.Task, issue int) store.Task {
		t.Helper()
		select {
		case task := <-started:
			if task.IssueNumber != issue {
				t.Fatalf("started #%d, expected #%d", task.IssueNumber, issue)
			}
			return task
		case <-ctx.Done():
			t.Fatalf("issue #%d did not start: %v", issue, ctx.Err())
			return store.Task{}
		}
	}
	secondQueued := func() {
		t.Helper()
		queued, _, err := db.Tasks(ctx, store.Filter{State: store.Queued})
		if err != nil {
			t.Fatal(err)
		}
		if len(queued) != 1 || queued[0].IssueNumber != 2 {
			t.Fatalf("coding task #2 must stay queued while the slot is held: %+v", queued)
		}
	}

	// The dispatch session claims the oldest coding task and holds the sole slot.
	awaitStart(codingStarted, 1)

	// approve_merge parks #3 while the coding session keeps the slot occupied.
	if _, err := db.UpdateTask(ctx, third.ID, store.Queued, func(t *store.Task) error {
		t.ResumeState = store.Merging
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The dispatch loop re-admits the parked merge although the capacity is
	// fully consumed by the running coding session.
	awaitStart(mergeStarted, 3)
	if active, err := db.ActiveCount(ctx); err != nil || active != 1 {
		t.Fatalf("executing merge must not consume a slot: count=%d err=%v", active, err)
	}

	// Give the dispatch loop several ticks: the other coding task cannot start
	// while the sole slot is held.
	time.Sleep(700 * time.Millisecond)
	secondQueued()

	// Completing the merge also frees nothing; #2 stays parked.
	close(releaseMerge)
	time.Sleep(600 * time.Millisecond)
	secondQueued()

	// Releasing the coding session frees the slot and #2 is finally admitted.
	close(releaseCoding)
	awaitStart(codingStarted, 2)
	cancel()
	<-dispatched
}
