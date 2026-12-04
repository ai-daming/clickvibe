package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// stageDrain installs a DrainMode callback whose mode can be flipped while
// the controller runs.
type stageDrain struct{ mode atomic.Value }

func newStageDrain(mode string) *stageDrain {
	d := &stageDrain{}
	d.mode.Store(mode)
	return d
}

func (d *stageDrain) callback(_ context.Context) (string, error) {
	mode, _ := d.mode.Load().(string)
	return mode, nil
}

func TestTaskControllerStageDrainParksIdleTask(t *testing.T) {
	drain := newStageDrain("stage")
	h := newControllerHarness(t, 0, drain.callback)
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || !exit.outcome.Parked {
		t.Fatalf("idle controller must park during stage drain: %+v (%v)", exit.outcome, exit.err)
	}
	select {
	case d := <-h.lead:
		t.Fatalf("stage drain must not start a Lead session: %+v", d)
	default:
	}
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.Queued || task.ResumeState != store.Running {
		t.Fatalf("parked task state: %+v (%v)", task, err)
	}
	actor, err := h.db.Actor(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || actor.State != store.ActorIdle {
		t.Fatalf("parked Lead actor: %+v (%v)", actor, err)
	}
}

// TestTaskControllerPersistedStageDrainBlocksBeginTurn proves the gate is
// the committed node override inside beginTurn's transaction, not the
// optional DrainMode callback: with the callback reporting no drain, a
// persisted stage drain still blocks every new turn before persistence,
// while a persisted task drain leaves turn starts unaffected.
func TestTaskControllerPersistedStageDrainBlocksBeginTurn(t *testing.T) {
	drain := newStageDrain("stage")
	h := newControllerHarness(t, 0, drain.callback)
	leadID := store.LeadActorID(h.task.ID)
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error { return tx.SetNodeDrain(store.DrainStage) }); err != nil {
		t.Fatal(err)
	}

	// The DrainMode callback stops reporting a drain; only the committed
	// node override can now gate turn starts.
	drain.mode.Store("")

	// The controller stays alive and reports no error: dispatch treats the
	// committed drain as a safe paused condition.
	time.Sleep(50 * time.Millisecond)
	select {
	case d := <-h.lead:
		t.Fatalf("persisted stage drain must not start a Lead session: %+v", d)
	default:
	}
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, leadID)
	if err != nil || len(turns) != 0 {
		t.Fatalf("no turn may be persisted under a committed stage drain: %+v (%v)", turns, err)
	}

	// Spawn is paused and the created worktree is rolled back.
	_, err = h.c.Spawn(h.ctx, WorkerSpec{Label: "drained", Prompt: "work", TargetFiles: []string{"x.txt"}})
	if err == nil || !strings.Contains(err.Error(), "draining") {
		t.Fatalf("spawn must report the committed stage drain pause: %v", err)
	}
	workers, err := h.db.Actors(h.ctx, h.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 1 || workers[0].Role != "lead" {
		t.Fatalf("spawn under committed stage drain must roll back the worker: %+v", workers)
	}

	// A persisted task drain does not block turn starts.
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		if err := tx.ClearNodeDrain(); err != nil {
			return err
		}
		return tx.SetNodeDrain(store.DrainTask)
	}); err != nil {
		t.Fatal(err)
	}
	lead := nextValue(t, h.ctx, h.lead)
	prompt := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(prompt, "Handle fixture issue") {
		t.Fatalf("task drain must not block turn starts: %s", prompt)
	}
}

