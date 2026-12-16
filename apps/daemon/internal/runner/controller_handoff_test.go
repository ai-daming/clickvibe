package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// blockingSend holds the launch Send until the gate closes, simulating a
// backend whose outbound write is in flight across a hand-off quiesce.
type blockingSend struct {
	*mockDetached
	gate    chan struct{}
	entered chan struct{}
}

func (b *blockingSend) Send(ctx context.Context, prompt string, mode SendMode) error {
	select {
	case b.entered <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-b.gate:
		return b.mockDetached.Send(ctx, prompt, mode)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestQuiesceWaitsBlockedSendBeforeAck(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	lead := newMockDetached()
	blocked := &blockingSend{mockDetached: lead, gate: make(chan struct{}), entered: make(chan struct{}, 1)}
	cfg := detachedConfig(db, task, repo, root, func(error) {})
	cfg.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return blocked }}
	engine := &Engine{Detached: cfg.Detached}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()
	// Wait until the launch Send is blocked inside the backend write.
	select {
	case <-blocked.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("launch Send never started")
	}

	quiesceDone := make(chan error, 1)
	go func() { quiesceDone <- engine.QuiesceActors(baseCtx) }()
	select {
	case err := <-quiesceDone:
		t.Fatalf("quiesce acknowledged while the launch Send was still blocked: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	// A controller created after the quiesce started is rejected; it parks
	// until its context is cancelled, reports Ready(ctx.Err) and returns it.
	rejCtx, rejCancel := context.WithCancelCause(context.Background())
	rejected := NewTaskController(cfg)
	rejExit := make(chan error, 1)
	go func() { _, err := rejected.Run(rejCtx); rejExit <- err }()
	rejCancel(errors.New("test finished"))
	select {
	case err := <-rejExit:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("rejected controller exit %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rejected controller never returned after cancellation")
	}

	close(blocked.gate)
	select {
	case prompt := <-lead.initial:
		if !ordinaryFixturePrompt(prompt) {
			t.Fatalf("unexpected lead prompt %q", prompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("settled Send never delivered its prompt")
	}
	select {
	case err := <-quiesceDone:
		if err != nil {
			t.Fatalf("quiesce after Send settlement: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("quiesce never acknowledged the settled Send")
	}

	// The controller keeps running: finishing the turn yields the normal
	// result with no races between quiesce and completion.
	lead.finish(t, doneVerdict())
	out := nextValue(t, baseCtx, exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit %+v", out)
	}
	cancel(errors.New("test finished"))
}

var driversMu sync.Mutex

// blockingAbort parks a hot-interrupt abort inside the driver so the stop
// settlement stays pending across the quiesce window.
type blockingAbort struct {
	*mockDetached
	entered chan struct{}
	release chan struct{}
}

func (b *blockingAbort) Abort(ctx context.Context) error {
	select {
	case b.entered <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-b.release:
		return b.mockDetached.Abort(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestQuiescePreservesPendingDuringStop(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	driversMu.Lock()
	drivers := make(map[string]*mockDetached)
	wrappers := make(map[string]*blockingAbort)
	driversMu.Unlock()
	cfg := detachedConfig(db, task, repo, root, func(error) {})
	cfg.Detached = &DetachedSessions{New: func(id ShimIdentity) DetachableSession {
		d := newMockDetached()
		w := &blockingAbort{mockDetached: d, entered: make(chan struct{}, 1), release: make(chan struct{})}
		driversMu.Lock()
		drivers[id.ActorID] = d
		wrappers[id.ActorID] = w
		driversMu.Unlock()
		return w
	}}
	engine := &Engine{Detached: cfg.Detached}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()

	lead := detachedDriver(t, drivers, store.LeadActorID(task.ID))
	if prompt := nextValue(t, baseCtx, lead.initial); !ordinaryFixturePrompt(prompt) {
		t.Fatalf("unexpected lead prompt %q", prompt)
	}
	spawned, err := c.Spawn(baseCtx, WorkerSpec{Label: "quiesce", Prompt: "work on it"})
	if err != nil {
		t.Fatal(err)
	}
	workerID := spawned.WorkerID
	worker := detachedDriver(t, drivers, workerID)
	if prompt := nextValue(t, baseCtx, worker.initial); prompt == "" {
		t.Fatal("worker never launched")
	}
	// A deterministic hot interrupt: the worker send with interrupt=true
	// enqueues the steer message in the mailbox and aborts the running turn.
	// The blockingAbort wrapper parks the abort inside the driver so the stop
	// settlement (and the message delivery it would trigger) stays pending
	// until the quiesce is under way, without racing the Run loop.
	stopped := make(chan error, 1)
	go func() { _, err := c.Send(baseCtx, workerID, "extra guidance", true); stopped <- err }()
	wrap := wrappers[workerID]
	select {
	case <-wrap.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("interrupting abort never reached the driver")
	}
	pending, err := db.PendingActorMessages(baseCtx, task.ID, workerID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending mailbox while abort is blocked: %d messages (%v)", len(pending), err)
	}
	if rt := c.actors[workerID]; rt == nil || rt.stop == nil {
		// Safe: the stop was recorded before the abort entered the driver.
		t.Fatal("no stop pending while the abort is parked in the driver")
	}

	// The active model turn keeps streaming while the stop and the quiesce
	// are in flight; quiesce settles on the operation boundary, not the turn.
	quiesceDone := make(chan error, 1)
	go func() { quiesceDone <- engine.QuiesceActors(baseCtx) }()
	qDeadline := time.Now().Add(2 * time.Second)
	for {
		engine.Detached.actors.mu.Lock()
		q := engine.Detached.actors.quiescing
		engine.Detached.actors.mu.Unlock()
		if q {
			break
		}
		if time.Now().After(qDeadline) {
			t.Fatal("quiesce never started")
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Release the parked abort; the mock then emits its terminal event and
	// the stop settles inside the quiesce window (no forged events).
	close(wrap.release)
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("interrupting send during quiesce: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("interrupting send was never acknowledged")
	}
	select {
	case err := <-quiesceDone:
		if err != nil {
			t.Fatalf("quiesce: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("quiesce never acknowledged the settled stop")
	}

	pending, err = db.PendingActorMessages(baseCtx, task.ID, workerID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending mailbox after quiesce stop: %d messages (%v)", len(pending), err)
	}
	select {
	case prompt := <-worker.initial:
		t.Fatalf("replacement turn launched during quiesce: %q", prompt)
	case <-time.After(100 * time.Millisecond):
	}
	lead.finish(t, doneVerdict())
	out := nextValue(t, baseCtx, exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit %+v", out)
	}
	cancel(errors.New("test finished"))
}

func detachedDriver(t *testing.T, drivers map[string]*mockDetached, id string) *mockDetached {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		driversMu.Lock()
		d := drivers[id]
		driversMu.Unlock()
		if d != nil {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("driver for %s never created", id)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func writeExit(t *testing.T, dir string) {
	t.Helper()
	data, err := json.Marshal(shim.Exit{ExitCode: 0, FinishedAt: time.Now().UTC(), LastSeq: 3})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "exit.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDetachedOfflineExitAppliesTerminalStateBeforeReady(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	actor, logPath := persistRunningLead(t, db, task, repo, root)
	shimDir := t.TempDir()
	writeExit(t, shimDir)
	lead := newMockDetached()
	// Buffer the completed shim's remaining events: the recorded turn result
	// followed by the process exit.
	lead.mu.Lock()
	lead.events <- SessionEvent{Kind: SessionTurnFinished, leadSubmission: doneVerdict(), Usage: Usage{In: 5, Out: 1}}
	lead.events <- SessionEvent{Kind: SessionExited}
	lead.mu.Unlock()
	readyCalls := 0
	var readyErr error
	cfg := detachedConfig(db, task, repo, root, detachedReady(t, &readyCalls, &readyErr))
	cfg.Detached = &DetachedSessions{Attach: func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return lead, nil
	}}
	cfg.Adopted = map[string]shim.Meta{actor.ID: {TaskID: task.ID, ActorID: actor.ID, Role: "lead", Dir: shimDir}}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()

	out := nextValue(t, baseCtx, exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" || out.outcome.Verdict.Summary != "shipped" {
		t.Fatalf("controller exit %+v", out)
	}
	if readyCalls != 1 || readyErr != nil {
		t.Fatalf("ready fired %d times with error %v", readyCalls, readyErr)
	}
	refreshed, err := db.Actor(baseCtx, task.ID, actor.ID)
	if err != nil || refreshed.State != store.ActorIdle {
		t.Fatalf("offline actor state: %+v (%v)", refreshed, err)
	}
	select {
	case prompt := <-lead.initial:
		t.Fatalf("offline exit produced an extra prompt %q", prompt)
	default:
	}
	data, err := os.ReadFile(logPath)
	if err != nil || !bytes.Contains(data, []byte(`"type":"result"`)) {
		t.Fatalf("offline result missing from raw log (%v): %s", err, data)
	}
	cancel(errors.New("test finished"))
}

// TestResumeInitFailureDetachesWithoutActorWrites covers an initialization
// failure before the attach loop: already reopened logs are closed, no
// actor state is written, and the adopted processes stay untouched.
func TestResumeInitFailureDetachesWithoutActorWrites(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	actor, _ := persistRunningLead(t, db, task, repo, root)
	// A second running actor whose persisted log path no longer matches:
	// reopening its raw log fails mid-initialization.
	broken := store.Actor{
		ID: "w-broken", TaskID: task.ID, Role: "worker", Label: "broken",
		Backend: repo.Roles.Worker.Backend, Model: repo.Roles.Worker.Model,
		SessionDir:   filepath.Join(root, "sessions", task.ID, "w-broken"),
		WorktreePath: filepath.Join(root, "w-broken"), BaseSHA: "frozen-base", State: store.ActorIdle,
	}
	if err := os.MkdirAll(broken.WorktreePath, 0700); err != nil {
		t.Fatal(err)
	}
	var brokenTurnID int64
	if err := db.Change(baseCtx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&broken); err != nil {
			return err
		}
		turn := store.ActorTurn{TaskID: task.ID, ActorID: broken.ID, TriggerKind: "steer", LogPath: filepath.Join(t.TempDir(), "elsewhere.ndjson")}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		brokenTurnID = turn.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(baseCtx, func(tx *store.Tx) error {
		running, err := tx.Actor(task.ID, broken.ID)
		if err != nil {
			return err
		}
		running.State = store.ActorRunning
		return tx.SaveActor(&running)
	}); err != nil {
		t.Fatal(err)
	}
	lead := newMockDetached()
	readyCalls := 0
	var readyErr error
	cfg := detachedConfig(db, task, repo, root, detachedReady(t, &readyCalls, &readyErr))
	cfg.Detached = &DetachedSessions{Attach: func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return lead, nil
	}}
	cfg.Adopted = map[string]shim.Meta{actor.ID: {TaskID: task.ID, ActorID: actor.ID, Role: "lead"}}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()

	out := nextValue(t, baseCtx, exit)
	if out.err == nil {
		t.Fatal("broken resume must fail the run")
	}
	if readyCalls != 1 || readyErr == nil {
		t.Fatalf("ready fired %d times with error %v", readyCalls, readyErr)
	}
	// The healthy lead actor was not disturbed for the next daemon.
	refreshed, err := db.Actor(baseCtx, task.ID, actor.ID)
	if err != nil || refreshed.State != store.ActorRunning {
		t.Fatalf("lead actor disturbed by failed resume: %+v (%v)", refreshed, err)
	}
	if _, err := db.ActiveActorTurn(baseCtx, task.ID, actor.ID); err != nil {
		t.Fatalf("lead active turn lost: %v", err)
	}
	if turn, err := db.ActiveActorTurn(baseCtx, task.ID, broken.ID); err != nil || turn.ID != brokenTurnID {
		t.Fatalf("broken actor turn disturbed: %+v (%v)", turn, err)
	}
	if pending, err := db.PendingActorMessages(baseCtx, task.ID, store.LeadActorID(task.ID)); err != nil || len(pending) != 0 {
		t.Fatalf("failed resume nudged the lead: %v %v", pending, err)
	}
	_, detached, closed := lead.snapshot()
	if detached || closed {
		t.Fatalf("no driver was attached before the failure, but the mock was detached/closed: %v %v", detached, closed)
	}
	cancel(errors.New("test finished"))
}

// TestQuiesceIdleUnsignaledController covers a controller parked in the
// blocking event loop with no pending events: the quiesce signal alone must
// wake it, settle it and let QuiesceActors return. New rejected writes get
// an actionable error instead of hanging the caller.
func TestQuiesceIdleUnsignaledController(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	driversMu.Lock()
	drivers := make(map[string]*mockDetached)
	driversMu.Unlock()
	cfg := detachedConfig(db, task, repo, root, func(error) {})
	cfg.Detached = &DetachedSessions{New: func(id ShimIdentity) DetachableSession {
		d := newMockDetached()
		driversMu.Lock()
		drivers[id.ActorID] = d
		driversMu.Unlock()
		return d
	}}
	engine := &Engine{Detached: cfg.Detached}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()
	// Drain the initial lead launch so no outbound operation is outstanding.
	lead := detachedDriver(t, drivers, store.LeadActorID(task.ID))
	if prompt := nextValue(t, baseCtx, lead.initial); prompt == "" {
		t.Fatal("lead never launched")
	}

	qctx, qcancel := context.WithTimeout(baseCtx, 2*time.Second)
	defer qcancel()
	done := make(chan error, 1)
	go func() { done <- engine.QuiesceActors(qctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("idle controller quiesce: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("quiesce never returned for a completely idle unsignaled controller")
	}

	// New rejected writes during the quiesce must be answered with an
	// actionable error, never left hanging.
	wctx, wcancel := context.WithTimeout(baseCtx, 2*time.Second)
	defer wcancel()
	if _, err := c.Spawn(wctx, WorkerSpec{Label: "late", Prompt: "too late"}); err == nil || !strings.Contains(err.Error(), "handing off") {
		t.Fatalf("rejected write during quiesce: %v", err)
	}
	cancel(errors.New("test finished"))
	select {
	case out := <-exit:
		if out.err == nil {
			t.Fatalf("controller stayed live after cancellation: %+v", out.outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("controller never exited after cancellation")
	}
}

// TestUncleanReplayRefusesPendingDelivery covers a resume replay marked
// unclean: initialization refuses before adopting an active actor whose
// mailbox still holds undelivered messages, and the actor stays untouched.
func TestUncleanReplayRefusesPendingDelivery(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	actor, _ := persistRunningLead(t, db, task, repo, root)
	if err := db.Change(baseCtx, func(tx *store.Tx) error {
		_, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: actor.ID, FromActorID: "",
			Kind: "steer", Interrupt: false, Payload: []byte(`{"message":"sensitive-payload"}`),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lead := newMockDetached()
	readyCalls := 0
	var readyErr error
	cfg := detachedConfig(db, task, repo, root, detachedReady(t, &readyCalls, &readyErr))
	cfg.Detached = &DetachedSessions{Attach: func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return lead, nil
	}}
	cfg.Adopted = map[string]shim.Meta{actor.ID: {TaskID: task.ID, ActorID: actor.ID, Role: "lead"}}
	cfg.CheckPendingDelivery = true
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()

	out := nextValue(t, baseCtx, exit)
	if out.err == nil || !strings.Contains(out.err.Error(), actor.ID) || !strings.Contains(out.err.Error(), task.ID) {
		t.Fatalf("unclean replay error must name task and actor, got %v", out.err)
	}
	if strings.Contains(out.err.Error(), "sensitive-payload") {
		t.Fatalf("refusal error must not carry the message payload: %v", out.err)
	}
	if readyCalls != 1 || readyErr == nil {
		t.Fatalf("ready fired %d times with error %v", readyCalls, readyErr)
	}
	// Nothing was adopted: the mock was never attached, and the pending
	// message stays persisted for a corrected resume.
	select {
	case prompt := <-lead.initial:
		t.Fatalf("unclean replay redelivered into the live actor: %q", prompt)
	default:
	}
	pending, err := db.PendingActorMessages(baseCtx, task.ID, actor.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending message disturbed: %d (%v)", len(pending), err)
	}
	cancel(errors.New("test finished"))
}
