package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type mockSession struct {
	mu         sync.Mutex
	running    bool
	closed     bool
	events     chan SessionEvent
	initial    chan string
	steers     chan string
	aborts     chan struct{}
	starts     chan SessionConfig
	exited     chan struct{}
	rejected   chan struct{}
	blockSteer bool
	startErr   error
}

func newMockSession() *mockSession {
	return &mockSession{
		events: make(chan SessionEvent, 32), initial: make(chan string, 16),
		steers: make(chan string, 16), aborts: make(chan struct{}, 8),
		starts: make(chan SessionConfig, 4), exited: make(chan struct{}), rejected: make(chan struct{}, 8),
	}
}

func (d *mockSession) Start(_ context.Context, config SessionConfig) error {
	d.starts <- config
	return nil
}
func (d *mockSession) Send(_ context.Context, prompt string, _ SendMode) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running || d.closed {
		return errors.New("turn started over a running or closed session")
	}
	if d.startErr != nil {
		return d.startErr
	}
	d.running = true
	d.events <- SessionEvent{Kind: SessionTurnStarted}
	d.initial <- prompt
	return nil
}
func (d *mockSession) SendRunning(_ context.Context, prompt string, _ SendMode) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running {
		return ErrSessionIdle
	}
	if d.blockSteer {
		d.rejected <- struct{}{}
		return ErrSteerUnsupported
	}
	d.steers <- prompt
	return nil
}
func (d *mockSession) Abort(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running {
		return ErrSessionIdle
	}
	d.running = false
	d.aborts <- struct{}{}
	d.events <- SessionEvent{Kind: SessionTurnFinished, Aborted: true}
	return nil
}
func (d *mockSession) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.closed {
		d.closed = true
		close(d.events)
		close(d.exited)
	}
	return nil
}
func (d *mockSession) Events() <-chan SessionEvent { return d.events }
func (d *mockSession) SessionID() string           { return "mock-thread" }
func (d *mockSession) ProcessInfo() (int, string)  { return 0, "" }

func (d *mockSession) finish(t *testing.T, text string) {
	// finish simulates submitting a real Lead decision and settling it; plain text messages must use settle.
	d.settle(t, SessionEvent{Text: text, leadSubmission: text, Usage: Usage{In: 12, Out: 3}})
}

// fail settles the active turn with streamed partial text and a terminal
// error, mirroring stdioDriver.finish which reports both for failed turns.
func (d *mockSession) fail(t *testing.T, text string, err error) {
	d.settle(t, SessionEvent{Text: text, Err: err, Usage: Usage{In: 12, Out: 3}})
}

func (d *mockSession) settle(t *testing.T, event SessionEvent) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running || d.closed {
		t.Fatalf("cannot settle a session without an active turn")
	}
	d.running = false
	event.Kind = SessionTurnFinished
	d.events <- event
}

type controllerHarness struct {
	ctx    context.Context
	db     *store.Store
	task   store.Task
	c      *TaskController
	lead   chan *mockSession
	worker chan *mockSession
	exit   chan controllerExit

	// Only the mock finalizer sees these edits, never the dispatcher.
	reportedChanges sync.Map // Worker actor ID -> changed path
	// runStarted reports that this fixture started the controller Run loop,
	// so cleanup joins it via c.done before closing the store. A detached
	// fixture never starts Run and must not wait on the never-closed done.
	runStarted bool
}

type controllerExit struct {
	outcome ControllerResult
	err     error
}

func newControllerHarness(t *testing.T, idle time.Duration, reclaim ...any) *controllerHarness {
	return newControllerHarnessWithReview(t, idle, "", 0, reclaim...)
}

func newControllerHarnessWithReview(t *testing.T, idle time.Duration, reviewReport string, maxWorkers int, reclaim ...any) *controllerHarness {
	t.Helper()
	return newControllerHarnessWithTimeout(t, 8*time.Second, idle, reviewReport, maxWorkers, reclaim...)
}

func newControllerHarnessWithTimeout(t *testing.T, timeout, idle time.Duration, reviewReport string, maxWorkers int, reclaim ...any) *controllerHarness {
	t.Helper()
	h := newControllerHarnessFixture(t, timeout, idle, reviewReport, maxWorkers, reclaim...)
	h.runStarted = true
	go func() { result, err := h.c.Run(h.ctx); h.exit <- controllerExit{result, err} }()
	return h
}

// newDetachedControllerHarness builds the same controller fixture without
// starting the controller Run loop, for tests that call the controller's
// unexported methods directly (wake and handoff rendering, run artifact
// pages). Those methods read goroutine-owned controller state (ctx, task),
// and the controller is owned by whichever goroutine drives it: with Run not
// started, the test goroutine is that owner, so a direct call cannot race a
// live controller loop writing ctx or task. The context is installed
// synchronously before the harness is returned, so no readiness polling is
// needed. No actor is seeded and no session starts; the Run-loop options
// passed via reclaim only preset configuration fields.
func newDetachedControllerHarness(t *testing.T, idle time.Duration, reclaim ...any) *controllerHarness {
	t.Helper()
	h := newControllerHarnessFixture(t, 8*time.Second, idle, "", 0, reclaim...)
	h.c.ctx = h.ctx
	return h
}

func newControllerHarnessFixture(t *testing.T, timeout, idle time.Duration, reviewReport string, maxWorkers int, reclaim ...any) *controllerHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	h := &controllerHarness{ctx: ctx, db: db, lead: make(chan *mockSession, 8), worker: make(chan *mockSession, 8), exit: make(chan controllerExit, 1)}
	t.Cleanup(func() {
		cancel()
		if h.runStarted {
			<-h.c.done
		}
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	repo := config.Repo{
		Repo: "test/actors", MaxWorkersPerTask: maxWorkers,
		Roles: config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}},
	}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
		Repo: repo.Repo, IssueKey: repo.Repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if reviewReport != "" {
		task, err = db.UpdateTask(ctx, task.ID, task.State, func(current *store.Task) error {
			current.ReviewReport = reviewReport
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	h.task = task
	prompt := "Handle fixture issue"
	if reviewReport != "" {
		issue := discovery.Issue{Repo: repo.Repo, Number: 1, Title: "Fixture", Body: "Fix it.", State: "open"}
		prompt = leadPrompt(repo, issue, "lead-base", task.Steering, task.ReplyText, reviewReport)
	}
	h.c = NewTaskController(ControllerConfig{
		Task: task, Store: db, Repo: repo, LeadPrompt: prompt,
		LeadSessionDir: filepath.Join(root, "lead-sessions"), Workspace: Workspace{Dir: root, BaseSHA: "lead-base"},
		NeedsInput: func(tx *store.Tx, verdict leadResult) error { return leadNeedsInput(tx, task.ID, verdict) },
		NewDriver: func(role config.Role) (SessionDriver, error) {
			d := newMockSession()
			if role.Backend == repo.Roles.Lead.Backend {
				h.lead <- d
			} else {
				h.worker <- d
			}
			return d, nil
		},
		CreateWorker: func(_ context.Context, id string) (Workspace, error) {
			dir := filepath.Join(root, id)
			return Workspace{Dir: dir, BaseSHA: "frozen-base"}, os.Mkdir(dir, 0700)
		},
		RemoveWorker: func(_ context.Context, actor store.Actor) error { return os.Remove(actor.WorktreePath) },
		WorkerChanges: func(_ context.Context, actor store.Actor, success bool) ([]string, error) {
			if path, ok := h.reportedChanges.Load(actor.ID); success && ok {
				return []string{path.(string)}, nil
			}
			return nil, nil
		},
	})
	h.c.workerIdleLimit = idle
	for _, extra := range reclaim {
		switch v := extra.(type) {
		case time.Duration:
			h.c.idleReclaimLimit = v
		case func(context.Context, store.Actor, bool) ([]string, error):
			h.c.config.WorkerChanges = v
		case func(context.Context) (string, error):
			h.c.config.DrainMode = v
		case func(*controllerHarness):
			v(h)
		}
	}
	return h
}

func nextValue[T any](t *testing.T, ctx context.Context, stream <-chan T) T {
	t.Helper()
	select {
	case value := <-stream:
		return value
	case <-ctx.Done():
		t.Fatalf("timed out waiting for actor update: %v", ctx.Err())
		var zero T
		return zero
	}
}

func (h *controllerHarness) startWorker(t *testing.T, label, path string) (WorkerStatus, *mockSession) {
	t.Helper()
	status, err := h.c.Spawn(h.ctx, WorkerSpec{Label: label, Prompt: "implement " + label})
	if err != nil || status.State != store.ActorRunning || status.BaseSHA != "frozen-base" {
		t.Fatalf("spawned %+v: %v", status, err)
	}
	h.reportedChanges.Store(status.WorkerID, path)
	driver := nextValue(t, h.ctx, h.worker)
	nextValue(t, h.ctx, driver.initial)
	return status, driver
}

func (h *controllerHarness) awaitActor(t *testing.T, id, state string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		actor, err := h.db.Actor(h.ctx, h.task.ID, id)
		if err == nil && actor.State == state {
			return
		}
		nextValue(t, h.ctx, ticker.C)
	}
}

func (h *controllerHarness) awaitLeadMailboxEmpty(t *testing.T) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
		if err == nil && len(pending) == 0 {
			return
		}
		nextValue(t, h.ctx, ticker.C)
	}
}