func TestTaskControllerStageDrainFinishesRunningTurnThenParks(t *testing.T) {
	drain := newStageDrain("")
	h := newControllerHarness(t, 0, drain.callback)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	w1, d1 := h.startWorker(t, "first", "a.txt")

	// Drain activates while a Lead turn and a Worker turn are in flight.
	drain.mode.Store("stage")
	lead.finish(t, "waiting on the worker result")
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "extra", Prompt: "more", TargetFiles: []string{"d.txt"}}); err == nil ||
		!strings.Contains(err.Error(), "draining") {
		t.Fatalf("spawn during drain must be rejected: %v", err)
	}
	if _, err := h.c.Send(h.ctx, w1.WorkerID, "late correction", false); err == nil ||
		!strings.Contains(err.Error(), "draining") {
		t.Fatalf("send during drain must be rejected: %v", err)
	}
	if status, err := h.c.Status(h.ctx, w1.WorkerID); err != nil || status.WorkerID != w1.WorkerID {
		t.Fatalf("status must still work during drain: %+v (%v)", status, err)
	}
	if _, err := h.c.List(h.ctx); err != nil {
		t.Fatalf("list must still work during drain: %v", err)
	}

	// The running turn completes naturally; its result stays in the Lead
	// mailbox and the idle sessions close only once everything is quiet.
	d1.finish(t, "draining work completed")
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || !exit.outcome.Parked {
		t.Fatalf("drain park after quiet boundary: %+v (%v)", exit.outcome, exit.err)
	}
	pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || len(pending) != 1 || pending[0].Kind != "worker_finished" {
		t.Fatalf("worker result mailbox must be retained: %+v (%v)", pending, err)
	}
	actor, err := h.db.Actor(h.ctx, h.task.ID, w1.WorkerID)
	if err != nil || actor.State != store.ActorIdle || !actor.ClosedAt.IsZero() {
		t.Fatalf("worker actor must stay open across a park: %+v (%v)", actor, err)
	}
	if _, err := os.Stat(w1.WorktreePath); err != nil {
		t.Fatalf("worker worktree must be retained across a park: %v", err)
	}
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.Queued || task.ResumeState != store.Running {
		t.Fatalf("parked task state: %+v (%v)", task, err)
	}
	awaitClosed(t, d1)
	awaitClosed(t, lead)
}

