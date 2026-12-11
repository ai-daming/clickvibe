package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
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

	turns, err := db.ActorTurns(ctx, task.ID, queued.WorkerID)
	if err != nil || len(turns) != 1 || turns[0].Status != store.TurnAborted || !strings.Contains(turns[0].Summary, "aborted") {
		t.Fatalf("cancelled queued turn: %+v (%v)", turns, err)
	}
	if _, err := b.Abort(ctx, next.WorkerID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(ctx, queued.WorkerID, "fresh command after cancellation", false); err != nil {
		t.Fatal(err)
	}
	waitPiWireCount(t, queued.WorktreePath, "prompt", 1)
	wire, err := os.ReadFile(filepath.Join(queued.WorktreePath, "mock-agent.log"))
	if err != nil || !strings.Contains(string(wire), "fresh command after cancellation") || strings.Contains(string(wire), "queued assignment") {
		t.Fatalf("fresh dispatch replayed cancelled assignment or omitted new input: %s (%v)", wire, err)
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

func TestWorkerWaitingForPiSlotChecksHumanInputAtIssue(t *testing.T) {
	for _, action := range []string{"reply", "steer"} {
		t.Run(action, func(t *testing.T) { checkWorkerWaitingForPiSlotAfterHumanInput(t, action) })
	}
}

func checkWorkerWaitingForPiSlotAfterHumanInput(t *testing.T, action string) {
	t.Helper()
	turns := NewPiTurns(1)
	resume := turns.PauseAdmission()
	t.Cleanup(resume)
	c, db, task := startPiWorkerController(t, mockPiWorkerSessions(t, turns))
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	w := spawnPiWorker(t, c, "slot wait")
	waitPiWorkerAction(t, c, w.WorkerID, errPiAdmission.Error())
	chat, err := c.Talk(ctx, "", w.WorkerID, "keep-chat", "a separate conversation")
	if err != nil || chat.Delivery != talkDeliveryQueued {
		t.Fatalf("talk while waiting for Pi: %+v (%v)", chat, err)
	}
	h := &controllerHarness{ctx: ctx, db: db, task: task, c: c}
	h.apply(t, action, "Stop before the Pi slot opens")
	h.awaitLeadMailboxEmpty(t)
	leadTurn := h.lastTurn(t, store.LeadActorID(task.ID))
	resume()
	h.awaitActor(t, w.WorkerID, store.ActorIdle)
	waitPiWorkerAction(t, c, w.WorkerID, "worker_dispatch_deferred")
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		rows, err := db.PendingActorMessages(ctx, task.ID, w.WorkerID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 && rows[0].ID == chat.MessageID {
			break
		}
		nextValue(t, ctx, ticker.C)
	}
	if wire := piWireCount(w.WorktreePath, "prompt"); wire != 0 {
		t.Fatalf("stale Pi prompts=%d", wire)
	}
	rows, err := db.ListActorMessages(ctx, task.ID, 20)
	if err != nil || len(rows) != 3 || rows[0].ToActorID != w.WorkerID || rows[0].Status != "dropped" ||
		rows[1].ID != chat.MessageID || rows[1].Status != "pending" || rows[2].Status != "delivered" {
		t.Fatalf("Pi assignment, talk, and human input: %+v (%v)", rows, err)
	}
	if got := h.lastTurn(t, w.WorkerID); got.Status != store.TurnAborted {
		t.Fatalf("unissued Pi turn: %+v", got)
	}
	if _, err := c.Send(ctx, w.WorkerID, "fresh after slot admission", false); err != nil {
		t.Fatal(err)
	}
	waitPiWireCount(t, w.WorktreePath, "prompt", 1)
	wire, err := os.ReadFile(filepath.Join(w.WorktreePath, "mock-agent.log"))
	if err != nil || !strings.Contains(string(wire), "a separate conversation") ||
		!strings.Contains(string(wire), "fresh after slot admission") || strings.Contains(string(wire), "slot wait assignment") {
		t.Fatalf("Pi wire did not retain only the talk and fresh assignment: %s (%v)", wire, err)
	}
	if _, err := c.Abort(ctx, w.WorkerID); err != nil {
		t.Fatal(err)
	}
	var assignment struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rows[0].Payload, &assignment); err != nil {
		t.Fatal(err)
	}
	assertWorkerMailboxOrder(t, h, w.WorkerID, leadTurn.ID, assignment.Message, "fresh after slot admission")
	if rows, err := db.ActorTurns(ctx, task.ID, w.WorkerID); err != nil || len(rows) != 2 || piWireCount(w.WorktreePath, "prompt") != 1 {
		t.Fatalf("Worker turns=%d prompts=%d err=%v", len(rows), piWireCount(w.WorktreePath, "prompt"), err)
	}
	t.Log("Pi slot reopened after Lead receipt: stale wire prompts=0, fresh wire prompts=1, aborted pre-issue turns=1, total turns=2")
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

// newPiAdmissionDriver builds a bare Pi driver for exercising acquirePiTurn
// in-process, without a shim subprocess.
func newPiAdmissionDriver(turns *PiTurns) *stdioDriver {
	return newStdioDriver(CLI{PiTurns: turns}, SessionConfig{Role: config.Role{Backend: "pi"}}, piProtocol{})
}

// waitPiWaitingAnnounce waits until an acquire visibly announced that it is
// parked waiting for "waiting for daemon Pi turn slot".
func waitPiWaitingAnnounce(t *testing.T, d *stdioDriver) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		d.queueMu.Lock()
		waiting := len(d.queue) > 0
		d.queueMu.Unlock()
		if waiting {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("acquire never announced the Pi slot wait")
}

func piTurnsState(t *testing.T, p *PiTurns) (limit, active int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit, p.active
}

// piAdmissionOutcome carries one acquirePiTurn result from its attempt
// goroutine to the test.
type piAdmissionOutcome struct {
	release func()
	err     error
}

func startPiAdmission(ctx context.Context, d *stdioDriver) <-chan piAdmissionOutcome {
	outcomes := make(chan piAdmissionOutcome, 1)
	go func() {
		release, err := d.acquirePiTurn(ctx)
		outcomes <- piAdmissionOutcome{release: release, err: err}
	}()
	return outcomes
}

func wantPiAdmitted(t *testing.T, outcomes <-chan piAdmissionOutcome) piAdmissionOutcome {
	t.Helper()
	select {
	case out := <-outcomes:
		if out.err != nil {
			t.Fatal(out.err)
		}
		return out
	case <-time.After(3 * time.Second):
		t.Fatal("turn was not admitted")
		return piAdmissionOutcome{}
	}
}

func wantPiWaiting(t *testing.T, d *stdioDriver, outcomes <-chan piAdmissionOutcome) {
	t.Helper()
	waitPiWaitingAnnounce(t, d)
	select {
	case out := <-outcomes:
		t.Fatalf("turn admitted while over the limit: admitted=%v err=%v", out.release != nil, out.err)
	default:
	}
}

// wantPiStillWaiting gives a parked waiter a bounded window to react to a
// wake and confirms it still was not admitted (gate still closed).
func wantPiStillWaiting(t *testing.T, outcomes <-chan piAdmissionOutcome) {
	t.Helper()
	select {
	case out := <-outcomes:
		t.Fatalf("turn admitted while at or over the limit: admitted=%v err=%v", out.release != nil, out.err)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestPiTurnsSetLimitResizesAdmission drives the production acquirePiTurn
// path on bare drivers: 2 slots, queue at 4, resize up admits the queue,
// resize down parks a new waiter until active falls strictly below 2.
func TestPiTurnsSetLimitResizesAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	turns := NewPiTurns(2)
	drivers := make([]*stdioDriver, 5)
	for i := range drivers {
		drivers[i] = newPiAdmissionDriver(turns)
	}
	outcomes := make([]<-chan piAdmissionOutcome, len(drivers))
	// Each admitted slot is released exactly once: manual calls during the
	// scenario and the deferred cleanup share one sync.OnceFunc per slot.
	var releases [5]func()
	track := func(i int, out piAdmissionOutcome) func() {
		releases[i] = sync.OnceFunc(func() {
			if out.release != nil {
				out.release()
			}
		})
		return releases[i]
	}

	for i := range drivers[:2] {
		outcomes[i] = startPiAdmission(ctx, drivers[i])
	}
	defer track(0, wantPiAdmitted(t, outcomes[0]))()
	defer track(1, wantPiAdmitted(t, outcomes[1]))()

	for i := 2; i < 4; i++ {
		outcomes[i] = startPiAdmission(ctx, drivers[i])
		wantPiWaiting(t, drivers[i], outcomes[i])
	}

	turns.SetLimit(4)
	defer track(3, wantPiAdmitted(t, outcomes[3]))()
	defer track(2, wantPiAdmitted(t, outcomes[2]))()
	if limit, active := piTurnsState(t, turns); limit != 4 || active != 4 {
		t.Fatalf("after increase limit=%d active=%d, want 4/4", limit, active)
	}

	turns.SetLimit(2)
	if limit, active := piTurnsState(t, turns); limit != 2 || active != 4 {
		t.Fatalf("after downgrade limit=%d active=%d, want 2/4 (no active turn cancelled)", limit, active)
	}
	outcomes[4] = startPiAdmission(ctx, drivers[4])
	wantPiWaiting(t, drivers[4], outcomes[4])

	releases[0]()
	if _, active := piTurnsState(t, turns); active != 3 {
		t.Fatalf("active turns after first release = %d, want 3", active)
	}
	wantPiStillWaiting(t, outcomes[4])
	releases[1]()
	if _, active := piTurnsState(t, turns); active != 2 {
		t.Fatalf("active turns after second release = %d, want 2", active)
	}
	wantPiStillWaiting(t, outcomes[4])

	releases[2]()
	defer track(4, wantPiAdmitted(t, outcomes[4]))()
	if limit, active := piTurnsState(t, turns); limit != 2 || active != 2 {
		t.Fatalf("after readmission limit=%d active=%d, want 2/2", limit, active)
	}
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
