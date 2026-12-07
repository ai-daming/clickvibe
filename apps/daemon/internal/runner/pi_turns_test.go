package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func mockPiWorkerSessions(t *testing.T, turns *PiTurns) *DetachedSessions {
	t.Helper()
	t.Setenv("CV_MOCK_AGENT", "pi")
	t.Setenv("CV_MOCK_PI_ABORT_SETTLES", "1")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	shimtest.RegisterRuntime(t, root)
	ds := NewDetachedSessions(CLI{PiTurns: turns}, root, bin)
	newSession := ds.New
	ds.New = func(id ShimIdentity) DetachableSession {
		if id.Role == "lead" {
			return newMockDetached()
		}
		d := newSession(id).(*stdioDriver)
		d.transport.childPath = bin
		d.transport.childArgs = []string{}
		return d
	}
	return ds
}

func TestPiTurnsAcrossDetachedWorkerControllers(t *testing.T) {
	ds := mockPiWorkerSessions(t, NewPiTurns(1))
	a, _, _ := startPiWorkerController(t, ds)
	b, db, task := startPiWorkerController(t, ds)

	active := spawnPiWorker(t, a, "active")
	waitPiWireCount(t, active.WorktreePath, "prompt", 1)

	queued := spawnPiWorker(t, b, "queued")
	waitPiWorkerAction(t, b, queued.WorkerID, errPiAdmission.Error())
	if got := piWireCount(queued.WorktreePath, "prompt"); got != 0 {
		t.Fatalf("queued worker sent %d prompts", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stopped, err := b.Abort(ctx, queued.WorkerID)
	if err != nil || stopped.State != store.ActorFailed {
		t.Fatalf("abort queued: %+v, %v", stopped, err)
	}
	if got := piWireCount(queued.WorktreePath, "abort"); got != 0 {
		t.Fatalf("queued worker sent %d abort RPCs", got)
	}

	next := spawnPiWorker(t, b, "next")
	waitPiWorkerAction(t, b, next.WorkerID, errPiAdmission.Error())
	if _, err := a.Abort(ctx, active.WorkerID); err != nil {
		t.Fatal(err)
	}
	waitPiWireCount(t, active.WorktreePath, "abort", 1)
	waitPiWireCount(t, next.WorktreePath, "prompt", 1)
	if got := piWireCount(queued.WorktreePath, "prompt"); got != 0 {
		t.Fatalf("cancelled worker acquired a slot later: %d prompts", got)
	}

	handoff := spawnPiWorker(t, b, "handoff")
	waitPiWorkerAction(t, b, handoff.WorkerID, errPiAdmission.Error())
	if err := (&Engine{Detached: ds}).QuiesceActors(ctx); err != nil {
		t.Fatal(err)
	}
	if got := piWireCount(handoff.WorktreePath, "prompt"); got != 0 {
		t.Fatalf("quiesce dispatched %d prompts for a queued Worker", got)
	}
	actor, err := db.Actor(ctx, task.ID, handoff.WorkerID)
	if err != nil || actor.State != store.ActorIdle {
		t.Fatalf("handoff actor = %+v, err = %v", actor, err)
	}
	messages, err := db.PendingActorMessages(ctx, task.ID, handoff.WorkerID)
	if err != nil || len(messages) != 1 || !strings.Contains(string(messages[0].Payload), "handoff assignment") {
		t.Fatalf("queued assignment after quiesce = %+v, err = %v", messages, err)
	}
}

func startPiWorkerController(t *testing.T, ds *DetachedSessions) (*TaskController, *store.Store, store.Task) {
	t.Helper()
	db, task, repo, root := newDetachedStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan error, 1)
	cfg := detachedConfig(db, task, repo, root, func(err error) { ready <- err })
	cfg.Detached = ds
	c := NewTaskController(cfg)
	exit := make(chan error, 1)
	go func() { _, err := c.Run(ctx); exit <- err }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-exit:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		case <-time.After(8 * time.Second):
			t.Error("controller did not shut down")
		}
	})
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("controller did not become ready")
	}
	return c, db, task
}