func awaitClosed(t *testing.T, d *mockSession) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		d.mu.Lock()
		closed := d.closed
		d.mu.Unlock()
		if closed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle session must be closed cleanly via suspend at the park boundary")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTaskControllerTaskDrainClosesIdleSessionsAtNeedsInput(t *testing.T) {
	drain := newStageDrain("task")
	h := newControllerHarness(t, 0, drain.callback)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, d1 := h.startWorker(t, "first", "a.txt")
	lead.finish(t, `{"status":"needs_input","question":"Which option?"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)

	// The executing Worker keeps its session until its turn finishes.
	time.Sleep(60 * time.Millisecond)
	d1.mu.Lock()
	closed := d1.closed
	d1.mu.Unlock()
	if closed {
		t.Fatalf("a running Worker session must not close before its turn finishes")
	}
	d1.finish(t, "finished while waiting")
	// Either drain mode parks at NeedsInput once the current turns finish:
	// the controller returns, releasing its scheduler slot.
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || !exit.outcome.Parked {
		t.Fatalf("task drain must park a task waiting at NeedsInput: %+v (%v)", exit.outcome, exit.err)
	}
	awaitClosed(t, d1)
	awaitClosed(t, lead)
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.NeedsInput {
		t.Fatalf("task drain must keep the true waiting state: %+v (%v)", task, err)
	}
	attention, err := h.db.OpenAttention(h.ctx, h.task.ID)
	if err != nil || attention.Kind != "needs_input" {
		t.Fatalf("waiting attention must be preserved: %+v (%v)", attention, err)
	}

	// A human reply queues in the preserved mailbox for the next dispatch.
	h.apply(t, "reply", "Choose the blue option")
	pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, 0, len(pending))
	for _, msg := range pending {
		kinds = append(kinds, msg.Kind)
	}
	if !slices.Contains(kinds, "human_reply") {
		t.Fatalf("human reply must queue for later dispatch: %+v", pending)
	}
	for _, msg := range pending {
		if msg.Kind == "human_reply" && !strings.Contains(string(msg.Payload), "Choose the blue option") {
			t.Fatalf("queued reply lost its payload: %+v", msg)
		}
	}
}

func TestEngineStageDrainParksAtPhaseBoundary(t *testing.T) {
	f := newStrictFixture(t, "auto")
	ctx := f.ctx
	// Stage drain activates only once the Lead verdict was delivered and
	// finalization moved the task out of running, so the boundary park
	// happens between the Lead and Review phases.
	f.engine.DrainMode = func(_ context.Context) (string, error) {
		task, err := f.db.Task(ctx, f.taskID)
		if err != nil {
			return "", err
		}
		if task.State != store.Running {
			return "stage", nil
		}
		return "", nil
	}
	limits := []string{f.repo.Repo}
	task, found, err := f.db.Claim(ctx, 1, limits)
	if err != nil || !found {
		t.Fatalf("claim: %v %v", found, err)
	}
	f.taskID = task.ID
	if err := f.engine.Run(ctx, task); err != nil {
		t.Fatalf("engine run: %v", err)
	}
	current, err := f.db.Task(ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if f.host.published != 1 || current.PRBody == "" {
		t.Fatalf("persisted verdict must finalize normally before parking: published=%d body=%q", f.host.published, current.PRBody)
	}
	if current.State != store.Queued || current.ResumeState != store.Reviewing {
		t.Fatalf("parked boundary state: %+v", current)
	}
	if f.reviews != 0 {
		t.Fatalf("reviewer must not run before the parked task is reclaimed: %d", f.reviews)
	}

	// Undrain: the reclaimed task resumes into review without re-running
	// the Lead verdict, and completes the merge.
	f.engine.DrainMode = nil
	final := f.dispatch()
	if final.State != store.Merged {
		t.Fatalf("resumed task must complete: %+v", final)
	}
	if f.reviews != 1 || f.host.published != 1 {
		t.Fatalf("resume must not duplicate work: reviews=%d published=%d", f.reviews, f.host.published)
	}
}

func TestEngineTaskDrainRunsToCompletion(t *testing.T) {
	f := newStrictFixture(t, "auto")
	f.engine.DrainMode = func(context.Context) (string, error) { return "task", nil }
	final := f.dispatch()
	if final.State != store.Merged {
		t.Fatalf("task drain must keep driving the task to a terminal state: %+v", final)
	}
	if f.reviews != 1 {
		t.Fatalf("task drain must not skip the review phase: %d", f.reviews)
	}
}

func TestWaitForChecksYieldsOnStageDrain(t *testing.T) {
	ctx := t.Context()
	pr := merge.PullRequest{Number: 17, URL: "https://example.test/pull/17", State: "open",
		HeadBranch: "issue-1", BaseBranch: "main", HeadSHA: "head-1", BaseSHA: "base-1",
		ChecksPending: true, ChecksGreen: false}
	repo := config.Repo{Repo: "fixture/ci", BaseBranch: "main"}
	task := store.Task{ID: "t-ci", PRNumber: 17, Branch: "issue-1", State: store.Reviewing}
	var polls atomic.Int64
	host := &ciPollHost{GitHub: nil, polls: &polls, pr: pr, drainAfter: 3}
	engine := &Engine{
		GitHub:         host,
		CIPollInterval: time.Millisecond, CIWaitLimit: 5 * time.Second,
		DrainMode: host.drain,
	}
	_, err := engine.waitForChecks(ctx, &task, repo, Workspace{}, pr, "head-1", "base-1", true)
	if !errors.Is(err, errDrainYield) {
		t.Fatalf("CI wait must yield at a safe iteration boundary during stage drain: %v", err)
	}
	if polls.Load() < 2 {
		t.Fatalf("yield must happen at an iteration boundary, not immediately: polls=%d", polls.Load())
	}
}

// ciPollHost serves a PR whose required checks stay pending until the drain
// callback flips to stage mode.
type ciPollHost struct {
	GitHub
	polls      *atomic.Int64
	pr         merge.PullRequest
	drainAfter int64
}

func (h *ciPollHost) drain(context.Context) (string, error) {
	if h.polls.Load() >= h.drainAfter {
		return "stage", nil
	}
	return "", nil
}

func (h *ciPollHost) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.GetPR(ctx, repo, number)
}

func (h *ciPollHost) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	h.polls.Add(1)
	return h.pr, nil
}

func TestParkQueuedPreservesActiveReviewState(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	const repo = "fixture/park"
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
		t.Fatalf("claim: %v %t", err, ok)
	}
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.State = store.Reviewing
		task.ReviewReport = "## Review\napprove"
		task.ReviewedSHA, task.ReviewedBaseSHA = "head-1", "base-1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: db}
	fresh, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.parkQueued(ctx, &fresh); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.Queued || current.ResumeState != store.Reviewing ||
		current.ReviewReport == "" || current.ReviewedSHA != "head-1" {
		t.Fatalf("park must preserve resume and review state: %+v", current)
	}

	// A durable approved verdict survives the park untouched, so the
	// review entry bypass never re-runs the reviewer.
	fresh2, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh2.ReviewedSHA != "head-1" || fresh2.ReviewReport == "" {
		t.Fatalf("durable approved verdict must survive the park: %+v", fresh2)
	}
}
