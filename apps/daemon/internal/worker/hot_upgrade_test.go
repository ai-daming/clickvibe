package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
	"github.com/google/uuid"
)

type countingControl struct {
	workerControl
	spawns atomic.Int32
	result runner.WorkerStatus
}

func (c *countingControl) List(context.Context) ([]runner.WorkerStatus, error) {
	return nil, nil
}

func (c *countingControl) Spawn(context.Context, runner.WorkerSpec) (runner.WorkerStatus, error) {
	c.spawns.Add(1)
	return c.result, nil
}

func newTestManager(t *testing.T, stateDir string) *Manager {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	manager, err := Listen(context.Background(), Options{Store: db, LogRoot: root, StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	return manager
}

func TestManagerRestartKeepsEndpointTokenAliasAndDeduplicates(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	wsRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := runner.Workspace{Dir: filepath.Join(wsRoot, "issue-1")}
	task := store.Task{ID: "t-hotupgrade", Repo: "repo"}
	ctx := context.Background()
	id := uuid.NewString()
	req := Request{Op: "spawn", Label: "implementation", Prompt: "do it", RequestID: id}

	first := newTestManager(t, stateDir)
	ctrl := &countingControl{result: runner.WorkerStatus{State: "running"}}
	env1, cleanup1, err := first.taskEnvironment(ctx, task, ws, ctrl)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range env1 {
		t.Setenv(k, v)
	}
	// Transport: socket.
	resp, err := post(ctx, req)
	if err != nil || len(resp.Results) != 1 {
		t.Fatalf("socket post: %+v %v", resp, err)
	}
	if resp.Results[0].State != "running" {
		t.Fatalf("unexpected result %+v", resp.Results[0])
	}
	// Transport switch: same ID over the mailbox must not re-run.
	t.Setenv(envSocket, "")
	if resp2, err := post(ctx, req); err != nil || len(resp2.Results) != 1 || resp2.Results[0].State != "running" {
		t.Fatalf("mailbox replay: %+v %v", resp2, err)
	}
	if env1[envSocket] == "" || env1[envEndpoint] == "" {
		t.Fatal("socket or mailbox endpoint missing from environment")
	}
	if info, err := os.Lstat(filepath.Join(stateDir, "runtime", "bin", "cv-worker")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("stable alias missing: %v", err)
	}
	tokenPath := filepath.Join(stateDir, "runtime", "tasks", taskHash(task.ID), "worker.token")
	info, err := os.Stat(tokenPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode: %v %v", info, err)
	}
	if n := ctrl.spawns.Load(); n != 1 {
		t.Fatalf("first manager dispatched %d times", n)
	}
	c1 := cleanup1
	c1()
	first.Close()

	// Restart with the same StateDir: endpoint paths, token, and alias are
	// stable, and the same request ID replays the stored outcome.
	second := newTestManager(t, stateDir)
	ctrl2 := &countingControl{}
	env2, cleanup2, err := second.taskEnvironment(ctx, task, ws, ctrl2)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if env2[envSocket] != env1[envSocket] || env2[envEndpoint] != env1[envEndpoint] {
		t.Fatalf("endpoints changed across restart: %s -> %s / %s -> %s", env1[envSocket], env2[envSocket], env1[envEndpoint], env2[envEndpoint])
	}
	if env2[envToken] != env1[envToken] {
		t.Fatal("worker context token changed across restart")
	}
	for k, v := range env2 {
		t.Setenv(k, v)
	}
	if resp3, err := post(ctx, req); err != nil || len(resp3.Results) != 1 || resp3.Results[0].State != "running" {
		t.Fatalf("post-restart replay: %+v %v", resp3, err)
	}
	if n := ctrl2.spawns.Load(); n != 0 {
		t.Fatalf("duplicate dispatch after restart: %d", n)
	}
}

func TestPostFallsBackToMailboxOnSocketPermissionError(t *testing.T) {
	original := dialUnix
	dialUnix = func(context.Context, string) (net.Conn, error) {
		return nil, &os.PathError{Op: "dial", Path: "sock", Err: syscall.EACCES}
	}
	t.Cleanup(func() { dialUnix = original })
	dir := testMailbox(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveMailbox(ctx, dir, taskAuthorization{lead: "tok"}, func(_ context.Context, _ string, req Request) (Response, error) {
			return Response{Results: []runner.WorkerStatus{{WorkerID: "w-1"}}}, nil
		})
	}()
	t.Setenv(envEndpoint, dir)
	t.Setenv(envToken, "tok")
	t.Setenv(envSocket, filepath.Join(t.TempDir(), "missing.sock"))
	resp, err := post(ctx, Request{Op: "list"})
	if err != nil || len(resp.Results) != 1 {
		t.Fatalf("mailbox fallback: %+v %v", resp, err)
	}
	cancel()
	if err := <-serveErr; err != nil {
		t.Fatal(err)
	}
}

func TestPostRetriesSocketAndReportsUnknownOutcomeAfterSend(t *testing.T) {
	// The socket must be bindable whatever TMPDIR is: agents run with
	// managed task temp dirs longer than the kernel's sun_path limit.
	path := filepath.Join(shimtest.ShortSocketRoot(t), "s.sock")
	listener, err := sysproc.ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	// Accept connections but never answer: a request can be written while
	// the response never arrives.
	go listener.Accept()
	t.Cleanup(func() { listener.Close() })
	t.Setenv(envToken, "tok")
	t.Setenv(envSocket, path)
	t.Setenv(envEndpoint, "") // no mailbox fallback
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	// A mutation with a stable request ID: once its bytes were sent the
	// outcome is unknowable, unlike a replayable pure read.
	_, err = post(ctx, Request{Op: "send", WorkerID: "w-1", Prompt: "steer"})
	if err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatalf("expected unknown-outcome error, got %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("underlying deadline cause not preserved: %v", err)
	}
}

func TestGateOrphanPendingMismatchAndReplay(t *testing.T) {
	manager := newTestManager(t, filepath.Join(t.TempDir(), "state"))
	journal := manager.journalFor("t-gate")
	if err := os.MkdirAll(journal.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	req := Request{Op: "send", WorkerID: "w-1", Prompt: "hello"}
	id := uuid.NewString()
	var runs atomic.Int32
	run := func(context.Context) (Response, error) {
		runs.Add(1)
		return Response{Results: []runner.WorkerStatus{{WorkerID: "w-1"}}}, nil
	}
	// Orphan pending record from a previous process for a different payload.
	if err := journal.writePending(pendingRecord{RequestID: id, Payload: "cafebabe", Op: "send"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.gate(ctx, journal, id, "", req, run); err == nil || !strings.Contains(err.Error(), "different command") {
		t.Fatalf("payload mismatch not rejected: %v", err)
	}
	// Orphan pending for the same payload: actionable uncertainty, no run.
	if err := os.Remove(journal.pendingPath(id)); err != nil {
		t.Fatal(err)
	}
	if err := journal.writePending(pendingRecord{RequestID: id, Payload: hashRequest(req), Op: "send"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.gate(ctx, journal, id, "", req, run); err == nil || !strings.Contains(err.Error(), "outcome unknown") {
		t.Fatalf("orphan pending not reported as uncertain: %v", err)
	}
	if runs.Load() != 0 {
		t.Fatalf("dispatch ran despite pending record")
	}
	// Completed record replays without executing.
	if err := journal.finishPending(id, doneRecord{Payload: hashRequest(req), Response: Response{Results: []runner.WorkerStatus{{WorkerID: "w-1"}}}}); err != nil {
		t.Fatal(err)
	}
	resp, err := manager.gate(ctx, journal, id, "", req, run)
	if err != nil || len(resp.Results) != 1 || runs.Load() != 0 {
		t.Fatalf("replay: %+v %v runs=%d", resp, err, runs.Load())
	}
}

func TestGateCancellationAfterDispatchReturnsUncertainty(t *testing.T) {
	manager := newTestManager(t, filepath.Join(t.TempDir(), "state"))
	journal := manager.journalFor("t-cancel")
	if err := os.MkdirAll(journal.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	req := Request{Op: "abort", WorkerID: "w-1"}
	var runs atomic.Int32
	run := func(ctx context.Context) (Response, error) {
		runs.Add(1)
		<-ctx.Done()
		return Response{}, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := manager.gate(ctx, journal, id, "", req, run)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "outcome unknown") || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error: %v", err)
	}
	// The same ID is refused without executing again.
	if _, err := manager.gate(context.Background(), journal, id, "", req, run); err == nil || !strings.Contains(err.Error(), "outcome unknown") {
		t.Fatalf("pending record not honored: %v", err)
	}
	if runs.Load() != 1 {
		t.Fatalf("dispatch ran %d times", runs.Load())
	}
}

func TestErrorMessagesNeverExposeToken(t *testing.T) {
	dir := testMailbox(t)
	token := "9f8c1d7beehive-secret-token"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveMailbox(ctx, dir, taskAuthorization{lead: token}, func(context.Context, string, Request) (Response, error) {
			return Response{}, errors.New("spawn failed near " + token + " and " + token + " again")
		})
	}()
	resp, err := postTo(ctx, dir, token, Request{Op: "spawn", Label: "x", Prompt: "y"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Error == "" || strings.Contains(resp.Error, token) {
		t.Fatalf("token leaked in error message: %q", resp.Error)
	}
	cancel()
	if err := <-serveErr; err != nil {
		t.Fatal(err)
	}
}

func TestTaskEnvironmentWithLongStateDirPath(t *testing.T) {
	deep := filepath.Join(t.TempDir(), strings.Repeat("level/", 25))
	manager := newTestManager(t, deep)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := runner.Workspace{Dir: filepath.Join(root, "issue-1")}
	env, cleanup, err := manager.taskEnvironment(context.Background(), store.Task{ID: "t-long"}, ws, &countingControl{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if env[envSocket] == "" {
		t.Fatal("socket endpoint missing for long state dir")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := post(ctx, Request{Op: "list"})
	if err != nil || len(resp.Results) != 0 {
		t.Fatalf("list over socket with long path: %+v %v", resp, err)
	}
}

func TestDrainRejectsNewWorkAndWaitsForAcceptedDispatch(t *testing.T) {
	manager := newTestManager(t, "")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := runner.Workspace{Dir: filepath.Join(root, "issue-1")}
	ctrl := &countingControl{}
	ctx := context.Background()
	if _, cleanupEnv, err := manager.taskEnvironment(ctx, store.Task{ID: "t-drain"}, ws, ctrl); err != nil {
		t.Fatal(err)
	} else {
		if err := cleanupEnv(); err != nil {
			t.Fatal(err)
		}
	}
	journal := manager.journalFor("t-drain")
	release := make(chan struct{})
	started := make(chan struct{})
	id := uuid.NewString()
	req := Request{Op: "spawn", Label: "x", Prompt: "y"}
	run := func(context.Context) (Response, error) {
		close(started)
		<-release
		return Response{}, nil
	}
	go func() {
		manager.gate(ctx, journal, id, "", req, run)
	}()
	<-started
	drained := make(chan error, 1)
	go func() { drained <- manager.Drain(ctx) }()
	// New work is rejected while draining; wait for the drain flag to be
	// observed so the goroutine scheduling cannot race this check.
	drainDeadline := time.Now().Add(2 * time.Second)
	for {
		var err error
		if _, _, err = manager.taskEnvironment(ctx, store.Task{ID: "t-new"}, ws, ctrl); err != nil {
			break
		}
		if time.Now().After(drainDeadline) {
			t.Fatal("task endpoint accepted during drain")
		}
		time.Sleep(time.Millisecond)
	}
	// A not-yet-admitted request gets a retryable busy outcome instead of
	// executing.
	busy, err := manager.gate(ctx, journal, uuid.NewString(), "", req, run)
	if err != nil || !busy.Retryable || busy.Error == "" {
		t.Fatalf("busy outcome during drain: %+v %v", busy, err)
	}
	// Drain only completes once the accepted dispatch finishes.
	select {
	case err := <-drained:
		t.Fatalf("drain finished before dispatch: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-drained; err != nil {
		t.Fatalf("drain: %v", err)
	}
}

func TestGateConcurrentDuplicatesShareOneExecution(t *testing.T) {
	manager := newTestManager(t, filepath.Join(t.TempDir(), "state"))
	journal := manager.journalFor("t-dup")
	if err := os.MkdirAll(journal.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	req := Request{Op: "send", WorkerID: "w-1", Prompt: "hello"}
	token := "gate-token-value"
	var runs atomic.Int32
	release := make(chan struct{})
	run := func(context.Context) (Response, error) {
		runs.Add(1)
		<-release
		return Response{}, errors.New("send failed near " + token)
	}
	const waiters = 4
	results := make(chan Response, waiters)
	for i := 0; i < waiters; i++ {
		go func() {
			resp, _ := manager.gate(context.Background(), journal, id, token, req, run)
			results <- resp
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wantError := "send failed near [redacted]"
	for i := 0; i < waiters; i++ {
		resp := <-results
		if resp.Error != wantError {
			t.Fatalf("waiter got %q, want %q", resp.Error, wantError)
		}
	}
	if runs.Load() != 1 {
		t.Fatalf("dispatch ran %d times", runs.Load())
	}
	// The completed record replays the same redacted error without running.
	resp, err := manager.gate(context.Background(), journal, id, token, req, run)
	if err != nil || resp.Error != wantError || runs.Load() != 1 {
		t.Fatalf("replay: %+v %v runs=%d", resp, err, runs.Load())
	}
	if strings.Contains(resp.Error, token) {
		t.Fatal("token leaked through the journal")
	}
}

func TestCleanupTaskTerminalOnlyAndIdempotent(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	manager := newTestManager(t, stateDir)
	ctx := context.Background()
	pending := store.Task{ID: "t-live", State: store.Running}
	if err := manager.CleanupTask(ctx, pending); err != nil {
		t.Fatalf("nonterminal cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "runtime", "tasks", taskHash(pending.ID))); !os.IsNotExist(err) {
		t.Fatalf("nonterminal task dir should not exist yet: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "runtime", "tasks", taskHash("t-keep")), 0o700); err != nil {
		t.Fatal(err)
	}
	terminal := store.Task{ID: "t-done", State: store.Merged}
	if err := os.MkdirAll(filepath.Join(stateDir, "runtime", "tasks", taskHash(terminal.ID)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := manager.CleanupTask(ctx, terminal); err != nil {
		t.Fatalf("terminal cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "runtime", "tasks", taskHash(terminal.ID))); !os.IsNotExist(err) {
		t.Fatalf("terminal task dir not removed: %v", err)
	}
	// Idempotent: repeating a terminal cleanup of a missing dir succeeds.
	if err := manager.CleanupTask(ctx, terminal); err != nil {
		t.Fatalf("repeat cleanup: %v", err)
	}
	// A registered endpoint preserves state even when terminal.
	terminalActive := store.Task{ID: "t-active", State: store.Merged}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env, cleanup, err := manager.taskEnvironment(ctx, terminalActive, runner.Workspace{Dir: filepath.Join(root, "issue-1")}, &countingControl{})
	if err != nil {
		t.Fatal(err)
	}
	_ = env
	if err := os.MkdirAll(filepath.Join(stateDir, "runtime", "tasks", taskHash(terminalActive.ID)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := manager.CleanupTask(ctx, terminalActive); err == nil {
		t.Fatal("cleanup of an active endpoint should fail")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "runtime", "tasks", taskHash(terminalActive.ID))); err != nil {
		t.Fatalf("active task dir was removed: %v", err)
	}
	cleanup()
}

func TestBaselineEnvelopeWithoutRequestIDUsesFileName(t *testing.T) {
	dir := testMailbox(t)
	root, err := openMailbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got atomic.Value
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveMailbox(ctx, dir, taskAuthorization{lead: "tok"}, func(_ context.Context, id string, _ Request) (Response, error) {
			got.Store(id)
			return Response{}, nil
		})
	}()
	id := uuid.NewString()
	request, _, reply := fileNames(id)
	data, _ := json.Marshal(requestEnvelope{Context: "tok", Request: Request{Op: "status"}})
	if err := writeAtomic(root, request, data); err != nil {
		t.Fatal(err)
	}
	waitForMailbox(t, ctx, func() bool {
		_, err := root.Lstat(reply)
		return err == nil
	})
	cancel()
	if err := <-serveErr; err != nil {
		t.Fatal(err)
	}
	if stored, _ := got.Load().(string); stored != id {
		t.Fatalf("baseline envelope derived id %q, want %q", stored, id)
	}
}

func TestPostClampsLongCallerDeadlineToRetryWindow(t *testing.T) {
	originalDial, originalWindow, originalBackoffs := dialUnix, retryWindow, postBackoffs
	dialUnix = func(context.Context, string) (net.Conn, error) {
		return nil, &os.PathError{Op: "dial", Path: "sock", Err: syscall.ENOENT}
	}
	retryWindow = 250 * time.Millisecond
	postBackoffs = []time.Duration{time.Millisecond}
	t.Cleanup(func() {
		dialUnix = originalDial
		retryWindow = originalWindow
		postBackoffs = originalBackoffs
	})
	t.Setenv(envToken, "tok")
	t.Setenv(envSocket, filepath.Join(t.TempDir(), "missing.sock"))
	t.Setenv(envEndpoint, "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	// A never-sent mutation stays a delivery failure, but the aggregate
	// budget is the retry window even with a much longer caller deadline.
	_, err := post(ctx, Request{Op: "spawn", Label: "x", Prompt: "y"})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("post ignored the retry window clamp: %v", elapsed)
	}
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "was not delivered") {
		t.Fatalf("clamped outcome: %v", err)
	}
}

// cancelRevealControl applies the mutation, then only returns after the
// task context is cancelled: the done record becomes durable while the
// response delivery is cancelled, leaving an unanswered stable claim.
type cancelRevealControl struct {
	workerControl
	dispatches atomic.Int32
	applied    chan struct{}
	result     runner.WorkerStatus
}

func (c *cancelRevealControl) Spawn(ctx context.Context, _ runner.WorkerSpec) (runner.WorkerStatus, error) {
	c.dispatches.Add(1)
	close(c.applied)
	// Hold the result until response delivery is cancelled: the gate then
	// records the exact result durably while the reply is never delivered.
	<-ctx.Done()
	return c.result, nil
}

func (c *cancelRevealControl) Send(ctx context.Context, _ string, _ string, _ bool) (runner.WorkerStatus, error) {
	return c.Spawn(ctx, runner.WorkerSpec{})
}

func TestDurableMailboxRetainsUnansweredClaimForReclaim(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	wsRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := runner.Workspace{Dir: filepath.Join(wsRoot, "issue-1")}
	task := store.Task{ID: "t-reclaim", Repo: "repo"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id := uuid.NewString()
	request, claim, reply := fileNames(id)
	want := runner.WorkerStatus{State: "running"}

	// First registration: the dispatch applies the mutation, then the
	// response delivery is cancelled, so the done record is durable while
	// the reply is never delivered and the claim is left unanswered.
	first := newTestManager(t, stateDir)
	ctrl1 := &cancelRevealControl{applied: make(chan struct{}), result: want}
	env1, cleanup1, err := first.taskEnvironment(ctx, task, ws, ctrl1)
	if err != nil {
		t.Fatal(err)
	}
	token, endpoint := env1[envToken], env1[envEndpoint]
	root, err := openMailbox(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	envData, err := json.Marshal(requestEnvelope{Context: token, Request: Request{Op: "send", RequestID: id, Prompt: "payload"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(root, request, envData); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctrl1.applied:
	case <-ctx.Done():
		t.Fatal("mutation was never applied")
	}
	// A same-ID queued duplicate must never overwrite the active claim.
	dupData, err := json.Marshal(requestEnvelope{Context: token, Request: Request{Op: "send", RequestID: id, Prompt: "evil"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(root, request, dupData); err != nil {
		t.Fatal(err)
	}
	waitForMailbox(t, ctx, func() bool {
		_, err := root.Lstat(request)
		return errors.Is(err, os.ErrNotExist)
	})
	cleanup1()
	if n := ctrl1.dispatches.Load(); n != 1 {
		t.Fatalf("first registration dispatched %d times", n)
	}
	journal := taskJournal{dir: filepath.Join(stateDir, "runtime", "tasks", taskHash(task.ID), "journal")}
	waitForMailbox(t, ctx, func() bool {
		_, found, err := journal.readDone(id)
		return err == nil && found
	})
	if _, err := root.Lstat(claim); err != nil {
		t.Fatalf("unresponded stable claim was removed: %v", err)
	}
	if _, err := root.Lstat(reply); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected reply: %v", err)
	}

	// Reclaim with a simultaneously queued same-ID file: the old claim and
	// its accepted payload must win over the new queued substitute.
	if err := writeAtomic(root, request, dupData); err != nil {
		t.Fatal(err)
	}
	if err := reclaimMailbox(endpoint, taskAuthorization{lead: token}); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Lstat(claim); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reclaimed claim still exists: %v", err)
	}
	data, err := readRegular(root, request, requestFileMax)
	if err != nil {
		t.Fatalf("claim was not reclaimed to its request name: %v", err)
	}
	var reclaimed requestEnvelope
	if err := json.Unmarshal(data, &reclaimed); err != nil {
		t.Fatal(err)
	}
	if reclaimed.Request.Prompt != "payload" {
		t.Fatalf("reclaim substituted the queued payload %q for the accepted claim", reclaimed.Request.Prompt)
	}

	// Second registration on the same durable journal: the stored result
	// must be replayed exactly, with no second execution of the mutation.
	second := newTestManager(t, stateDir)
	ctrl2 := &countingControl{result: want}
	env2, cleanup2, err := second.taskEnvironment(ctx, task, ws, ctrl2)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if env2[envToken] != token || env2[envEndpoint] != endpoint {
		t.Fatal("stable token or mailbox endpoint changed across restart")
	}
	for k, v := range env2 {
		t.Setenv(k, v)
	}
	resp, err := post(ctx, Request{Op: "send", RequestID: id, Prompt: "payload"})
	if err != nil {
		t.Fatalf("replayed post: %v", err)
	}
	if len(resp.Results) != 1 || !reflect.DeepEqual(resp.Results[0], want) {
		t.Fatalf("replayed response %+v, want exact stored result %+v", resp, want)
	}
	if n := ctrl2.spawns.Load(); n != 0 {
		t.Fatalf("restarted manager executed the mutation %d additional times", n)
	}
}

func TestPostEPERMFallbackCancellationAfterMailboxPublication(t *testing.T) {
	dir := testMailbox(t)
	originalDial := dialUnix
	dialUnix = func(context.Context, string) (net.Conn, error) {
		return nil, &os.PathError{Op: "dial", Path: "sock", Err: syscall.EPERM}
	}
	t.Cleanup(func() { dialUnix = originalDial })
	t.Setenv(envToken, "tok")
	t.Setenv(envSocket, filepath.Join(t.TempDir(), "missing.sock"))
	t.Setenv(envEndpoint, dir)

	root, err := openMailbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	id := uuid.NewString()
	request, _, _ := fileNames(id)
	clientDone := make(chan error, 1)
	go func() {
		_, err := post(ctx, Request{Op: "spawn", Label: "x", Prompt: "y", RequestID: id})
		clientDone <- err
	}()
	// Wait until the mutation is durably published to the mailbox, then
	// cancel the caller.
	waitForMailbox(t, ctx, func() bool {
		_, err := root.Lstat(request)
		return err == nil
	})
	cancel()
	err = <-clientDone
	if err == nil {
		t.Fatal("cancelled post returned no error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation was not preserved: %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation was misreported as a deadline: %v", err)
	}
	if !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatalf("published mutation did not report an unknown outcome: %v", err)
	}
	if n := strings.Count(err.Error(), "outcome is unknown"); n != 1 {
		t.Fatalf("outcome prefix duplicated %d times: %v", n, err)
	}
}

func TestLoadOrCreateTokenValidatesAndFailsClosed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tasks", "hash")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "worker.token")
	valid := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	// Empty token file left by a crashed creator: fail closed, do not
	// replace it, do not return a token.
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := loadOrCreateToken(dir); err == nil || token != "" {
		t.Fatalf("empty token accepted: %q %v", token, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "\n" {
		t.Fatalf("invalid token was replaced: %q %v", data, err)
	}
	// Non-hex 64-character token: also preserved and rejected.
	bad := strings.Repeat("z", 64)
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := loadOrCreateToken(dir); err == nil || token != "" {
		t.Fatalf("non-hex token accepted: %q %v", token, err)
	}
	if data, _ := os.ReadFile(path); string(data) != bad {
		t.Fatal("non-hex token was replaced")
	}
	// Wrong mode: fail closed.
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if token, err := loadOrCreateToken(dir); err == nil || token != "" {
		t.Fatalf("loose-mode token accepted: %q %v", token, err)
	}
	// A valid persisted token wins unchanged.
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := loadOrCreateToken(dir)
	if err != nil || token != valid {
		t.Fatalf("valid token: %q %v", token, err)
	}
	// Fresh creation is atomic: valid 64-hex token at mode 0600 with no
	// leftover temp files.
	dir2 := filepath.Join(t.TempDir(), "tasks", "fresh")
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	fresh, err := loadOrCreateToken(dir2)
	if err != nil || !isStableToken(fresh) {
		t.Fatalf("fresh token: %q %v", fresh, err)
	}
	info, err := os.Lstat(filepath.Join(dir2, "worker.token"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("fresh token file mode: %v %v", info, err)
	}
	entries, err := os.ReadDir(dir2)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temp files left behind: %v %v", entries, err)
	}
}