func (h *controllerHarness) lastTurn(t *testing.T, actorID string) store.ActorTurn {
	t.Helper()
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, actorID)
	if err != nil || len(turns) == 0 {
		t.Fatalf("actor turns for %s: %+v (%v)", actorID, turns, err)
	}
	return turns[len(turns)-1]
}

// runFinishedSummary returns the result_summary and status of the run.finished
// event persisted for the given run ID.
func (h *controllerHarness) runFinishedSummary(t *testing.T, runID int64) (string, string) {
	t.Helper()
	events, _, _, err := h.db.Events(h.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != "run.finished" || event.RunID == nil || *event.RunID != runID {
			continue
		}
		var payload struct {
			Status        string `json:"status"`
			ResultSummary string `json:"result_summary"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("decode run.finished payload for run %d: %v", runID, err)
		}
		return payload.ResultSummary, payload.Status
	}
	t.Fatalf("no run.finished event for run %d among %d events", runID, len(events))
	return "", ""
}

// pendingLeadPayload returns the mailbox payload of the Lead's pending message
// of the given kind. Callers must keep the Lead from consuming its mailbox
// (blockSteer) so the message is still pending when this runs.
func (h *controllerHarness) pendingLeadPayload(t *testing.T, kind string) json.RawMessage {
	t.Helper()
	pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range pending {
		if message.Kind == kind {
			return message.Payload
		}
	}
	t.Fatalf("no pending %s message for the Lead: %+v", kind, pending)
	return nil
}

func (h *controllerHarness) apply(t *testing.T, action, text string) {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"text": text})
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(h.ctx, tx, h.task.ID, action, hitl.ChannelControlAPI, data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTaskControllerWakesOnAnyWorkerAndSteers(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	w1, d1 := h.startWorker(t, "first", "a.txt")
	w2, d2 := h.startWorker(t, "second", "b.txt")
	w3, d3 := h.startWorker(t, "third", "c.txt")

	lead.finish(t, "The Worker turns are in flight.")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	select {
	case prompt := <-lead.initial:
		t.Fatalf("Lead ran before an event: %s", prompt)
	case <-time.After(25 * time.Millisecond):
	}
	d1.finish(t, "first finished")
	wake := nextValue(t, h.ctx, lead.initial)
	for _, val := range []string{"worker_finished", "first finished", w1.WorkerID, w2.WorkerID, w3.WorkerID, "running", "a.txt", "\"tokens_in\":12"} {
		if !strings.Contains(wake, val) {
			t.Fatalf("worker result missing %q: %s", val, wake)
		}
	}

	status, err := h.c.Send(h.ctx, w2.WorkerID, "live correction", false)
	if err != nil || status.Delivery != "steered" || nextValue(t, h.ctx, d2.steers) != "live correction" {
		t.Fatalf("live steer: %+v %v", status, err)
	}
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()
	status, err = h.c.Send(h.ctx, w2.WorkerID, "replace current turn", true)
	if err != nil || status.Delivery != "interrupted" || status.State != store.ActorRunning {
		t.Fatalf("interrupt: %+v %v", status, err)
	}
	nextValue(t, h.ctx, d2.aborts)
	if msg := nextValue(t, h.ctx, d2.initial); msg != "replace current turn" {
		t.Fatalf("interrupt changed worker session or prompt: %s", msg)
	}

	pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || len(pending) != 0 {
		t.Fatalf("successful interrupt sent a stale failure to the Lead: %+v (%v)", pending, err)
	}
	lead.mu.Lock()
	lead.blockSteer = false
	lead.mu.Unlock()

	// The native turn is idle while the daemon is still waiting for its
	// terminal event. The strict running steer must queue, not start an
	// unrecorded turn or drop the input.
	d2.mu.Lock()
	d2.running = false
	d2.mu.Unlock()
	status, err = h.c.Send(h.ctx, w2.WorkerID, "after completion race", false)
	if err != nil || status.Delivery != "queued" {
		t.Fatalf("completion race: %+v %v", status, err)
	}
	d2.events <- SessionEvent{Kind: SessionTurnFinished, Text: "previous turn finished"}
	if msg := nextValue(t, h.ctx, d2.initial); msg != "after completion race" {
		t.Fatalf("queued input was lost: %s", msg)
	}

	lead.finish(t, `{"status":"done","summary":"Too early"}`)
	if next := nextValue(t, h.ctx, lead.initial); !strings.Contains(next, "running_workers") || !strings.Contains(next, w3.WorkerID) {
		t.Fatalf("premature completion wasn't rejected: %s", next)
	}
	d2.finish(t, "second complete")
	d3.finish(t, "third complete")
	h.awaitActor(t, w2.WorkerID, store.ActorIdle)
	h.awaitActor(t, w3.WorkerID, store.ActorIdle)
	h.awaitLeadMailboxEmpty(t)
	lead.finish(t, `{"status":"done","summary":"All workers integrated"}`)
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("completion: %+v", exit)
	}
	h.awaitActor(t, w1.WorkerID, store.ActorClosed)
	for _, worker := range []WorkerStatus{w1, w2, w3} {
		if _, err := os.Stat(worker.WorktreePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worker worktree retained: %s: %v", worker.WorktreePath, err)
		}
	}
	w2Turns, err := h.db.ActorTurns(h.ctx, h.task.ID, w2.WorkerID)
	if err != nil || len(w2Turns) != 3 || w2Turns[0].Status != store.TurnAborted {
		t.Fatalf("worker turn history: %+v %v", w2Turns, err)
	}
}

func TestTaskControllerQueuesWhileWaitingForHuman(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	w1, d1 := h.startWorker(t, "first", "a")
	w2, d2 := h.startWorker(t, "second", "b")
	lead.finish(t, `{"status":"needs_input","question":"Which option?"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.NeedsInput {
		t.Fatalf("task needs-input state: %+v %v", task, err)
	}
	d1.finish(t, "first kept running")
	h.awaitActor(t, w1.WorkerID, store.ActorIdle)
	select {
	case input := <-lead.initial:
		t.Fatalf("lead woke while awaiting human: %s", input)
	case <-time.After(25 * time.Millisecond):
	}
	// A running worker holds admission, so the human action can immediately
	// return the task to Running and wake this existing controller.
	h.apply(t, "reply", "Choose the blue option")
	prompt := nextValue(t, h.ctx, lead.initial)
	if !strings.HasPrefix(prompt, leadReplyRecap) || !strings.Contains(prompt, "first kept running") ||
		!strings.Contains(prompt, "Choose the blue option") {
		t.Fatalf("worker event and human reply were not coalesced: %s", prompt)
	}
	d2.finish(t, "second independent result")
	h.awaitActor(t, w2.WorkerID, store.ActorIdle)
	if prompt := nextValue(t, h.ctx, lead.steers); strings.Contains(prompt, leadReplyRecap) {
		t.Fatalf("worker continuation repeated the recap: %s", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	lead.finish(t, `{"status":"done","summary":"Handled human reply"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("completion: %+v", exit)
	}
}

func TestTaskControllerWatchdogAndCancellation(t *testing.T) {
	h := newControllerHarness(t, 100*time.Millisecond)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	w1, d1 := h.startWorker(t, "stalled", "a")
	lead.finish(t, "waiting")
	nextValue(t, h.ctx, d1.aborts)
	prompt := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(prompt, "worker_stalled") || !strings.Contains(prompt, w1.WorkerID) {
		t.Fatalf("watchdog was not reported: %s", prompt)
	}
	h.apply(t, "cancel", "")
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("task not cancelled: %+v", exit)
	}
	h.awaitActor(t, w1.WorkerID, store.ActorClosed)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorClosed)
}

func TestTaskControllerHandlesManyWorkerTurns(t *testing.T) {
	// 64 sequential turns can exceed the default 8s fixture timeout
	// under race builds and CPU contention, so give this test a 60s budget.
	h := newControllerHarnessWithTimeout(t, 60*time.Second, 0, "", 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, driver := h.startWorker(t, "repeated assignments", "a")
	const assignments = 64
	for i := range assignments {
		if i > 0 {
			if status, err := h.c.Send(h.ctx, worker.WorkerID, "Continue the next assignment", false); err != nil || status.State != store.ActorRunning {
				t.Fatalf("could not start assignment %d: %+v (%v)", i+1, status, err)
			}
			nextValue(t, h.ctx, driver.initial)
		}
		result := fmt.Sprintf("Assignment %d completed", i+1)
		driver.finish(t, result)
		waitCtx, cancel := context.WithTimeout(h.ctx, 8*time.Second)
		select {
		case message := <-lead.steers:
			cancel()
			if !strings.Contains(message, result) {
				t.Fatalf("Lead did not receive assignment %d: %s", i+1, message)
			}
		case <-waitCtx.Done():
			err := waitCtx.Err()
			cancel()
			t.Fatalf("Lead did not receive assignment %d: %v", i+1, err)
		}
	}
	h.awaitLeadMailboxEmpty(t)
	lead.finish(t, `{"status":"done","summary":"All assignments integrated"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("completion: %+v", exit)
	}
	if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID); err != nil || len(turns) != assignments {
		t.Fatalf("recorded %d worker turns, want %d (%v)", len(turns), assignments, err)
	}
}

func TestTaskControllerDeliversLastWorkerBeforeAcceptingDone(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()
	worker, d := h.startWorker(t, "last", "artifact.txt")
	d.finish(t, "ready for Lead integration")
	nextValue(t, h.ctx, lead.rejected)
	lead.finish(t, `{"status":"done","summary":"Raced last Worker"}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "ready for Lead integration") {
		t.Fatalf("undelivered Worker result was lost: %s", prompt)
	}
	if _, err := os.Stat(worker.WorktreePath); err != nil {
		t.Fatalf("Worker worktree was removed before lead integration: %v", err)
	}
	lead.finish(t, `{"status":"done","summary":"Integrated last Worker"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Summary != "Integrated last Worker" {
		t.Fatalf("completion: %+v", exit)
	}
}

func TestTaskControllerReclaimsAndResumesIdleSession(t *testing.T) {
	h := newControllerHarness(t, 0, 60*time.Millisecond)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, initial := h.startWorker(t, "resumable", "b")
	if model := sessionModel(nextValue(t, h.ctx, initial.starts)); model != "" {
		t.Fatalf("backend-default worker start carried a model override: %q", model)
	}
	initial.settle(t, SessionEvent{Text: "first turn", Usage: Usage{In: 12, Out: 3}, Model: "reported-worker-model", PiModelRef: "fixture/reported-worker-model"})
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)
	nextValue(t, h.ctx, initial.exited)

	status, err := h.c.Send(h.ctx, worker.WorkerID, "new assignment", false)
	if err != nil || status.Delivery != "resumed" || status.BaseSHA != worker.BaseSHA {
		t.Fatalf("worker resume: %+v, %v", status, err)
	}
	resumed := nextValue(t, h.ctx, h.worker)
	cfg := nextValue(t, h.ctx, resumed.starts)
	if !cfg.Resume || cfg.WorkDir != worker.WorktreePath || cfg.SessionID != "mock-thread" {
		t.Fatalf("reclaimed actor did not reopen its original session/worktree: %+v", cfg)
	}
	if model := sessionModel(cfg); model != "fixture/reported-worker-model" {
		t.Fatalf("resumed start did not reuse the first turn's reported model: %q", model)
	}
	if prompt := nextValue(t, h.ctx, resumed.initial); prompt != "new assignment" {
		t.Fatalf("lost resumed prompt: %s", prompt)
	}
	h.apply(t, "cancel", "")
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
}

func TestPiActorModelResumeArguments(t *testing.T) {
	h := newControllerHarness(t, 0)
	cfg := ControllerConfig{Task: h.task, Store: h.db, Repo: config.Repo{
		Repo:  "test/actors",
		Roles: config.Roles{Worker: config.Role{Backend: "pi", Model: "default"}},
	}}
	for _, tc := range []struct {
		name, stored, providerField, reported, wantStored, wantFlag string
	}{
		{"first provider", "", `"provider":"fixture-one",`, "shared-model", "fixture-one/shared-model", "fixture-one/shared-model"},
		{"second provider", "default", `"provider":"fixture-two",`, "shared-model", "fixture-two/shared-model", "fixture-two/shared-model"},
		{"missing provider", "default", "", "shared-model", "default", ""},
		{"literal default", "default", `"provider":"fixture-two",`, "default", "default", ""},
		{"legacy explicit bare", "legacy-model", `"provider":"fixture-two",`, "shared-model", "legacy-model", "legacy-model"},
		{"explicit qualified", "fixture-one/explicit-model", `"provider":"fixture-two",`, "shared-model", "fixture-one/explicit-model", "fixture-one/explicit-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			const sessionID = "c194bb29-a6f5-4e73-9b3c-82a908335717"
			sessionPath := filepath.Join(dir, "fixture_"+sessionID+".jsonl")
			header := fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q}`, sessionID, dir)
			if err := os.WriteFile(sessionPath, []byte(header+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			actor := store.Actor{ID: tc.name, TaskID: h.task.ID, Role: "worker", Backend: "pi", Model: tc.stored,
				SessionID: sessionID, SessionDir: dir, WorktreePath: dir}
			turn := store.ActorTurn{TaskID: actor.TaskID, ActorID: actor.ID, TriggerKind: "initial"}
			if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
				if err := tx.CreateActor(&actor); err != nil {
					return err
				}
				return tx.StartActorTurn(&turn, nil)
			}); err != nil {
				t.Fatal(err)
			}

			driver := NewSessionDriver("").(*stdioDriver)
			driver.turn, driver.proto, driver.session = &driverTurn{done: make(chan struct{})}, piProtocol{}, sessionID
			line := fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant",%s"model":%q}}`, tc.providerField, tc.reported)
			driver.onLine([]byte(line))
			driver.onLine([]byte(`{"type":"agent_settled"}`))
			events := snapshotEvents(driver)
			finished := events[len(events)-1]
			if finished.Kind != SessionTurnFinished || finished.SessionID != sessionID {
				t.Fatalf("Pi terminal event = %+v", finished)
			}
			controller := NewTaskController(cfg)
			if err := controller.finishTurn(h.ctx, &controllerActor{actor: actor, turn: &turn}, finished, store.ActorIdle, "worker_finished", nil); err != nil {
				t.Fatal(err)
			}
			projected, err := h.db.Run(h.ctx, actor.TaskID, turn.ID)
			if err != nil || projected.Model != tc.wantStored || projected.SessionID != sessionID {
				t.Fatalf("projected model and session = %q, %q (%v)", projected.Model, projected.SessionID, err)
			}

			persisted, err := h.db.Actor(h.ctx, actor.TaskID, actor.ID)
			if err != nil || persisted.Model != tc.wantStored || persisted.SessionID != sessionID {
				t.Fatalf("persisted model and session = %q, %q (%v)", persisted.Model, persisted.SessionID, err)
			}
			recreated := NewTaskController(cfg)
			args, err := piArgs(recreated.sessionConfig(&controllerActor{actor: persisted}))
			if err != nil {
				t.Fatal(err)
			}
			wantSuffix := []string{"--session", sessionPath}
			if tc.wantFlag != "" {
				wantSuffix = append([]string{"--model", tc.wantFlag}, wantSuffix...)
			}
			// The fixed RPC options precede the model and session selection.
			if !slices.Equal(args[5:], wantSuffix) {
				t.Fatalf("resume args = %v, want model/session args %v", args, wantSuffix)
			}
		})
	}
}

func TestTaskControllerEscalatesAfterThreeTurnsWithoutProgress(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, "No verdict")
	for range 2 {
		if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "system_nudge") {
			t.Fatalf("idle task didn't get a nudge: %s", prompt)
		}
		lead.finish(t, "Still no verdict")
	}
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err == nil || !strings.Contains(exit.err.Error(), "three turns") {
		t.Fatalf("lack of progress did not stop the controller: %+v", exit)
	}
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || len(turns) != 3 || turns[2].TriggerKind != "system_nudge" {
		t.Fatalf("unexpected retry history: %+v %v", turns, err)
	}
}

func TestTaskControllerReportsFailedReplacementOnly(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, driver := h.startWorker(t, "worker", "a")
	driver.mu.Lock()
	driver.startErr = errors.New("backend rejected replacement")
	driver.mu.Unlock()
	if _, err := h.c.Send(h.ctx, worker.WorkerID, "restart with changes", true); err != nil {
		t.Fatal(err)
	}
	event := nextValue(t, h.ctx, lead.steers)
	if !strings.Contains(event, "worker_failed") || !strings.Contains(event, "backend rejected replacement") ||
		strings.Contains(event, "worker turn interrupted by steering") {
		t.Fatalf("wrong replacement event: %s", event)
	}
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID)
	if err != nil || len(turns) != 2 || turns[0].Status != store.TurnAborted || turns[1].Status != store.TurnFailed {
		t.Fatalf("replacement turn history: %+v (%v)", turns, err)
	}
}