func spawnPiWorker(t *testing.T, c *TaskController, label string) WorkerStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	status, err := c.Spawn(ctx, WorkerSpec{Label: label, Prompt: label + " assignment", TargetFiles: []string{label}})
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func waitPiWorkerAction(t *testing.T, c *TaskController, id, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		status, err := c.Status(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if status.LastAction == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("worker %s did not report %q", id, want)
}

func piWireCount(workdir, kind string) int {
	data, _ := os.ReadFile(filepath.Join(workdir, "mock-agent.log"))
	return strings.Count(string(data), `"type":"`+kind+`"`)
}

func waitPiWireCount(t *testing.T, workdir, kind string, want int) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		if piWireCount(workdir, kind) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s writes = %d, want %d", kind, piWireCount(workdir, kind), want)
}

func TestPiTurnsAdoptLiveWithoutReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	first := mockPiWorkerSessions(t, NewPiTurns(1))
	cfg := mockSessionConfig(t)
	d := first.New(ShimIdentity{TaskID: "old", ActorID: "worker-1", Role: "worker"})
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	d.SetTurnAnchor("old-turn")
	if err := d.Send(ctx, "hold", SendSteer); err != nil {
		t.Fatal(err)
	}
	meta, _ := d.(*stdioDriver).detachedMeta()
	if err := d.Detach(); err != nil {
		t.Fatal(err)
	}

	turns := NewPiTurns(1)
	start := turns.PauseAdmission()
	ds := mockPiWorkerSessions(t, turns)
	adopted, err := ds.Attach(ctx, cfg, meta, "old-turn")
	if err != nil {
		t.Fatal(err)
	}
	defer adopted.Close()
	start()

	nextCfg := mockSessionConfig(t)
	next := ds.New(ShimIdentity{TaskID: "new", ActorID: "worker-2", Role: "worker"})
	defer next.Close()
	if err := next.Start(ctx, nextCfg); err != nil {
		t.Fatal(err)
	}
	// An expired wait must never write a prompt, even after the old
	// controller's turn eventually releases its slot.
	deadline, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	err = next.Send(deadline, "expired", SendSteer)
	stop()
	if !errors.Is(err, context.DeadlineExceeded) || piWireCount(nextCfg.WorkDir, "prompt") != 0 {
		t.Fatalf("admission deadline: %v", err)
	}
	collector := collectEvents(next.(*stdioDriver))
	queued := make(chan error, 1)
	go func() { queued <- next.Send(ctx, "hold", SendSteer) }()
	ev := collector.waitFor(t, SessionActivity, 3*time.Second)
	if ev.Trace.Type != "waiting" || piWireCount(cfg.WorkDir, "prompt") != 1 || piWireCount(nextCfg.WorkDir, "prompt") != 0 {
		t.Fatalf("bad attach/admission evidence: %+v", ev)
	}
	if err := adopted.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-queued:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if piWireCount(cfg.WorkDir, "prompt") != 1 || piWireCount(nextCfg.WorkDir, "prompt") != 1 {
		t.Fatal("unexpected prompt count across reattach")
	}
}

func TestPiTurnsDetachedExitKeepsSanitizedCauseAndReleasesSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ds := mockPiWorkerSessions(t, NewPiTurns(1))
	cfg := mockSessionConfig(t)
	d := ds.New(ShimIdentity{TaskID: "fixture", ActorID: "failed", Role: "worker"})
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	collector := collectEvents(d.(*stdioDriver))
	err := d.Send(ctx, "STDERR-EXIT", SendSteer)
	if err == nil || !strings.Contains(err.Error(), "401 authentication failed") || strings.Contains(err.Error(), "fixture-stderr-secret") {
		t.Fatalf("prompt error = %v", err)
	}
	if event := collector.waitFor(t, SessionTurnFinished, time.Second); event.Err == nil || strings.Contains(event.Err.Error(), "fixture-stderr-secret") {
		t.Fatalf("terminal error = %v", event.Err)
	}
	for _, ev := range collector.all() {
		if strings.Contains(ev.Trace.Action, "fixture-stderr-secret") {
			t.Fatal("stderr secret in status")
		}
	}
	next := ds.New(ShimIdentity{TaskID: "fixture", ActorID: "next", Role: "worker"})
	defer next.Close()
	if err := next.Start(ctx, mockSessionConfig(t)); err != nil {
		t.Fatal(err)
	}
	if err := next.Send(ctx, "SETTLE", SendSteer); err != nil {
		t.Fatal(err)
	}
}
