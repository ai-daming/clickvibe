package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDispatchOwnedRefreshesRepoCapBetweenClaims(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "org/repo"
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now},
		{Repo: repo, IssueKey: repo + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}

	reads := 0
	DispatchOwned(ctx, ctx, db, 3, func(context.Context) ([]store.RepoAdmission, error) {
		reads++
		capacity := 1
		if reads == 1 {
			capacity = 3
		}
		if reads == 3 {
			stop()
		}
		return []store.RepoAdmission{{Repo: repo, MaxActiveTasks: capacity}}, nil
	}, func(ctx context.Context, _ store.Task) error {
		<-ctx.Done()
		return ctx.Err()
	}, nil, nil, nil)

	queued, _, err := db.Tasks(t.Context(), store.Filter{Repo: repo, State: store.Queued})
	if err != nil || len(queued) != 1 || queued[0].IssueNumber != 2 {
		t.Fatalf("task #2 must stay queued after the cap drops between claims: %+v (%v)", queued, err)
	}
}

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
	needInput := func() int64 {
		t.Helper()
		if err := human.Notify(ctx, store.Attention{Kind: hitl.KindNeedsInput, Prompt: "Which option?"}, first); err != nil {
			t.Fatal(err)
		}
		attention, err := db.OpenAttention(ctx, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		return attention.ID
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
	attentionID := needInput()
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

	// A Lead answer can restore the paused phase with the same blocker.
	if _, err := db.UpdateTask(ctx, first.ID, store.Running, func(task *store.Task) error {
		task.State = store.NeedsInput
		return nil
	}); err != nil {
		t.Fatal(err)
	}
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
		if len(messages) != 2 || messages[0].Kind != "worker_finished" || messages[1].Kind != store.MailboxHumanReply {
			t.Fatalf("readmitted Lead mailbox: %+v", messages)
		}
		var reply store.LeadReply
		if err := json.Unmarshal(messages[1].Payload, &reply); err != nil ||
			reply.Message != "reply while slot is full" || reply.Phase != store.NeedsInput ||
			reply.AttentionID == nil || *reply.AttentionID != attentionID {
			t.Fatalf("readmitted Lead reply: %s, %v", messages[1].Payload, err)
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

// Regression: approve_merge parks a real merge hand-off, but under the
// current slot accounting an executing merge holds a slot just like coding
// work. With the sole slot held by a running coding session the parked merge
// must wait; once the coding session releases its slot the merge is admitted
// and in turn holds the slot, so the remaining coding task stays parked until
// the merge completes. Dispatch production code is unchanged: it always calls
// Claim, and Claim re-admits queued merge hand-offs with priority while
// respecting the global limit.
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
	var firstID, thirdID string
	for _, task := range tasks {
		if task.IssueNumber == 1 {
			firstID = task.ID
		}
		if task.IssueNumber == 3 {
			thirdID = task.ID
		}
	}
	if firstID == "" || thirdID == "" {
		t.Fatal("tasks #1 and #3 must be seeded")
	}

	codingStarted := make(chan store.Task, 2)
	mergeStarted := make(chan store.Task, 1)
	mergeDone := make(chan struct{})
	releaseCoding := make(chan struct{})
	releaseMerge := make(chan struct{})
	var codingExecutions atomic.Int32
	execute := func(ctx context.Context, task store.Task) error {
		switch task.IssueNumber {
		case 1:
			if task.State != store.Running {
				return fmt.Errorf("coding session expected running, got %s", task.State)
			}
			if n := codingExecutions.Add(1); n != 1 {
				return fmt.Errorf("coding session entered execute %d times", n)
			}
			codingStarted <- task
			select {
			case <-releaseCoding:
				if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(t *store.Task) error {
					t.State = store.Merged
					return nil
				}); err != nil {
					return err
				}
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		case 2:
			// Admission is only legitimate after the merge fully completed and
			// the coding session released the sole slot; reading both states
			// serializes this check against the claimed admissions above.
			first, err := db.Task(ctx, firstID)
			if err != nil {
				return err
			}
			merged, err := db.Task(ctx, thirdID)
			if err != nil {
				return err
			}
			if first.State != store.Merged || merged.State != store.Merged {
				return fmt.Errorf("coding task #2 admitted while slot work is incomplete: #1=%s #3=%s",
					first.State, merged.State)
			}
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
				if _, err := db.UpdateTask(ctx, task.ID, store.Merging, func(t *store.Task) error {
					t.State = store.Merged
					return nil
				}); err != nil {
					return err
				}
				close(mergeDone)
				return nil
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

	// The dispatch session claims the oldest coding task and holds the sole slot.
	awaitStart(codingStarted, 1)

	// The review passed: freeze the reviewed HEAD, open the merge approval and
	// run the real approve_merge action, which parks #3 in the merge queue.
	const reviewedSHA = "reviewed-head-sha"
	if _, err := db.UpdateTask(ctx, thirdID, store.Queued, func(t *store.Task) error {
		t.State = store.ReadyToMerge
		t.ReviewedSHA = reviewedSHA
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetAttention(ctx, thirdID, store.ReadyToMerge, store.ReadyToMerge,
		hitl.KindReadyToMerge, "审查已通过，请确认是否合并。"); err != nil {
		t.Fatal(err)
	}
	var approved store.Task
	if err := db.Change(ctx, func(tx *store.Tx) error {
		var err error
		approved, err = hitl.Apply(ctx, tx, thirdID, "approve_merge", hitl.ChannelControlAPI, nil)
		return err
	}); err != nil || approved.State != store.Queued || approved.ResumeState != store.Merging ||
		approved.ApprovedSHA != reviewedSHA {
		t.Fatalf("approve_merge did not queue the merge hand-off: %+v err=%v", approved, err)
	}

	// The parked merge must wait: the running coding session holds the sole
	// slot, so the dispatch loop cannot admit the merge hand-off yet.
	select {
	case task := <-mergeStarted:
		t.Fatalf("merge started while coding held the sole slot: %+v", task)
	case <-time.After(200 * time.Millisecond):
	}
	if active, err := db.ActiveCount(ctx); err != nil || active != 1 {
		t.Fatalf("coding session must hold the only slot: count=%d err=%v", active, err)
	}

	// Releasing the coding session frees the slot; the parked merge is then
	// admitted with priority over the queued coding task #2.
	close(releaseCoding)
	awaitStart(mergeStarted, 3)

	// The executing merge now holds the slot, so #2 must keep waiting (the
	// execute #2 guard fails the session if admission happens any earlier).
	if active, err := db.ActiveCount(ctx); err != nil || active != 1 {
		t.Fatalf("executing merge must hold the slot: count=%d err=%v", active, err)
	}

	// Completing the merge frees the slot and #2 is finally admitted.
	close(releaseMerge)
	select {
	case <-mergeDone:
	case <-ctx.Done():
		t.Fatalf("merge execution did not complete: %v", ctx.Err())
	}
	awaitStart(codingStarted, 2)
	cancel()
	<-dispatched
}

// TestDispatchOwnedHonorsStoreTaskHold is the dispatch-level regression for
// the Store-owned synchronized task hold: a committed detached Reviewer CI
// handoff whose verified teardown failed holds exactly its own task out of
// admission — irrespective of process liveness — while unrelated tasks stay
// claimable through DispatchOwned's ClaimReposExcluding loop. The hold may exist
// before the dispatch starts (startup rebuild after a failed restart settle)
// or appear while the dispatch runs (runtime deferral), and releasing it
// after the verified cleanup restores ordinary admission without a restart.
func TestDispatchOwnedHonorsStoreTaskHold(t *testing.T) {
	for _, tc := range []struct {
		name    string
		preHeld bool // hold recorded before the dispatch starts
	}{
		{name: "startup-rebuilt-hold", preHeld: true},
		{name: "runtime-deferred-hold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			const repo = "org/hold"
			now := time.Now().UTC()
			if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
				t.Fatal(err)
			}
			held := store.Task{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now}
			ordinary := store.Task{Repo: repo, IssueKey: repo + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now.Add(time.Second)}
			if err := db.CommitDiscovery(ctx, repo, now, []store.Task{held, ordinary}, nil); err != nil {
				t.Fatal(err)
			}
			tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo})
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range tasks {
				if task.IssueNumber == 1 {
					held = task
				}
				if task.IssueNumber == 2 {
					ordinary = task
				}
			}
			const cause = "committed detached Reviewer CI handoff cleanup deferred: fixture blocker [REDACTED]"
			if tc.preHeld {
				db.HoldTask(held.ID, cause)
			}
			executions := make(chan store.Task, 4)
			wake := make(chan struct{}, 1)
			dispatchDone := make(chan struct{})
			dispatchCtx, stopDispatch := context.WithCancel(ctx)
			// Registered after the db.Close defer, so LIFO teardown cancels
			// and joins the dispatch before the store closes.
			defer func() {
				stopDispatch()
				<-dispatchDone
			}()
			// Runtime deferral only: close(enteredRepos) announces the first
			// enabledRepos call, which then parks on the test-controlled release
			// so db.HoldTask precedes the dispatcher's first claim. Startup stays
			// ungated; the release wait selects on admission cancellation so a
			// failed handshake cannot stall the join.
			var enteredRepos chan struct{}
			var releaseClaims chan struct{}
			if !tc.preHeld {
				enteredRepos = make(chan struct{})
				releaseClaims = make(chan struct{})
			}
			var announced bool // dispatcher-local first-call guard
			enabledRepos := func(admissionCtx context.Context) ([]store.RepoAdmission, error) {
				if enteredRepos != nil && !announced {
					announced = true
					close(enteredRepos)
					select {
					case <-releaseClaims:
					case <-admissionCtx.Done():
						return nil, admissionCtx.Err()
					}
				}
				return []store.RepoAdmission{{Repo: repo}}, nil
			}
			go func() {
				defer close(dispatchDone)
				DispatchOwned(dispatchCtx, ctx, db, 2, enabledRepos,
					func(_ context.Context, claimed store.Task) error {
						select {
						case executions <- claimed:
							return nil
						case <-dispatchCtx.Done():
							return dispatchCtx.Err()
						}
					}, wake, nil, nil)
			}()
			if !tc.preHeld {
				select {
				case <-enteredRepos:
				case <-time.After(5 * time.Second):
					t.Fatal("the dispatcher never reached its first admission pass")
				}
				db.HoldTask(held.ID, cause)
				close(releaseClaims)
			}
			// Only the unrelated task is admitted; the held task is never
			// claimed even though capacity remains.
			select {
			case claimed := <-executions:
				if claimed.ID != ordinary.ID {
					t.Fatalf("task #%d admitted, want only the unrelated #%d", claimed.IssueNumber, ordinary.IssueNumber)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the unrelated task was never admitted")
			}
			select {
			case claimed := <-executions:
				t.Fatalf("the held task #%d was admitted: #%d", held.IssueNumber, claimed.IssueNumber)
			case <-time.After(300 * time.Millisecond):
			}
			// Releasing the hold after the verified cleanup restores ordinary
			// admission without a restart.
			db.ReleaseTaskHold(held.ID)
			select {
			case wake <- struct{}{}:
			default:
			}
			select {
			case claimed := <-executions:
				if claimed.ID != held.ID {
					t.Fatalf("task #%d admitted after release, want the held #%d", claimed.IssueNumber, held.IssueNumber)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the released task was never admitted")
			}
		})
	}
}

func TestDispatchFailedFinalizationReleasesSlot(t *testing.T) {
	t.Run("original claim", func(t *testing.T) { testDispatchFailedFinalizationReleasesSlot(t, false) })
	t.Run("owned push journal", func(t *testing.T) { testDispatchFailedFinalizationReleasesSlot(t, true) })
}

func testDispatchFailedFinalizationReleasesSlot(t *testing.T, journalDuringExecution bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "org/repo"
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.NeedsInput, CreatedAt: now},
		{Repo: repo, IssueKey: repo + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now.Add(time.Second)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{State: store.NeedsInput})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("fixture task: %+v (%v)", tasks, err)
	}
	id := tasks[0].ID
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(tasks[0], store.NeedsInput, "Choose a route"); err != nil {
			return err
		}
		_, err := hitl.Apply(ctx, tx, id, "reply", hitl.ChannelControlAPI, []byte(`{"text":"Use the original route"}`))
		if err != nil {
			return err
		}
		_, err = tx.Exec(`CREATE TRIGGER fail_reconcile BEFORE INSERT ON attentions
			WHEN NEW.kind='reconcile_required'
			BEGIN SELECT RAISE(ABORT, 'private stored value must stay private'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.OpenAttention(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	original, err := db.PendingActorMessages(ctx, id, store.LeadActorID(id))
	if err != nil || len(original) != 1 {
		t.Fatalf("fixture mailbox: %+v (%v)", original, err)
	}
	const pending = "push:fixture-head"
	if !journalDuringExecution {
		if _, err := db.UpdateTask(ctx, id, store.Queued, func(t *store.Task) error {
			t.PendingEffect = pending
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	logger := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(logger)

	first := make(chan store.Task, 1)
	release := make(chan error, 1)
	next := make(chan store.Task, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Dispatch(ctx, db, 1, func(context.Context) ([]string, error) { return []string{repo}, nil },
			func(ctx context.Context, task store.Task) error {
				if task.ID == id {
					first <- task
					select {
					case err := <-release:
						return err
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				next <- task
				<-ctx.Done()
				return ctx.Err()
			})
	}()
	defer func() { cancel(); <-done }()
	var claimed store.Task
	select {
	case claimed = <-first:
	case <-ctx.Done():
		t.Fatal("first task was not executed")
	}
	if err := steerFinalizationFixture(ctx, db, id); err != nil {
		t.Fatal(err)
	}
	saved, err := db.UpdateTask(ctx, id, store.Running, func(task *store.Task) error {
		task.LeadSessionID = "refreshed-session"
		if journalDuringExecution {
			task.PendingEffect = pending
		}
		return nil
	})
	if err != nil || saved.Revision <= claimed.Revision {
		t.Fatalf("same-execution writes: %+v (%v)", saved, err)
	}
	operation := "base fetch failed"
	if journalDuringExecution {
		operation = "push candidate failed"
	}
	exit := fmt.Errorf("%s: %w\nBearer fixtureSecret", operation, context.DeadlineExceeded)
	if journalDuringExecution {
		exit = store.EffectExecutionError{TaskID: id, ClaimGeneration: claimed.ExecutionGeneration,
			EffectGeneration: saved.ExecutionGeneration, Cause: exit}
	}
	release <- exit
	select {
	case second := <-next:
		if second.IssueNumber != 2 {
			t.Fatalf("wrong next claim: %+v", second)
		}
	case <-ctx.Done():
		t.Fatal("failed finalization stranded the only slot")
	}
	if count, err := db.ActiveCount(ctx); err != nil || count != 1 {
		t.Fatalf("slot count must include only the newly running task: %d (%v)", count, err)
	}
	current, err := db.Task(ctx, id)
	if err != nil || current.State != store.Running || current.Revision != saved.Revision || current.PendingEffect != pending ||
		current.LeadSessionID != saved.LeadSessionID || !reflect.DeepEqual(current.Steering, saved.Steering) {
		t.Fatalf("failed transition changed durable task: %+v (%v)", current, err)
	}
	open, err := db.OpenAttention(ctx, id)
	if err != nil || open.ID != old.ID || open.Revision != old.Revision || open.Status != "open" {
		t.Fatalf("failed transition retired the blocker: %+v (%v)", open, err)
	}
	mail, err := db.PendingActorMessages(ctx, id, store.LeadActorID(id))
	if err != nil || len(mail) != 2 || !reflect.DeepEqual(mail[:1], original) || mail[1].Kind != store.MailboxSteer {
		t.Fatalf("failed transition changed the mailbox: %+v (%v)", mail, err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var changed int
	for _, event := range events {
		if event.TaskID == id && event.Type == "attention.changed" {
			changed++
		}
	}
	if changed != 1 {
		t.Fatalf("failed transition published blocker events: %d", changed)
	}
	cancel()
	<-done
	output := logs.String()
	if !strings.Contains(output, "running stage: "+operation+": context deadline exceeded") ||
		!strings.Contains(output, "persist reconcile pause: SQLite error (code 1811)") ||
		strings.Contains(output, "private stored value") || strings.Contains(output, "fixtureSecret") ||
		strings.Contains(output, "/resume") || strings.Count(output, "\n") != 1 {
		t.Fatalf("unsafe or incomplete finalization diagnostic: %q", output)
	}
}
