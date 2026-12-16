package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// mockDetached wraps mockSession with the DetachableSession control surface
// and records anchors, detach and close transitions without killing the
// simulated process.
type mockDetached struct {
	*mockSession
	mu       sync.Mutex
	anchors  []string
	detached bool
	identity ShimIdentity
	attached struct {
		meta   shim.Meta
		anchor string
		ok     bool
	}
}

func newMockDetached() *mockDetached {
	return &mockDetached{mockSession: newMockSession()}
}

func (d *mockDetached) SetTurnAnchor(anchor string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.anchors = append(d.anchors, anchor)
}

func (d *mockDetached) Detach() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.detached = true
	return nil
}

func (d *mockDetached) ProcessInfo() (int, string) { return 4242, "boot-4242" }

func (d *mockDetached) snapshot() (anchors []string, detached, closed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mockSession.mu.Lock()
	defer d.mockSession.mu.Unlock()
	return append([]string{}, d.anchors...), d.detached, d.mockSession.closed
}

func detachedReady(t *testing.T, calls *int, errp *error) func(error) {
	t.Helper()
	return func(err error) {
		*calls++
		*errp = err
	}
}

// newDetachedStore prepares a claimed running task without starting the
// controller, so tests can configure Detached/Adopted before Run.
func newDetachedStore(t *testing.T) (*store.Store, store.Task, config.Repo, string) {
	t.Helper()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := config.Repo{
		Repo:  "test/actors",
		Roles: config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}},
	}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(t.Context(), repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(t.Context(), repo.Repo, now, []store.Task{{
		Repo: repo.Repo, IssueKey: repo.Repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(t.Context(), 1, []string{repo.Repo})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return db, task, repo, root
}

func detachedConfig(db *store.Store, task store.Task, repo config.Repo, root string, ready func(error)) ControllerConfig {
	return ControllerConfig{
		Task: task, Store: db, Repo: repo, LeadPrompt: "Handle fixture issue",
		LeadSessionDir: filepath.Join(root, "lead-sessions"), LogRoot: filepath.Join(root, "logs"),
		Workspace:  Workspace{Dir: root, BaseSHA: "lead-base"},
		NeedsInput: func(tx *store.Tx, verdict leadResult) error { return leadNeedsInput(tx, task.ID, verdict) },
		CreateWorker: func(_ context.Context, id string) (Workspace, error) {
			dir := filepath.Join(root, id)
			return Workspace{Dir: dir, BaseSHA: "frozen-base"}, os.Mkdir(dir, 0700)
		},
		RemoveWorker: func(_ context.Context, actor store.Actor) error { return os.Remove(actor.WorktreePath) },
		Ready:        ready,
	}
}

func doneVerdict() string { return `{"status":"done","summary":"shipped"}` }

func TestDetachedFreshTurnAnchorsAndClosesNormally(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	var readyCalls int
	var readyErr error
	lead := newMockDetached()
	var identity ShimIdentity
	cfg := detachedConfig(db, task, repo, root, detachedReady(t, &readyCalls, &readyErr))
	cfg.Detached = &DetachedSessions{
		New: func(id ShimIdentity) DetachableSession {
			identity = id
			return lead
		},
	}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()

	prompt := nextValue(t, baseCtx, lead.initial)
	if !ordinaryFixturePrompt(prompt) {
		t.Fatalf("unexpected lead prompt %q", prompt)
	}
	anchors, detached, closed := lead.snapshot()
	if len(anchors) != 1 || anchors[0] == "" {
		t.Fatalf("expected exactly one non-empty turn anchor, got %v", anchors)
	}
	if identity.RunID != anchors[0] || identity.TaskID != task.ID || identity.ActorID != store.LeadActorID(task.ID) || identity.Role != "lead" {
		t.Fatalf("unexpected shim identity %+v (anchor %q)", identity, anchors[0])
	}
	if detached || closed {
		t.Fatal("fresh session must stay alive while its turn runs")
	}

	lead.finish(t, doneVerdict())
	out := nextValue(t, baseCtx, exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit %+v", out)
	}
	_, detached, closed = lead.snapshot()
	if !closed || detached {
		t.Fatalf("normal completion must close (not detach) the driver: detached=%v closed=%v", detached, closed)
	}
	if readyCalls != 1 || readyErr != nil {
		t.Fatalf("ready fired %d times with error %v", readyCalls, readyErr)
	}
}

func TestDetachedHotDetachPreservesProcessAndTurn(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	lead := newMockDetached()
	cfg := detachedConfig(db, task, repo, root, func(error) {})
	cfg.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return lead }}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()
	nextValue(t, baseCtx, lead.initial)

	// The turn-start event persisted the mock PID.
	deadline := time.Now().Add(2 * time.Second)
	for {
		actor, err := db.Actor(baseCtx, task.ID, store.LeadActorID(task.ID))
		if err == nil && actor.PID == 4242 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("actor PID was not persisted: %+v (%v)", actor, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel(ErrHotDetach)
	waitCtx := context.WithoutCancel(baseCtx)
	out := nextValue(t, waitCtx, exit)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("hot detach exit error %v", out.err)
	}
	anchors, detached, closed := lead.snapshot()
	if len(anchors) != 1 || anchors[0] == "" {
		t.Fatalf("expected one turn anchor, got %v", anchors)
	}
	if !detached {
		t.Fatal("hot detach must detach the driver")
	}
	if closed {
		t.Fatal("hot detach must not close (kill) the driver process")
	}
	// The persisted actor PID and active turn survive for re-attach.
	actor, err := db.Actor(waitCtx, task.ID, store.LeadActorID(task.ID))
	if err != nil || actor.PID != 4242 || actor.ProcessStartTime != "boot-4242" || actor.State != store.ActorRunning {
		t.Fatalf("persisted actor after hot detach: %+v (%v)", actor, err)
	}
	if _, err := db.ActiveActorTurn(waitCtx, task.ID, actor.ID); err != nil {
		t.Fatalf("active turn was finished by hot detach: %v", err)
	}
	// The raw log stays on disk for the next daemon.
	turn, err := db.ActiveActorTurn(waitCtx, task.ID, actor.ID)
	if err != nil || turn.LogPath == "" {
		t.Fatalf("turn log path missing: %v", err)
	}
	if _, err := os.Stat(turn.LogPath); err != nil {
		t.Fatalf("raw log missing after hot detach: %v", err)
	}
}

// persistRunningLead creates an idle Lead actor and starts (and logs) an
// active turn, as a previous daemon would have left it.
func persistRunningLead(t *testing.T, db *store.Store, task store.Task, repo config.Repo, root string) (store.Actor, string) {
	t.Helper()
	actor := newLeadActor(task.ID, repo, filepath.Join(root, "lead-sessions"), Workspace{Dir: root, BaseSHA: "lead-base"})
	var logPath string
	err := db.Change(t.Context(), func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
		return tx.StartActorTurn(&turn, func(t *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(filepath.Join(root, "logs"), task, actor, t, "seed")
			if err != nil {
				return err
			}
			logPath = t.LogPath
			return log.Close()
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if logPath == "" {
		t.Fatal("active turn has no log path")
	}
	return actor, logPath
}

func TestDetachedAdoptsActiveTurnAndFinishesThroughStateMachine(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	actor, logPath := persistRunningLead(t, db, task, repo, root)
	if err := os.WriteFile(logPath, []byte("{\"seq\":1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lead := newMockDetached()
	var attachedMu sync.Mutex
	var attachedMeta shim.Meta
	var attachedAnchor string
	snapshotAttached := func() (shim.Meta, string) {
		attachedMu.Lock()
		defer attachedMu.Unlock()
		return attachedMeta, attachedAnchor
	}
	readyCalls := 0
	var readyErr error
	cfg := detachedConfig(db, task, repo, root, detachedReady(t, &readyCalls, &readyErr))
	cfg.Detached = &DetachedSessions{Attach: func(_ context.Context, _ SessionConfig, meta shim.Meta, anchor string) (DetachableSession, error) {
		lead.mu.Lock()
		lead.attached.meta, lead.attached.anchor, lead.attached.ok = meta, anchor, true
		lead.mu.Unlock()
		attachedMu.Lock()
		attachedMeta, attachedAnchor = meta, anchor
		attachedMu.Unlock()
		return lead, nil
	}}
	cfg.Adopted = map[string]shim.Meta{actor.ID: {TaskID: task.ID, ActorID: actor.ID, Role: "lead"}}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()

	// Attach must reuse the persisted turn anchor without starting a new
	// turn: no Start, no prompt.
	deadline := time.Now().Add(2 * time.Second)
	for {
		meta, _ := snapshotAttached()
		if meta.ActorID == actor.ID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("adopted lead was never attached")
		}
		time.Sleep(5 * time.Millisecond)
	}
	turn, err := db.ActiveActorTurn(baseCtx, task.ID, actor.ID)
	if err != nil {
		t.Fatalf("adopted turn lost: %v", err)
	}
	_, anchor := snapshotAttached()
	if anchor == "" || anchor != turnAnchor(&turn) {
		t.Fatalf("active attach used anchor %q, want %q", anchor, turnAnchor(&turn))
	}
	select {
	case prompt := <-lead.initial:
		t.Fatalf("adopted live lead received a fake turn prompt %q", prompt)
	case <-time.After(50 * time.Millisecond):
	}
	pending, err := db.PendingActorMessages(baseCtx, task.ID, actor.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("adopted live lead was nudged: %v %v", pending, err)
	}

	// Replay of the finished turn arrives through the driver event stream
	// and flows through the existing state machine.
	lead.mu.Lock()
	lead.events <- SessionEvent{Kind: SessionTurnFinished, leadSubmission: doneVerdict(), Model: "codex-actual", Usage: Usage{In: 5, Out: 1}}
	lead.mu.Unlock()
	out := nextValue(t, baseCtx, exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" || out.outcome.Verdict.Summary != "shipped" {
		t.Fatalf("controller exit %+v", out)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "{\"seq\":1}") {
		t.Fatalf("adoption truncated the existing raw log: %q", string(data))
	}
	refreshed, err := db.Actor(baseCtx, task.ID, actor.ID)
	if err != nil || refreshed.State != store.ActorIdle || refreshed.Model != "codex-actual" {
		t.Fatalf("actor after adoption finish: %+v (%v)", refreshed, err)
	}
	projected, err := db.Run(baseCtx, task.ID, turn.ID)
	if err != nil || projected.ActorID != actor.ID || projected.Status != "done" || projected.Model != "codex-actual" {
		t.Fatalf("adopted turn history = %+v, err = %v", projected, err)
	}
	if readyCalls != 1 || readyErr != nil {
		t.Fatalf("ready fired %d times with error %v", readyCalls, readyErr)
	}
}

func TestDetachedAdoptsIdleActorWithoutNewTurn(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	worker := store.Actor{
		ID: "w-adopted", TaskID: task.ID, Role: "worker", Label: "carried",
		Backend: repo.Roles.Worker.Backend, Model: repo.Roles.Worker.Model,
		SessionDir:   filepath.Join(root, "sessions", task.ID, "w-adopted"),
		WorktreePath: filepath.Join(root, "w-adopted"), BaseSHA: "frozen-base", State: store.ActorIdle,
	}
	if err := os.Mkdir(worker.WorktreePath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error { return tx.CreateActor(&worker) }); err != nil {
		t.Fatal(err)
	}
	lead := newMockDetached()
	wdrv := newMockDetached()
	attached := make(chan string, 1)
	cfg := detachedConfig(db, task, repo, root, func(error) {})
	cfg.Detached = &DetachedSessions{
		New: func(ShimIdentity) DetachableSession { return lead },
		Attach: func(_ context.Context, _ SessionConfig, _ shim.Meta, anchor string) (DetachableSession, error) {
			attached <- anchor
			return wdrv, nil
		},
	}
	cfg.Adopted = map[string]shim.Meta{worker.ID: {TaskID: task.ID, ActorID: worker.ID, Role: "worker"}}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()

	// Idle attach must not start a turn and must carry an empty anchor.
	workerAnchor := nextValue(t, baseCtx, attached)
	if workerAnchor != "" {
		t.Fatalf("idle attach used anchor %q", workerAnchor)
	}
	if _, err := db.ActiveActorTurn(baseCtx, task.ID, worker.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("idle adoption started a turn: %v", err)
	}
	select {
	case prompt := <-wdrv.initial:
		t.Fatalf("idle adopted worker received an unexpected prompt %q", prompt)
	case <-time.After(50 * time.Millisecond):
	}
	// The fresh Lead turn runs through Detached.New alongside the adopted
	// worker.
	if prompt := nextValue(t, baseCtx, lead.initial); !ordinaryFixturePrompt(prompt) {
		t.Fatalf("unexpected lead prompt %q", prompt)
	}

	// Steering the adopted idle worker reuses the attached driver: the new
	// turn is anchored on it without a fresh Start.
	if _, err := c.Send(baseCtx, worker.ID, "continue carried work", false); err != nil {
		t.Fatalf("steer adopted worker: %v", err)
	}
	prompt := nextValue(t, baseCtx, wdrv.initial)
	if prompt != "continue carried work" {
		t.Fatalf("unexpected steer prompt %q", prompt)
	}
	turn, err := db.ActiveActorTurn(baseCtx, task.ID, worker.ID)
	if err != nil {
		t.Fatalf("steered turn missing: %v", err)
	}
	anchors, _, _ := wdrv.snapshot()
	if len(anchors) != 1 || anchors[0] != turnAnchor(&turn) {
		t.Fatalf("worker anchors %v, want [%q] (attach itself never calls SetTurnAnchor)", anchors, turnAnchor(&turn))
	}
	wdrv.finish(t, "worker done text")
	// The running Lead receives the worker result as a steer.
	nextValue(t, baseCtx, lead.steers)

	lead.finish(t, doneVerdict())
	out := nextValue(t, baseCtx, exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit %+v", out)
	}
}

func TestDetachedPartialAdoptionFailsWithoutKillingProcesses(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	baseCtx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(errors.New("test finished")) })

	worker := store.Actor{
		ID: "w-adopted", TaskID: task.ID, Role: "worker", Label: "carried",
		Backend: repo.Roles.Worker.Backend, Model: repo.Roles.Worker.Model,
		SessionDir:   filepath.Join(root, "sessions", task.ID, "w-adopted"),
		WorktreePath: filepath.Join(root, "w-adopted"), BaseSHA: "frozen-base", State: store.ActorIdle,
	}
	if err := os.Mkdir(worker.WorktreePath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error { return tx.CreateActor(&worker) }); err != nil {
		t.Fatal(err)
	}
	lead := newMockDetached()
	wdrv := newMockDetached()
	var readyCalls int
	var readyErr error
	cfg := detachedConfig(db, task, repo, root, detachedReady(t, &readyCalls, &readyErr))
	cfg.Detached = &DetachedSessions{
		New: func(ShimIdentity) DetachableSession { return lead },
		Attach: func(_ context.Context, _ SessionConfig, meta shim.Meta, _ string) (DetachableSession, error) {
			if meta.ActorID == worker.ID {
				return wdrv, nil
			}
			return nil, errors.New("shim socket unreachable")
		},
	}
	// The ghost meta has no matching persisted actor: adoption must fail
	// after the worker was already attached.
	cfg.Adopted = map[string]shim.Meta{
		worker.ID: {TaskID: task.ID, ActorID: worker.ID, Role: "worker"},
		"w-ghost": {TaskID: task.ID, ActorID: "w-ghost", Role: "worker"},
	}
	c := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := c.Run(baseCtx); exit <- controllerExit{result, err} }()

	out := nextValue(t, baseCtx, exit)
	if out.err == nil {
		t.Fatal("partial adoption must fail the controller run")
	}
	if readyCalls != 1 || readyErr == nil {
		t.Fatalf("ready fired %d times with error %v", readyCalls, readyErr)
	}
	if !errors.Is(readyErr, out.err) && !strings.Contains(out.err.Error(), "w-ghost") {
		t.Fatalf("ready error %v does not carry the original cause %v", readyErr, out.err)
	}
	// The already attached worker was detached, never killed.
	_, detached, closed := wdrv.snapshot()
	if !detached || closed {
		t.Fatalf("partial adoption must detach (not close) attached drivers: detached=%v closed=%v", detached, closed)
	}
	// The persisted actor stays untouched for the next daemon.
	refreshed, err := db.Actor(baseCtx, task.ID, worker.ID)
	if err != nil || refreshed.State != store.ActorIdle {
		t.Fatalf("worker actor disturbed by failed adoption: %+v (%v)", refreshed, err)
	}
	if _, err := db.ActiveActorTurn(baseCtx, task.ID, worker.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed adoption started a turn: %v", err)
	}
}