func TestTaskControllerReleasesSlotAfterLastWorkerWhileWaitingForHuman(t *testing.T) {
	h := newControllerHarness(t, 0, func(h *controllerHarness) {
		h.c.config.Answer = func(tx *store.Tx, verdict leadResult) error {
			return (&Engine{}).routeLeadAnswer(tx, h.task, verdict)
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, driver := h.startWorker(t, "worker", "a")
	lead.finish(t, `{"status":"needs_input","question":"Which option?"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	attention, err := h.db.OpenAttention(h.ctx, h.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if slots, err := h.db.ActiveCount(h.ctx); err != nil || slots != 1 {
		t.Fatalf("live Worker must hold the slot while Lead waits: %d (%v)", slots, err)
	}
	h.apply(t, "reply", "Explain the current result")
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "Explain the current result") {
		t.Fatalf("retained reply did not reach the Lead: %s", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	lead.finish(t, `{"status":"answer","summary":"The result is ready for your decision"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	waiting, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || waiting.State != store.NeedsInput || waiting.ExecutionGeneration != h.task.ExecutionGeneration {
		t.Fatalf("answer did not restore the same execution's wait: %+v (%v)", waiting, err)
	}
	driver.finish(t, "completed while waiting")
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)
	if slots, err := h.db.ActiveCount(h.ctx); err != nil || slots != 0 {
		t.Fatalf("last Worker did not release the slot: %d (%v)", slots, err)
	}
	got, err := h.db.OpenAttention(h.ctx, h.task.ID)
	if err != nil || got.ID != attention.ID || got.Revision != attention.Revision || got.Prompt != attention.Prompt {
		t.Fatalf("the original question changed while waiting: %+v (%v)", got, err)
	}
	if _, err := os.Stat(worker.WorktreePath); err != nil {
		t.Fatalf("the idle Worker worktree was lost: %v", err)
	}
	reply, err := json.Marshal(map[string]any{"text": "Keep the current result", "attention_id": attention.ID, "revision": attention.Revision})
	if err != nil {
		t.Fatal(err)
	}
	var queued store.Task
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		var err error
		queued, err = hitl.Apply(h.ctx, tx, h.task.ID, "reply", "control_api", reply)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if queued.State != store.Queued || queued.ResumeState != store.Running || queued.ExecutionGeneration <= h.task.ExecutionGeneration {
		t.Fatalf("parked reply reused the original execution: %+v", queued)
	}
	if claim, ok, err := h.db.Claim(h.ctx, 1, []string{h.task.Repo}); err != nil || !ok ||
		claim.ID != h.task.ID || claim.ExecutionGeneration <= queued.ExecutionGeneration {
		t.Fatalf("reply did not get a new claim: %+v, %v (%v)", claim, ok, err)
	}
	prompt := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(prompt, "Keep the current result") || !strings.Contains(prompt, "completed while waiting") {
		t.Fatalf("the original reply and queued Worker result were not delivered: %s", prompt)
	}
	lead.finish(t, `{"status":"done","summary":"Handled the original question"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("completion: %+v", exit)
	}
}

// diagnosticSummaryLimit accepts the repo's documented 240-rune diagnostic
// bound plus the trailing ellipsis of a truncated summary.
const diagnosticSummaryLimit = 243

// secretProbe is one credential fragment that no summary surface may leak.
type secretProbe struct {
	label    string // names the fragment in failure output, which withholds values
	fragment string
}

// credentialProbes builds value, prefix and suffix probes for one credential
// so partially leaked or partially masked values are caught too.
func credentialProbes(label, value string, prefix, suffix int) []secretProbe {
	return []secretProbe{
		{label + " value", value},
		{label + " prefix", value[:prefix]},
		{label + " suffix", value[len(value)-suffix:]},
	}
}

// failureFixture describes a terminal turn error reported alongside streamed
// partial text: markers must survive into every persisted surface, credential
// fragments must not leak, and the partial text must be omitted.
type failureFixture struct {
	name                string
	partial             string
	errText             string
	markers             []string
	secrets             []secretProbe
	failInWorkerChanges bool
}

// summarySurface is one persisted summary location compared against the others.
type summarySurface struct {
	name, summary string
}

// clampSummary keeps assertion output readable when a buggy summary echoes
// oversized streamed text or error output.
func clampSummary(summary string) string {
	const printed = 300
	if runes := utf8.RuneCountInString(summary); runes > printed {
		return string([]rune(summary)[:printed]) + fmt.Sprintf("…(%d more runes)", runes-printed)
	}
	return summary
}

// scrubSummary masks fixture credential fragments and clamps the result, so
// assertion output never echoes credential values.
func scrubSummary(summary string, fixture failureFixture) string {
	pairs := make([]string, 0, 2*len(fixture.secrets))
	for _, probe := range fixture.secrets {
		pairs = append(pairs, probe.fragment, "[REDACTED]")
	}
	return clampSummary(strings.NewReplacer(pairs...).Replace(summary))
}

// agreeSummary requires every surface to carry the identical summary, then
// checks the shared diagnostic content once.
func agreeSummary(t *testing.T, surfaces []summarySurface, fixture failureFixture) {
	t.Helper()
	for _, surface := range surfaces[1:] {
		if surface.summary != surfaces[0].summary {
			t.Fatalf("%s %q disagrees with %s %q", surface.name, scrubSummary(surface.summary, fixture),
				surfaces[0].name, scrubSummary(surfaces[0].summary, fixture))
		}
	}
	assertFailureSummary(t, surfaces[0].name, surfaces[0].summary, fixture)
}

// assertFailureSummary enforces the issue #251 diagnostic contract: no
// credential fragment leaks, no line separator survives, the length is
// bounded, the cause is surfaced and the streamed partial text is omitted.
func assertFailureSummary(t *testing.T, surface, summary string, fixture failureFixture) {
	t.Helper()
	if summary == "" {
		t.Fatalf("%s: empty failure summary", surface)
	}
	for _, probe := range fixture.secrets {
		if strings.Contains(summary, probe.fragment) {
			// Name the fragment but never echo it (or the summary) into the log.
			t.Fatalf("%s: leaked the %s; scrubbed summary: %q", surface, probe.label, scrubSummary(summary, fixture))
		}
	}
	for _, sep := range []struct{ label, text string }{
		{"LF", "\n"}, {"CR", "\r"}, {"U+2028 line separator", "\u2028"}, {"U+2029 paragraph separator", "\u2029"},
	} {
		if strings.Contains(summary, sep.text) {
			t.Fatalf("%s: failure summary must be single-line, found %s: %q", surface, sep.label, scrubSummary(summary, fixture))
		}
	}
	if runes := utf8.RuneCountInString(summary); runes > diagnosticSummaryLimit {
		t.Fatalf("%s: failure summary exceeded the %d-rune bound with %d runes: %q", surface, diagnosticSummaryLimit, runes, scrubSummary(summary, fixture))
	}
	for _, marker := range fixture.markers {
		if !strings.Contains(summary, marker) {
			t.Fatalf("%s: failure summary lost the cause %q: %q", surface, marker, scrubSummary(summary, fixture))
		}
	}
	if strings.Contains(summary, fixture.partial) {
		t.Fatalf("%s: failure summary kept the streamed partial text: %q", surface, scrubSummary(summary, fixture))
	}
}

// TestTaskControllerWorkerFailureSummariesSurfaceRedactedCause is the issue
// #251 regression: when a Worker turn fails with event.Err after streaming
// partial text, the persisted turn summary, the run.finished event summary and
// the worker_failed mailbox payload must agree on one redacted, single-line,
// bounded diagnostic carrying the error cause, never the partial text.
func TestTaskControllerWorkerFailureSummariesSurfaceRedactedCause(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("synthetic-user", "synthetic-password")
	jsonHeader, err := json.MarshalIndent(http.Header{
		"Accept":       {"text/plain"},
		"X-Api-Key":    {`sample-first[bracket]`, `sample-comma,comma-tail`, `sample-quote"]quote-tail`, `sample-slash\{[slash-tail`},
		"X-Request-Id": {"trace-429"},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	basicHeader := req.Header.Get("Authorization")
	basicCredential := strings.TrimPrefix(basicHeader, "Basic ")
	for _, fixture := range []failureFixture{
		{
			name:    "rate limit json",
			partial: "Let me look at existing form tests and how the form is tested, plus check ProviderDetail usage:",
			errText: `429: {"code":"1302","message":"Rate limit reached for requests"}`,
			markers: []string{"429", "Rate limit reached for requests"},
		},
		{
			name:    "multiline credentials",
			partial: "Investigating the failing pipeline before retrying the upstream call.",
			errText: "upstream request failed after 3 retries: 429 Too Many Requests\r" +
				"Authorization: Bearer sk-live-9f4c1e77a0b2d4c8e6f1a3b5c7d9e2f4\n" +
				`{"error":"rate limited","api_key":"sk-quoted-\"punct;{}:,9f2e4c1b8a7d6e5f\""}` + "\u2028" +
				"x-api-key: ak-test-5150c0debabebeef1234\n" +
				"    at provider.call (provider.go:214)",
			markers: []string{"upstream request failed after 3 retries", "429 Too Many Requests"},
			secrets: append(
				credentialProbes("bearer", "sk-live-9f4c1e77a0b2d4c8e6f1a3b5c7d9e2f4", 13, 10),
				append(
					credentialProbes("quoted JSON api key", `sk-quoted-\"punct;{}:,9f2e4c1b8a7d6e5f`, 13, 16),
					credentialProbes("x-api-key", "ak-test-5150c0debabebeef1234", 12, 10)...,
				)...,
			),
		},
		// PR #257 review findings F1/F2 boundary fixtures: Go http.Header map
		// prints and unquoted punctuation-bearing header values must be fully
		// redacted (F1), while plain diagnostics such as "access token
		// expired" keep their cause and explicit Token credentials stay
		// masked (F2).
		{
			name:    "header printed as Go map",
			partial: "Checking the upstream region endpoints before the request failed.",
			errText: "401 upstream: " + fmt.Sprintf("%v", http.Header{
				"Authorization": {"Bearer sk-map-c0ffee0123456789abcdef", "sk-map-deadbeef998877665544"},
				"X-Api-Key":     {"ak-map-f00dc0de9f4c1e77", "ak-map-d15ea5ec0ffee123"},
			}),
			markers: []string{"401", "upstream"},
			secrets: append(
				credentialProbes("bearer map value", "sk-map-c0ffee0123456789abcdef", 12, 10),
				append(
					credentialProbes("opaque map value", "sk-map-deadbeef998877665544", 12, 10),
					append(
						credentialProbes("first bracketed api key", "ak-map-f00dc0de9f4c1e77", 12, 10),
						credentialProbes("second bracketed api key", "ak-map-d15ea5ec0ffee123", 12, 10)...,
					)...,
				)...,
			),
		},
		{
			name:    "unquoted api key with punctuation suffix",
			partial: "Retrying the signed request against the staging provider.",
			errText: "upstream rejected the region list: 401\n" +
				"X-Api-Key: ghs_ExampleTokens4f2e9c1b8a7d6e5f&sig=7c1e9a5b3d8f2064,view=feedface9c1b8a7d",
			markers: []string{"upstream rejected the region list", "401"},
			secrets: append(
				credentialProbes("ghs api key head", "ghs_ExampleTokens4f2e9c1b8a7d6e5f", 12, 10),
				append(
					credentialProbes("signature suffix", "7c1e9a5b3d8f2064", 10, 10),
					credentialProbes("comma-separated tail", "view=feedface9c1b8a7d", 5, 10)...,
				)...,
			),
		},
		{
			name:    "raw header with opaque bracket",
			partial: "Checking request headers.",
			errText: "401 upstream\nX-Api-Key: fixture-head]fixture-tail\r\nseparate cause",
			markers: []string{"401 upstream", "separate cause"},
			secrets: []secretProbe{{"header head", "fixture-head"}, {"header tail", "fixture-tail"}},
		},
		{
			name:    "Go header map with bracket inside first value",
			partial: "Checking request headers.",
			errText: fmt.Sprintf("401 upstream: %v\nseparate cause", http.Header{
				"X-Api-Key": {"fixture-head]fixture-tail", "fixture-second"},
			}),
			markers: []string{"401 upstream", "separate cause"},
			secrets: []secretProbe{
				{"first value head", "fixture-head"}, {"first value tail", "fixture-tail"},
				{"second value", "fixture-second"},
			},
		},
		{
			name:    "empty header before separate diagnostic",
			partial: "Checking the response status.",
			errText: "upstream failure\nX-Api-Key:\n429 Too Many Requests",
			markers: []string{"upstream failure", "429 Too Many Requests"},
		},
		// Issue #251 verification probe regressions on the real turn/actor/
		// run.finished/mailbox harness: an unquoted Authorization assignment
		// masks the whole Basic compound credential (scheme whitespace is not
		// a boundary), and a prefixed raw header masks its opaque value even
		// across a bracket; both keep both independent diagnostics.
		{
			name:    "authorization assignment basic compound",
			partial: "Retrying the upstream call with rotated credentials.",
			errText: "401 upstream Authorization=" + basicHeader + "\nretry later",
			markers: []string{"401 upstream", "retry later"},
			secrets: append(
				credentialProbes("basic credential", basicCredential, 20, 10),
				secretProbe{"full basic compound", basicHeader},
				secretProbe{"basic scheme", "Basic "},
				secretProbe{"raw credential", "synthetic-user:synthetic-password"},
			),
		},
		{
			name:    "prefixed raw header opaque space",
			partial: "Inspecting the upstream response headers.",
			errText: "401 upstream X-Api-Key: synthetic-head] synthetic-tail\nretry later",
			markers: []string{"401 upstream", "retry later"},
			secrets: []secretProbe{
				{"full header value", "synthetic-head] synthetic-tail"},
				{"header head", "synthetic-head"},
				{"header tail", "synthetic-tail"},
			},
		},
		{
			name:    "expired token diagnostic",
			partial: "Refreshing the cached provider credentials before retrying.",
			errText: "401 Unauthorized: access token expired",
			markers: []string{"401 Unauthorized", "access token expired"},
		},
		{
			name:    "authorization token scheme",
			partial: "Reviewing the deployment pipeline configuration.",
			errText: "deployment backend refused the request: 401 upstream\n" +
				"Authorization: Token beadfeedcafeexample",
			markers: []string{"deployment backend refused the request", "401 upstream"},
			secrets: credentialProbes("token credential", "beadfeedcafeexample", 9, 10),
		},
		{
			name:    "standalone alphabetic bearer",
			partial: "Rotating the provider credential after the quota rejection.",
			errText: "429: upstream quota exhausted for Bearer deadbeefcafequotaface; retry shortly",
			markers: []string{"429", "upstream quota exhausted"},
			secrets: credentialProbes("bearer credential", "deadbeefcafequotaface", 8, 10),
		},
		{
			name:    "JSON header array",
			partial: "Serializing the upstream request headers for the report.",
			errText: "401 upstream JSON header\n" + string(jsonHeader) + "\n429 retry cause",
			markers: []string{
				"401 upstream JSON header",
				`{ "Accept": [ "text/plain" ], "X-Api-Key": "[REDACTED]", "X-Request-Id": [ "trace-429" ] }`,
				"429 retry cause",
			},
			secrets: []secretProbe{
				{"first value prefix", "sample-first"},
				{"first value bracket", "[bracket]"},
				{"comma value prefix", "sample-comma"},
				{"comma value suffix", "comma-tail"},
				{"quote value prefix", "sample-quote"},
				{"quote value suffix", "quote-tail"},
				{"backslash value prefix", "sample-slash"},
				{"backslash value suffix", "slash-tail"},
			},
		},
		{
			name:                "WorkerChanges terminal failure",
			partial:             "Wrapped up the region review and finished the turn.",
			errText:             "worker changes sync failed: 500 git index lock\nAuthorization: Basic synthetic-worker-credential",
			markers:             []string{"worker changes sync failed", "git index lock", "Authorization: [REDACTED]"},
			secrets:             []secretProbe{{"worker changes credential", "synthetic-worker-credential"}},
			failInWorkerChanges: true,
		},
		{
			name:    "oversized diagnostic",
			partial: strings.Repeat("Working through the implementation plan. ", 500),
			errText: "429: rate limited by upstream provider for Bearer sk-live-deadbeefcafe0123456789 quota: " +
				strings.Repeat("request quota exhausted; retry after the backoff window. ", 1000) +
				"Bearer sk-live-longfeedface1234567890abcdef",
			markers: []string{"429", "rate limited by upstream provider"},
			secrets: append(
				credentialProbes("head bearer", "sk-live-deadbeefcafe0123456789", 13, 12),
				credentialProbes("tail bearer", "sk-live-longfeedface1234567890abcdef", 13, 12)...,
			),
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			var harnessOpts []any
			if fixture.failInWorkerChanges {
				harnessOpts = append(harnessOpts, func(_ context.Context, _ store.Actor, success bool) ([]string, error) {
					if success {
						return nil, errors.New(fixture.errText)
					}
					return nil, nil
				})
			}
			h := newControllerHarness(t, 0, harnessOpts...)
			lead := nextValue(t, h.ctx, h.lead)
			nextValue(t, h.ctx, lead.initial)
			lead.mu.Lock()
			lead.blockSteer = true // keep the failure mailbox payload pending for inspection
			lead.mu.Unlock()
			worker, driver := h.startWorker(t, "provider-regions-review", "a")
			if fixture.failInWorkerChanges {
				driver.finish(t, fixture.partial)
			} else {
				driver.fail(t, fixture.partial, errors.New(fixture.errText))
			}
			h.awaitActor(t, worker.WorkerID, store.ActorFailed)

			turn := h.lastTurn(t, worker.WorkerID)
			if turn.Status != store.TurnFailed {
				t.Fatalf("worker turn status: %s", turn.Status)
			}
			actor, err := h.db.Actor(h.ctx, h.task.ID, worker.WorkerID)
			if err != nil {
				t.Fatal(err)
			}
			if actor.State != store.ActorFailed || actor.LastAction != "worker_failed" {
				t.Fatalf("failed worker actor: state=%s action=%s", actor.State, actor.LastAction)
			}
			eventSummary, eventStatus := h.runFinishedSummary(t, turn.ID)
			if eventStatus != store.TurnFailed {
				t.Fatalf("run.finished status: %s", eventStatus)
			}
			var payload workerEventPayload
			if err := json.Unmarshal(h.pendingLeadPayload(t, "worker_failed"), &payload); err != nil {
				t.Fatalf("decode worker_failed payload: %v", err)
			}
			if payload.WorkerID != worker.WorkerID || payload.State != store.ActorFailed {
				t.Fatalf("worker_failed payload identity: worker=%s state=%s", payload.WorkerID, payload.State)
			}
			agreeSummary(t, []summarySurface{
				{"actor_turns.summary", turn.Summary},
				{"actor.LastSummary", actor.LastSummary},
				{"run.finished summary", eventSummary},
			}, fixture)
			// Issue #425: the mailbox payload names the failing phase and stays
			// bounded while the persisted surfaces above keep the shared
			// diagnostic. Marker, redaction and bound checks still apply to it.
			expected := workerHandoffSummary("worker_failed", fixture.failInWorkerChanges, SessionEvent{Err: errors.New(fixture.errText)})
			if payload.Summary != expected {
				t.Fatalf("worker_failed mailbox summary %q disagrees with the phase-specific rendering %q",
					scrubSummary(payload.Summary, fixture), scrubSummary(expected, fixture))
			}
			assertFailureSummary(t, "worker_failed mailbox summary", payload.Summary, fixture)
			if payload.RunID != turn.ID || payload.RunID <= 0 {
				t.Fatalf("worker_failed payload run_id = %d, want the exact failed run %d", payload.RunID, turn.ID)
			}

			h.apply(t, "cancel", "")
			if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || !exit.outcome.Cancelled {
				t.Fatalf("cancel: %+v", exit)
			}
			h.awaitActor(t, worker.WorkerID, store.ActorClosed)
		})
	}
}

// TestTaskControllerLeadFailureSummariesSurfaceRedactedCause is the issue #251
// regression for the Lead path: when the Lead fails with event.Err after
// streaming partial text, the persisted turn summary and actor.LastSummary must
// carry the redacted error cause instead of the partial text.
func TestTaskControllerLeadFailureSummariesSurfaceRedactedCause(t *testing.T) {
	fixture := failureFixture{
		partial: "Drafting the integration plan for the worker changes.",
		errText: "Lead backend stream broke mid-turn: 500 upstream crash\n" +
			"Proxy-Authorization: Basic cHJveHk6c2VjcmV0\n" +
			"Authorization: Bearer sk-lead-c0ffee0123456789abcdef\n" +
			"x-api-key: ak-lead-beadfeed998877665544",
		markers: []string{"Lead backend stream broke mid-turn", "500 upstream crash"},
		secrets: []secretProbe{
			{"proxy authorization", "cHJveHk6c2VjcmV0"},
			{"bearer", "c0ffee0123456789abcdef"},
			{"x-api-key", "beadfeed998877665544"},
		},
	}
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.fail(t, fixture.partial, errors.New(fixture.errText))
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorFailed)

	turn := h.lastTurn(t, store.LeadActorID(h.task.ID))
	if turn.Status != store.TurnFailed || turn.TriggerKind != "initial" {
		t.Fatalf("lead turn: status=%s trigger=%s", turn.Status, turn.TriggerKind)
	}
	actor, err := h.db.Actor(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil {
		t.Fatal(err)
	}
	if actor.State != store.ActorFailed || actor.LastAction != "lead_failed" {
		t.Fatalf("failed lead actor: state=%s action=%s", actor.State, actor.LastAction)
	}
	eventSummary, eventStatus := h.runFinishedSummary(t, turn.ID)
	if eventStatus != store.TurnFailed {
		t.Fatalf("run.finished status: %s", eventStatus)
	}
	agreeSummary(t, []summarySurface{
		{"actor_turns.summary", turn.Summary},
		{"actor.LastSummary", actor.LastSummary},
		{"run.finished summary", eventSummary},
	}, fixture)
}

// TestTaskControllerWorkerSuccessSummaryKeepsStreamedText pins the unchanged
// success path: an ordinary turn keeps the streamed text as its summary across
// the persisted turn, the run.finished event and the actor, while the
// worker_finished mailbox payload hands the Lead a bounded result with the
// exact run reference (issue #425).
func TestTaskControllerWorkerSuccessSummaryKeepsStreamedText(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.mu.Lock()
	lead.blockSteer = true // keep the result mailbox payload pending for inspection
	lead.mu.Unlock()
	worker, driver := h.startWorker(t, "steady", "a")
	activeTurn, err := h.db.ActiveActorTurn(h.ctx, h.task.ID, worker.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	driver.events <- SessionEvent{Kind: SessionActivity, Model: "pi-actual", PiModelRef: "fixture/pi-actual"}
	for {
		active, err := h.db.Run(h.ctx, h.task.ID, activeTurn.ID)
		if err != nil || active.Status != "running" {
			t.Fatalf("active worker history = %+v, err = %v", active, err)
		}
		if active.Model == "fixture/pi-actual" {
			break
		}
		select {
		case <-h.ctx.Done():
			t.Fatal("worker model was never persisted while active")
		case <-time.After(5 * time.Millisecond):
		}
	}
	text := "Implemented the fix in a.txt\nAdded regression coverage for the failure path."
	driver.settle(t, SessionEvent{Text: text, Usage: Usage{In: 12, Out: 3}, Model: "pi-later", PiModelRef: "fixture/pi-later"})
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)

	turn := h.lastTurn(t, worker.WorkerID)
	if turn.Status != store.TurnDone {
		t.Fatalf("worker turn status: %s", turn.Status)
	}
	actor, err := h.db.Actor(h.ctx, h.task.ID, worker.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	if actor.State != store.ActorIdle || actor.LastAction != "worker_finished" || actor.Model != "fixture/pi-actual" {
		t.Fatalf("successful worker actor: state=%s action=%s model=%s", actor.State, actor.LastAction, actor.Model)
	}
	eventSummary, eventStatus := h.runFinishedSummary(t, turn.ID)
	if eventStatus != store.TurnDone {
		t.Fatalf("run.finished status: %s", eventStatus)
	}
	var payload workerEventPayload
	if err := json.Unmarshal(h.pendingLeadPayload(t, "worker_finished"), &payload); err != nil {
		t.Fatalf("decode worker_finished payload: %v", err)
	}
	if payload.WorkerID != worker.WorkerID || payload.State != store.ActorIdle {
		t.Fatalf("worker_finished payload identity: worker=%s state=%s", payload.WorkerID, payload.State)
	}
	for _, surface := range []summarySurface{
		{"actor_turns.summary", turn.Summary},
		{"actor.LastSummary", actor.LastSummary},
		{"run.finished summary", eventSummary},
	} {
		if surface.summary != text {
			t.Fatalf("%s: %q, want the streamed text unchanged", surface.name, clampSummary(surface.summary))
		}
	}
	// Issue #425: the mailbox payload hands the Lead a bounded, single-line
	// result plus the exact run reference; the full streamed text stays on
	// the persisted surfaces above and in the managed run log.
	if payload.Summary != strings.Join(strings.Fields(text), " ") {
		t.Fatalf("worker_finished mailbox summary: %q, want the folded bounded result", clampSummary(payload.Summary))
	}
	if runes := utf8.RuneCountInString(payload.Summary); runes > diagnosticSummaryLimit {
		t.Fatalf("worker_finished mailbox summary exceeded the %d-rune bound with %d runes", diagnosticSummaryLimit, runes)
	}
	if payload.RunID != turn.ID || payload.RunID <= 0 {
		t.Fatalf("worker_finished payload run_id = %d, want the exact finished run %d", payload.RunID, turn.ID)
	}
	if payload.LogPath != turn.LogPath {
		t.Fatalf("worker_finished payload log_path = %q, want the managed run log %q", payload.LogPath, turn.LogPath)
	}

	h.apply(t, "cancel", "")
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
	h.awaitActor(t, worker.WorkerID, store.ActorClosed)
}

// TestTaskControllerExplicitStopPreservesExplicitReason pins the explicit stop
// paths: an aborted turn keeps "worker turn aborted" as its summary and a
// closed worker keeps "worker closed" and releases its worktree.
func TestTaskControllerExplicitStopPreservesExplicitReason(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	aborted, _ := h.startWorker(t, "abort-me", "a")
	status, err := h.c.Abort(h.ctx, aborted.WorkerID)
	if err != nil || status.State != store.ActorFailed || status.Summary != "worker turn aborted" {
		t.Fatalf("abort status: %+v (%v)", status, err)
	}
	turn := h.lastTurn(t, aborted.WorkerID)
	if turn.Status != store.TurnAborted || turn.Summary != "worker turn aborted" {
		t.Fatalf("aborted turn: status=%s summary=%q", turn.Status, turn.Summary)
	}
	actor, err := h.db.Actor(h.ctx, h.task.ID, aborted.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	if actor.State != store.ActorFailed || actor.LastAction != "worker_aborted" || actor.LastSummary != "worker turn aborted" {
		t.Fatalf("aborted actor: state=%s action=%s summary=%q", actor.State, actor.LastAction, actor.LastSummary)
	}

	closed, _ := h.startWorker(t, "close-me", "b")
	status, err = h.c.Close(h.ctx, closed.WorkerID)
	if err != nil || status.State != store.ActorClosed || status.Summary != "worker closed" {
		t.Fatalf("close status: %+v (%v)", status, err)
	}
	turn = h.lastTurn(t, closed.WorkerID)
	if turn.Status != store.TurnAborted || turn.Summary != "worker closed" {
		t.Fatalf("closed turn: status=%s summary=%q", turn.Status, turn.Summary)
	}
	if _, err := os.Stat(closed.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed worker worktree retained: %s: %v", closed.WorktreePath, err)
	}

	h.apply(t, "cancel", "")
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
	h.awaitActor(t, aborted.WorkerID, store.ActorClosed)
}

func TestTaskControllerPropagatesRoleSandboxToLeadAndWorker(t *testing.T) {
	c := &TaskController{
		leadID: "t1:lead",
		config: ControllerConfig{
			Repo: config.Repo{
				Roles: config.Roles{
					Lead: config.Role{
						Backend: config.BackendCodex,
						Model:   "default",
						Sandbox: config.SandboxDangerFullAccess,
					},
					Worker: config.Role{
						Backend: config.BackendCodex,
						Model:   "default",
						Sandbox: config.SandboxDangerFullAccess,
						DelegatePi: &config.PiDelegate{
							Provider: "zai-coding-cn",
							Model:    "glm-5.3-flash",
						},
					},
				},
			},
			LeadEnv: map[string]string{"CLICKVIBE_WORKER_ROOT": "/tmp/worker-root"},
		},
	}

	leadRT := &controllerActor{actor: store.Actor{
		ID: "t1:lead", Role: roleLead, Backend: config.BackendCodex, Model: "default", WorktreePath: "/tmp/lead",
	}}
	if got := c.sessionConfig(leadRT); got.Role.Sandbox != config.SandboxDangerFullAccess {
		t.Fatalf("lead sessionConfig sandbox = %q, want %q", got.Role.Sandbox, config.SandboxDangerFullAccess)
	}

	workerRT := &controllerActor{actor: store.Actor{
		ID: "w-1", Role: "worker", Backend: config.BackendCodex, Model: "legacy-worker-model", WorktreePath: "/tmp/w1",
	}}
	workerCfg := c.sessionConfig(workerRT)
	if model := sessionModel(workerCfg); model != "legacy-worker-model" {
		t.Fatalf("explicit legacy worker model not preserved over repo default: %q", model)
	}
	if workerCfg.Role.Sandbox != config.SandboxDangerFullAccess {
		t.Fatalf("worker sessionConfig sandbox = %q, want %q", workerCfg.Role.Sandbox, config.SandboxDangerFullAccess)
	}
	if workerCfg.Role.DelegatePi == nil || workerCfg.Role.DelegatePi.Model != "glm-5.3-flash" {
		t.Fatalf("worker sessionConfig DelegatePi = %+v, want preserved delegate_pi", workerCfg.Role.DelegatePi)
	}

	// An unresolved stored actor model keeps the repo default: no override.
	defaultWorkerRT := &controllerActor{actor: store.Actor{
		ID: "w-2", Role: "worker", Backend: config.BackendCodex, Model: "default", WorktreePath: "/tmp/w2",
	}}
	if model := sessionModel(c.sessionConfig(defaultWorkerRT)); model != "" {
		t.Fatalf("unresolved default worker model unexpectedly became an override: %q", model)
	}

	var driverRoles []config.Role
	c.config.NewDriver = func(role config.Role) (SessionDriver, error) {
		driverRoles = append(driverRoles, role)
		return nil, nil
	}
	if _, err := c.newDriver(leadRT); err != nil {
		t.Fatalf("newDriver(lead): %v", err)
	}
	if _, err := c.newDriver(workerRT); err != nil {
		t.Fatalf("newDriver(worker): %v", err)
	}
	if len(driverRoles) != 2 || driverRoles[0].Sandbox != config.SandboxDangerFullAccess || driverRoles[1].Sandbox != config.SandboxDangerFullAccess {
		t.Fatalf("newDriver roles = %+v, want danger-full-access for lead and worker", driverRoles)
	}

	mismatchedWorkerRT := &controllerActor{actor: store.Actor{
		ID: "w-old", Role: "worker", Backend: config.BackendClaude, Model: "opus", WorktreePath: "/tmp/wold",
	}}
	if got := c.sessionConfig(mismatchedWorkerRT); got.Role.Sandbox != "" || got.Role.DelegatePi != nil {
		t.Fatalf("mismatched backend must not inherit codex sandbox/delegate_pi: %+v", got.Role)
	}
}

func ordinaryFixturePrompt(prompt string) bool {
	var turnID int64
	var capacity WorkerCapacity
	_, err := fmt.Sscanf(prompt,
		"Current Lead turn %d. Worker concurrency limit for this task is %d (currently active: %d, available slots: %d).",
		&turnID, &capacity.Limit, &capacity.Running, &capacity.Available)
	if err != nil || turnID <= 0 || capacity.Limit <= 0 || capacity.Running < 0 ||
		capacity.Available < 0 || capacity.Available != max(0, capacity.Limit-capacity.Running) {
		return false
	}
	return prompt == leadTurnPrompt(turnID, "Handle fixture issue", capacity)
}
