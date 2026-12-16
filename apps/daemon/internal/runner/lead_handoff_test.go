package runner

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/scheduler"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"modernc.org/libc"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// fakeWorktrees implements WorktreeManager for resume tests. Every remote or
// preparation entry point fails the test: a resume must attach to the
// checkpointed workspace without repeating any preparation.
type fakeWorktrees struct {
	t *testing.T
}

func (f *fakeWorktrees) Prepare(context.Context, config.Repo, int, int) (Workspace, error) {
	f.t.Fatal("resume must not re-prepare a worktree")
	return Workspace{}, errors.New("unexpected Prepare")
}
func (f *fakeWorktrees) PrepareReview(context.Context, Workspace, string) (Workspace, error) {
	return Workspace{}, errors.New("unexpected PrepareReview")
}
func (f *fakeWorktrees) CleanupReview(context.Context, Workspace, Workspace) error {
	return errors.New("unexpected CleanupReview")
}
func (f *fakeWorktrees) Head(_ context.Context, ws Workspace) (string, error) { return "", nil }
func (f *fakeWorktrees) Diff(context.Context, Workspace) (string, error)      { return "", nil }
func (f *fakeWorktrees) Commit(context.Context, Workspace) (string, error)    { return "", nil }
func (f *fakeWorktrees) LeadChangedFiles(context.Context, Workspace, string, string) ([]string, error) {
	return nil, nil
}
func (f *fakeWorktrees) PushSHA(context.Context, config.Repo, Workspace, string) error {
	return errors.New("unexpected PushSHA")
}
func (f *fakeWorktrees) FetchBase(context.Context, config.Repo, Workspace) (string, error) {
	return "", nil
}
func (f *fakeWorktrees) ContainsBase(context.Context, Workspace, string) (bool, error) {
	return true, nil
}
func (f *fakeWorktrees) LeadWorkspaceClean(context.Context, Workspace) (bool, error) {
	return true, nil
}

func (f *fakeWorktrees) Cleanup(context.Context, config.Repo, int) error {
	return nil
}

func checkpointDir(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs, 0700); err != nil {
		t.Fatal(err)
	}
	return root, logs
}

func TestLeadCheckpointRoundTrip(t *testing.T) {
	_, logs := checkpointDir(t)
	ws := Workspace{Dir: filepath.Join(logs, "ws"), Branch: "cv/issue-3", BaseSHA: "abc123"}
	path, err := writeLeadCheckpoint(logs, "task-1", ws, "abc123", 0, false)
	if err != nil {
		t.Fatalf("write checkpoint: %v", err)
	}
	if filepath.Dir(path) != logs {
		t.Fatalf("checkpoint %s must live directly under the log root", path)
	}
	if !strings.HasPrefix(filepath.Base(path), "lead-checkpoint-") ||
		filepath.Ext(path) != ".json" || strings.Contains(filepath.Base(path), "task-1") {
		t.Fatalf("checkpoint file name must be a hashed task id without leaking it: %s", path)
	}
	other, _, err := leadCheckpointPath(logs, "task-2")
	if err != nil {
		t.Fatal(err)
	}
	if other == path {
		t.Fatal("different task ids must map to different checkpoint files")
	}
	got, gotPath, err := readLeadCheckpoint(logs, "task-1")
	if err != nil {
		t.Fatalf("read checkpoint: %v", err)
	}
	if gotPath != path {
		t.Fatalf("read returned %s, want %s", gotPath, path)
	}
	if got.Workspace != ws || got.Before != "abc123" || got.StartupClosedPR != 0 {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	// Rewriting the same task atomically replaces the checkpoint, including
	// the closed-startup-PR marker.
	ws2 := Workspace{Dir: filepath.Join(logs, "ws2"), Branch: "cv/issue-3", BaseSHA: "def456"}
	if _, err := writeLeadCheckpoint(logs, "task-1", ws2, "def456", 0, false); err != nil {
		t.Fatalf("rewrite checkpoint: %v", err)
	}
	got, _, err = readLeadCheckpoint(logs, "task-1")
	if err != nil || got.Workspace != ws2 || got.Before != "def456" {
		t.Fatalf("checkpoint was not replaced: %+v (%v)", got, err)
	}
	if _, err := writeLeadCheckpoint(logs, "task-1", ws2, "def456", 9, false); err != nil {
		t.Fatalf("rewrite checkpoint with marker: %v", err)
	}
	if got, _, err = readLeadCheckpoint(logs, "task-1"); err != nil || got.StartupClosedPR != 9 {
		t.Fatalf("closed-startup-PR marker did not round trip: %+v (%v)", got, err)
	}
	entries, err := os.ReadDir(logs)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temporary checkpoint file left behind: %s", entry.Name())
		}
	}
	removeLeadCheckpoint(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("removeLeadCheckpoint did not remove the file: %v", err)
	}
}

func TestLeadCheckpointMissingOrIncomplete(t *testing.T) {
	_, logs := checkpointDir(t)
	if _, _, err := readLeadCheckpoint(logs, "task-none"); !os.IsNotExist(err) {
		t.Fatalf("missing checkpoint must surface a not-exist error, got %v", err)
	}
	path, err := writeLeadCheckpoint(logs, "task-x", Workspace{Dir: "d", Branch: "b"}, "before", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt JSON.
	if err := os.WriteFile(path, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readLeadCheckpoint(logs, "task-x"); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("corrupt checkpoint must surface a corrupt error, got %v", err)
	}
	// Missing identity fields.
	if err := os.WriteFile(path, []byte(`{"workspace":{"dir":"d","branch":""},"before":""}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readLeadCheckpoint(logs, "task-x"); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("incomplete checkpoint must be rejected, got %v", err)
	}
	if _, _, err := readLeadCheckpoint("", "task-x"); err == nil {
		t.Fatal("empty log root must be rejected")
	}
}

func newResumeTask(t *testing.T, db *store.Store, repoName, branch string, issue int) store.Task {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repoName, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repoName, now, []store.Task{{
		Repo: repoName, IssueKey: repoName + "#" + strconv.Itoa(issue),
		IssueNumber: issue, Title: "resume fixture",
		State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repoName, State: store.Queued})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("seeded task: %v (%d)", err, len(tasks))
	}
	if _, err := db.UpdateTask(ctx, tasks[0].ID, store.Queued, func(t *store.Task) error {
		t.Branch = branch
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{repoName})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return task
}

func TestResumeActorsRejectsInvalidResumeInput(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repoName = "testorg/project"
	task := newResumeTask(t, db, repoName, "cv/issue-7", 7)
	ws := Workspace{Dir: filepath.Join(root, "ws"), Branch: "cv/issue-7", BaseSHA: ""}
	if _, err := writeLeadCheckpoint(logs, task.ID, ws, "before", 0, false); err != nil {
		t.Fatal(err)
	}
	repo := config.Repo{Repo: repoName, BaseBranch: "main"}
	untouched := func() store.Task {
		t.Helper()
		stored, err := db.Task(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State != store.Running || stored.Branch != "cv/issue-7" {
			t.Fatalf("rejected resume mutated the task: %+v", stored)
		}
		return stored
	}
	for name, tc := range map[string]struct {
		metas    []shim.Meta
		branch   string
		logRoot  string
		errParts []string
	}{
		"missing-checkpoint": {branch: "cv/issue-7", logRoot: filepath.Join(logs, "none"),
			errParts: []string{"load lead checkpoint"}},
		"foreign-meta": {branch: "cv/issue-7", metas: []shim.Meta{{ActorID: "a1", TaskID: "other-task"}},
			errParts: []string{"does not belong"}},
		"duplicate-meta": {branch: "cv/issue-7", metas: []shim.Meta{
			{ActorID: "a1", TaskID: task.ID}, {ActorID: "a1", TaskID: task.ID}},
			errParts: []string{"duplicate adopted shim"}},
		"branch-mismatch": {branch: "cv/other", errParts: []string{"branch", "does not match"}},
		"merged-state":    {branch: "cv/issue-7", errParts: []string{"resume requires a running or parked task"}},
	} {
		t.Run(name, func(t *testing.T) {
			probe := task
			probe.Branch = tc.branch
			if name == "merged-state" {
				// A converged task must never re-attach to a controller: the
				// resume refuses before touching any engine state.
				probe.State = store.Merged
			}
			logRoot := logs
			if tc.logRoot != "" {
				logRoot = tc.logRoot
			}
			var calls atomic.Int32
			var resolved atomic.Int32
			var readyErr error
			engine := &Engine{Store: db, LogRoot: logRoot, Worktrees: &fakeWorktrees{t: t},
				ResolveRepo: func(context.Context, string) (config.Repo, error) {
					resolved.Add(1)
					return repo, nil
				}}
			err := engine.ResumeActors(ctx, probe, tc.metas, func(err error) {
				calls.Add(1)
				readyErr = err
			})
			if err == nil || readyErr == nil || readyErr != err {
				t.Fatalf("resume must fail and notify ready with the same error: err=%v ready=%v", err, readyErr)
			}
			for _, part := range tc.errParts {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("error %q misses %q", err, part)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("ready fired %d times, want exactly once", calls.Load())
			}
			if name == "missing-checkpoint" || name == "foreign-meta" {
				// Failures before the workspace phase must not resolve the repo.
				if resolved.Load() != 0 {
					t.Fatalf("early rejection resolved the repo %d times", resolved.Load())
				}
			}
			untouched()
		})
	}
}

// initGitWorkspace prepares a plain local git worktree with the given branch
// and returns its directory and HEAD SHA.
func initGitWorkspace(t *testing.T, root, branch string) (string, string) {
	t.Helper()
	dir := filepath.Join(root, "ws")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", branch)
	run("commit", "--allow-empty", "-m", "fixture")
	head := run("rev-parse", "HEAD")
	return dir, head
}

type resumeLeadDriver struct {
	*mockDetached
	sessionID string
	release   chan struct{}
}

func (d *resumeLeadDriver) Start(ctx context.Context, cfg SessionConfig) error {
	d.sessionID = d.mockSession.SessionID()
	if cfg.Resume {
		d.sessionID = cfg.SessionID
	}
	return d.mockDetached.Start(ctx, cfg)
}

func (d *resumeLeadDriver) Send(ctx context.Context, prompt string, mode SendMode) error {
	select {
	case <-d.release:
		return d.mockDetached.Send(ctx, prompt, mode)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *resumeLeadDriver) SessionID() string { return d.sessionID }

func TestResumeActorsAttachesSameWorkspace(t *testing.T) {
	testResumeActorsAttachesSameWorkspace(t, "", 0)
}

func TestResumeActorsDefersLeadSessionRotation(t *testing.T) {
	t.Run("design reset with token guard disabled", func(t *testing.T) {
		testResumeActorsAttachesSameWorkspace(t, designResetReport, 0)
	})
	t.Run("latest call at token threshold", func(t *testing.T) {
		threshold := config.DefaultLeadSessionResetTokens
		testResumeActorsAttachesSameWorkspace(t, normalReviewReport, threshold,
			codexUsageLine(200000, 100000), codexUsageLine(400000, threshold))
	})
}

// Seed a worker with an active, logged turn so the controller can adopt it.
func seedResumedWorker(t *testing.T, ctx context.Context, db *store.Store, task store.Task, root, logs, head string) store.ActorTurn {
	t.Helper()
	var turn store.ActorTurn
	err := db.Change(ctx, func(tx *store.Tx) error {
		worker := store.Actor{ID: task.ID + "-w1", TaskID: task.ID, Role: "worker", Label: "w1",
			Backend: "pi", SessionDir: filepath.Join(root, "worker-sessions"),
			WorktreePath: filepath.Join(root, "worker-wt"), BaseSHA: head}
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		turn = store.ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "fixture"}
		return tx.StartActorTurn(&turn, func(active *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(logs, task, worker, active, "worker prompt")
			if err != nil {
				return err
			}
			return log.Close()
		})
	})
	if err != nil {
		t.Fatalf("seed worker: %v", err)
	}
	return turn
}

func testResumeActorsAttachesSameWorkspace(t *testing.T, report string, threshold int, usage ...string) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(ErrHotDetach)
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repoName = "testorg/project"
	task := newResumeTask(t, db, repoName, "cv/issue-7", 7)
	wsDir, head := initGitWorkspace(t, root, "cv/issue-7")
	ws := Workspace{Dir: wsDir, Branch: "cv/issue-7", BaseSHA: head}
	ckPath, err := writeLeadCheckpoint(logs, task.ID, ws, head, 51, false)
	if err != nil {
		t.Fatal(err)
	}
	repo := config.Repo{Repo: repoName, BaseBranch: "main", LeadSessionResetTokens: threshold,
		Roles: config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}}}

	leadID := store.LeadActorID(task.ID)
	var wantSession string
	if report != "" {
		wantSession = "persisted-lead-session"
		task, err = db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.ReviewReport = report
			task.ReplyText = "latest human reply"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			lead := newLeadActor(task.ID, repo, filepath.Join(root, "lead-sessions"), ws)
			lead.SessionID = wantSession
			if err := tx.CreateActor(&lead); err != nil {
				return err
			}
			_, err := tx.EnqueueActorMessage(store.ActorMessage{
				TaskID: task.ID, ToActorID: leadID, Kind: "steer",
				Payload: []byte(`{"message":"latest mailbox input"}`),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		h := leadResetHarness{ctx: ctx, db: db, task: task, repo: repo, root: root}
		h.seedPriorLeadRound(t, wantSession, usage...)
		task = h.task
	}

	turn := seedResumedWorker(t, ctx, db, task, root, logs, head)

	var adoptedLead, adoptedWorker atomic.Pointer[shim.Meta]
	leadDriver := &resumeLeadDriver{mockDetached: newMockDetached(), release: make(chan struct{})}
	engine := &Engine{Store: db, LogRoot: logs, GitHub: nil,
		Worktrees:   &fakeWorktrees{t: t},
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
		Detached: &DetachedSessions{
			New: func(id ShimIdentity) DetachableSession {
				adoptedLead.Store(&shim.Meta{ActorID: id.ActorID, TaskID: id.TaskID, Role: id.Role})
				return leadDriver
			},
			Attach: func(_ context.Context, cfg SessionConfig, meta shim.Meta, anchor string) (DetachableSession, error) {
				if anchor != turnAnchor(&turn) || cfg.WorkDir != filepath.Join(root, "worker-wt") {
					return nil, errors.New("unexpected worker attach configuration")
				}
				adoptedWorker.Store(&meta)
				return newMockDetached(), nil
			},
		}}
	ready := make(chan error, 1)
	exit := make(chan error, 1)
	go func() {
		exit <- engine.ResumeActors(ctx, task, []shim.Meta{
			{ActorID: task.ID + "-w1", TaskID: task.ID, Role: "worker", Dir: root, ShimPID: 4242},
		}, func(err error) {
			ready <- err
		})
		close(exit)
	}()
	defer func() {
		cancel(ErrHotDetach)
		<-exit
	}()
	if err := nextValue(t, ctx, ready); err != nil {
		t.Fatal(err)
	}
	if m := adoptedWorker.Load(); m == nil || m.ActorID != task.ID+"-w1" || m.Role != "worker" {
		t.Fatalf("worker driver was not adopted: %+v", m)
	}
	// Inspect the persisted IDs before the first Send can report an identity.
	if cfg := nextValue(t, ctx, leadDriver.starts); cfg.Resume != (wantSession != "") || cfg.SessionID != wantSession {
		t.Errorf("Lead Start used Resume=%v SessionID=%q, want %v and %q",
			cfg.Resume, cfg.SessionID, wantSession != "", wantSession)
	}
	if wantSession != "" {
		stored, err := db.Task(ctx, task.ID)
		if err != nil || stored.LeadSessionID != wantSession {
			t.Errorf("task Lead session at Start = %q (%v), want %q", stored.LeadSessionID, err, wantSession)
		}
		actor, err := db.Actor(ctx, task.ID, leadID)
		if err != nil || actor.SessionID != wantSession {
			t.Errorf("actor Lead session at Start = %q (%v), want %q", actor.SessionID, err, wantSession)
		}
	}
	close(leadDriver.release)
	prompt := nextValue(t, ctx, leadDriver.initial)
	if wantSession != "" {
		for _, want := range []string{
			"issue #7", "Issue #7: resume fixture", "existing Lead conversation for the original requirements",
			report, "latest human reply", "latest mailbox input",
		} {
			if !strings.Contains(prompt, want) {
				t.Errorf("resume prompt missing %q", want)
			}
		}
		if strings.Contains(strings.ToLower(prompt), "issue #0") {
			t.Error("resume prompt includes Issue #0")
		}
	}
	// The driver publishes the prompt before Send returns. Wait for the
	// controller to persist driver identity and delivery receipts before detaching.
	if err := engine.QuiesceActors(ctx); err != nil {
		t.Fatalf("quiesce resumed actors: %v", err)
	}
	cancel(ErrHotDetach)
	err = <-exit
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("hot detach resume error %v, want context canceled", err)
	}
	if m := adoptedLead.Load(); m == nil || m.Role != "lead" || m.TaskID != task.ID ||
		m.ActorID != store.LeadActorID(task.ID) {
		t.Fatalf("fresh lead endpoint was not re-registered: %+v", m)
	}
	// The same checkpointed workspace was reused, no remote issue read or
	// worktree preparation happened, and the hot detach preserves the task
	// and records a clean checkpoint for the next daemon.
	readCtx := context.WithoutCancel(ctx)
	stored, err := db.Task(readCtx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Running {
		t.Fatalf("hot detach must not rewrite the task state: %s", stored.State)
	}
	actor, err := db.Actor(readCtx, task.ID, store.LeadActorID(task.ID))
	if err != nil || actor.WorktreePath != wsDir {
		t.Fatalf("lead actor workspace %s (%v), want %s", actor.WorktreePath, err, wsDir)
	}
	if wantSession != "" && (stored.LeadSessionID != wantSession || actor.SessionID != wantSession) {
		t.Errorf("session IDs after detach: task=%q actor=%q, want %q", stored.LeadSessionID, actor.SessionID, wantSession)
	}
	if _, detached, closed := leadDriver.snapshot(); !detached || closed {
		t.Fatalf("hot detach must detach (not close) the lead driver: detached=%v closed=%v", detached, closed)
	}
	ck, path, err := readLeadCheckpoint(logs, task.ID)
	if err != nil {
		t.Fatalf("checkpoint must survive a hot detach: %v", err)
	}
	// Both checkpoint rewrites (the resume clean-slate rewrite and the hot
	// detach rewrite) must carry the closed-startup-PR marker forward, so an
	// adopted controller keeps refusing delivery to the known-closed PR.
	if path != ckPath || ck.Workspace != ws || ck.Before != head || !ck.CleanDetach || ck.StartupClosedPR != 51 {
		t.Fatalf("unexpected clean detach checkpoint at %s: %+v", path, ck)
	}
}

var resumeInterruptCancel atomic.Pointer[context.CancelCauseFunc]

var registerResumeInterrupt = sync.OnceValue(func() error {
	return sqlite.RegisterFunction("test_resume_interrupt", &sqlite.FunctionImpl{
		NArgs: 0,
		MakeAggregate: func(ctx sqlite.FunctionContext) (sqlite.AggregateFunction, error) {
			// modernc exposes the native function context to aggregate factories
			// but has no public accessor for its sqlite3_context pointer. With
			// no input rows, the factory receives the context used by Final.
			native := reflect.ValueOf(ctx).FieldByName("ctx")
			if !native.IsValid() || native.Kind() != reflect.Uintptr || native.Uint() == 0 {
				return nil, errors.New("SQLite aggregate has no native context")
			}
			return resumeInterrupt{native: uintptr(native.Uint())}, nil
		},
	})
})

type resumeInterrupt struct{ native uintptr }

func (f resumeInterrupt) Final(*sqlite.FunctionContext) {
	cancel := resumeInterruptCancel.Load()
	tls := libc.NewTLS()
	defer tls.Close()
	if cancel == nil {
		sqlite3.Xsqlite3_result_error_code(tls, f.native, sqlite3.SQLITE_MISUSE)
		return
	}
	// Cancel inside the mailbox query, then return SQLITE_INTERRUPT
	// through SQLite's native result API.
	(*cancel)(ErrHotDetach)
	sqlite3.Xsqlite3_result_error_code(tls, f.native, sqlite3.SQLITE_INTERRUPT)
}

func (resumeInterrupt) Step(*sqlite.FunctionContext, []driver.Value) error          { return nil }
func (resumeInterrupt) WindowInverse(*sqlite.FunctionContext, []driver.Value) error { return nil }
func (resumeInterrupt) WindowValue(*sqlite.FunctionContext) (driver.Value, error)   { return nil, nil }

func TestResumeActorsPreservesSQLiteInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(ErrHotDetach)
	if err := registerResumeInterrupt(); err != nil {
		t.Fatal(err)
	}
	resumeInterruptCancel.Store(&cancel)
	defer resumeInterruptCancel.Store(nil)
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repoName = "testorg/project"
	task := newResumeTask(t, db, repoName, "cv/issue-7", 7)
	wsDir, head := initGitWorkspace(t, root, "cv/issue-7")
	ws := Workspace{Dir: wsDir, Branch: "cv/issue-7", BaseSHA: head}
	ckPath, err := writeLeadCheckpoint(logs, task.ID, ws, head, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	repo := config.Repo{Repo: repoName, BaseBranch: "main",
		Roles: config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}}}

	turn := seedResumedWorker(t, ctx, db, task, root, logs, head)
	var adoptedLead, adoptedWorker atomic.Pointer[shim.Meta]
	leadDriver := newMockDetached()
	workerDriver := newMockDetached()
	engine := &Engine{Store: db, LogRoot: logs, GitHub: nil,
		Worktrees:   &fakeWorktrees{t: t},
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
		Detached: &DetachedSessions{
			New: func(id ShimIdentity) DetachableSession {
				adoptedLead.Store(&shim.Meta{ActorID: id.ActorID, TaskID: id.TaskID, Role: id.Role})
				return leadDriver
			},
			Attach: func(_ context.Context, cfg SessionConfig, meta shim.Meta, anchor string) (DetachableSession, error) {
				if anchor != turnAnchor(&turn) || cfg.WorkDir != filepath.Join(root, "worker-wt") {
					return nil, errors.New("unexpected worker attach configuration")
				}
				adoptedWorker.Store(&meta)
				return workerDriver, nil
			},
		}}
	var calls int
	var readyErr error
	exit := make(chan error, 1)
	go func() {
		exit <- engine.ResumeActors(ctx, task, []shim.Meta{
			{ActorID: task.ID + "-w1", TaskID: task.ID, Role: "worker", Dir: root, ShimPID: 4242},
		}, func(err error) {
			calls++
			readyErr = err
		})
		close(exit)
	}()
	defer func() {
		cancel(ErrHotDetach)
		<-exit
	}()
	readCtx := context.WithoutCancel(ctx)
	exitCtx, stopWait := context.WithTimeout(readCtx, 5*time.Second)
	defer stopWait()
	// The fresh lead receives its prompt after Ready. Queue two worker
	// messages to wake the controller and interrupt its mailbox read.
	nextValue(t, exitCtx, leadDriver.initial)
	err = db.Change(ctx, func(tx *store.Tx) error {
		message := store.ActorMessage{TaskID: task.ID, ToActorID: turn.ActorID,
			Kind: "fixture", Payload: []byte(`{}`)}
		if _, err := tx.EnqueueActorMessage(message); err != nil {
			return err
		}
		second, err := tx.EnqueueActorMessage(message)
		if err != nil {
			return err
		}
		// QueryContext steps to the first row and ends its interrupt watcher.
		// Raise the interrupt during Rows.Next on the second row so the driver
		// reports SQLite's error through the production mailbox read.
		_, err = tx.Exec(fmt.Sprintf(`CREATE TEMP VIEW actor_mailbox AS
			SELECT id, task_id, to_actor_id, from_actor_id, kind, interrupt,
				CASE WHEN id = %d THEN (SELECT test_resume_interrupt() WHERE 0)
					ELSE payload_json END AS payload_json,
				status, created_at, delivered_at
			FROM main.actor_mailbox INDEXED BY idx_mailbox_pending`, second.ID))
		return err
	})
	if err != nil {
		t.Fatalf("seed interrupting worker mailbox: %v", err)
	}
	err = nextValue(t, exitCtx, exit)
	if calls != 1 || readyErr != nil {
		t.Fatalf("ready fired %d times with error %v, want one successful call", calls, readyErr)
	}
	if m := adoptedWorker.Load(); m == nil || m.ActorID != task.ID+"-w1" || m.Role != "worker" {
		t.Fatalf("worker driver was not adopted: %+v", m)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("hot detach resume error %v, want context canceled", err)
	}
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_INTERRUPT {
		t.Fatalf("hot detach resume error %v, want SQLite cause SQLITE_INTERRUPT", err)
	}
	if m := adoptedLead.Load(); m == nil || m.Role != "lead" || m.TaskID != task.ID ||
		m.ActorID != store.LeadActorID(task.ID) {
		t.Fatalf("fresh lead endpoint was not re-registered: %+v", m)
	}
	// The same checkpointed workspace was reused, no remote issue read or
	// worktree preparation happened, and the hot detach preserves the task
	// and checkpoint for the next daemon.
	stored, err := db.Task(readCtx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Running {
		t.Fatalf("hot detach must not rewrite the task state: %s", stored.State)
	}
	actor, err := db.Actor(readCtx, task.ID, store.LeadActorID(task.ID))
	if err != nil || actor.WorktreePath != wsDir {
		t.Fatalf("lead actor workspace %s (%v), want %s", actor.WorktreePath, err, wsDir)
	}
	if _, detached, closed := leadDriver.snapshot(); !detached || closed {
		t.Fatalf("hot detach must detach (not close) the lead driver: detached=%v closed=%v", detached, closed)
	}
	if _, detached, closed := workerDriver.snapshot(); !detached || closed {
		t.Fatalf("hot detach must detach (not close) the adopted worker: detached=%v closed=%v", detached, closed)
	}
	active, err := db.ActiveActorTurn(readCtx, task.ID, turn.ActorID)
	if err != nil || active.ID != turn.ID {
		t.Fatalf("active worker turn after hot detach = %+v (%v), want turn %d", active, err, turn.ID)
	}
	checkpoint, path, err := readLeadCheckpoint(logs, task.ID)
	if err != nil || path != ckPath || checkpoint.Workspace != ws || checkpoint.Before != head || checkpoint.CleanDetach {
		t.Fatalf("checkpoint after unquiesced hot detach = %+v (%s, %v), want unclean checkpoint for %+v", checkpoint, path, err, ws)
	}
}

// TestLeadCheckpointCleanDetachRoundTrip verifies the clean-detach marker:
// fresh checkpoints are false, and only an explicitly marked rewrite is
// read back as true. It also proves older checkpoints without the
// closed-startup-PR field decode as 0 (hot detach / older checkpoint
// compatibility).
func TestLeadCheckpointCleanDetachRoundTrip(t *testing.T) {
	_, logs := checkpointDir(t)
	ws := Workspace{Dir: filepath.Join(logs, "ws"), Branch: "cv/issue-3", BaseSHA: "abc123"}
	path, err := writeLeadCheckpoint(logs, "task-clean", ws, "abc123", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := readLeadCheckpoint(logs, "task-clean")
	if err != nil || got.CleanDetach {
		t.Fatalf("fresh checkpoint must not be a clean detach: %+v (%v)", got, err)
	}
	if _, err := writeLeadCheckpoint(logs, "task-clean", ws, "abc123", 7, true); err != nil {
		t.Fatal(err)
	}
	got, _, err = readLeadCheckpoint(logs, "task-clean")
	if err != nil || !got.CleanDetach || got.StartupClosedPR != 7 {
		t.Fatalf("marked checkpoint must round-trip clean detach and PR marker: %+v (%v)", got, err)
	}
	// An older checkpoint JSON without the marker field keeps working and
	// decodes as "no closed startup PR".
	if err := os.WriteFile(path, []byte(`{"workspace":{"dir":"d","branch":"b"},"before":"x"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, _, err = readLeadCheckpoint(logs, "task-clean"); err != nil || got.StartupClosedPR != 0 || got.CleanDetach {
		t.Fatalf("older checkpoint without the marker must stay compatible: %+v (%v)", got, err)
	}
	removeLeadCheckpoint(path)
}

func TestResumeActorsPausesWhenNoChangesPRReadFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := testRepo("unused")
	worktrees := &reconWorktrees{Worktrees: newWorktrees(t, newOriginRepo(t))}
	ws := mustPrepare(t, worktrees.Worktrees, 63)
	task := newReconTask(t, db, ws.Branch, func(task *store.Task) { task.PRNumber = 63 })
	checkpoint, err := writeLeadCheckpoint(logs, task.ID, ws, ws.BaseSHA, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	actor := newLeadActor(task.ID, repo, filepath.Join(root, "lead-sessions"), ws)
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, func(active *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(logs, task, actor, active, "already sent")
			if err != nil {
				return err
			}
			return log.Close()
		})
	}); err != nil {
		t.Fatal(err)
	}
	host := &reconHost{t: t, failIssue: true, getPRErr: errors.New("HTTP 403: PR state unavailable")}
	lead := newMockDetached()
	engine := &Engine{
		Store: db, LogRoot: logs, Worktrees: worktrees, GitHub: host,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
		Detached: &DetachedSessions{
			Attach: func(_ context.Context, cfg SessionConfig, meta shim.Meta, anchor string) (DetachableSession, error) {
				if anchor != turnAnchor(&turn) || meta.ActorID != actor.ID || cfg.WorkDir != ws.Dir {
					return nil, errors.New("unexpected Lead adoption identity")
				}
				return lead, nil
			},
		},
	}
	ready, done := make(chan error, 1), make(chan error, 1)
	go func() {
		done <- engine.ResumeActors(ctx, task,
			[]shim.Meta{{TaskID: task.ID, ActorID: actor.ID, Role: "lead", ShimPID: 4242}},
			func(err error) { ready <- err })
	}()
	if err := nextValue(t, ctx, ready); err != nil {
		t.Fatalf("could not adopt Lead: %v", err)
	}
	lead.events <- SessionEvent{Kind: SessionTurnFinished, leadSubmission: `{"status":"done","summary":"Delivered"}`}
	if err := nextValue(t, ctx, done); err != nil {
		t.Fatalf("resume: %v", err)
	}
	stored, err := db.Task(ctx, task.ID)
	if err != nil || stored.State != store.NeedsInput || stored.ResumeState != store.Running {
		t.Fatalf("adopted Lead did not persist the pause: %+v (%v)", stored, err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != "needs_input" {
		t.Fatalf("failed recheck attention: %+v (%v)", attention, err)
	}
	for _, want := range []string{ErrNoChanges.Error(), "recheck recorded PR #63", "HTTP 403: PR state unavailable", "无需继续改动，结单", "暂不修复"} {
		if !strings.Contains(attention.Prompt, want) {
			t.Errorf("failed recheck prompt misses %q: %s", want, attention.Prompt)
		}
	}
	if strings.Contains(attention.Prompt, "/resume") || strings.Contains(attention.Prompt, "/resolve-unmerged") {
		t.Errorf("failed recheck prompt advertises reconcile commands: %s", attention.Prompt)
	}
	if host.getPRs != 1 || host.getIssues != 0 || worktrees.prepares != 0 || worktrees.commits != 1 || worktrees.pushes != 0 {
		t.Fatalf("adoption repeated preflight or attempted delivery: reads=%d issue reads=%d prepares=%d commits=%d pushes=%d",
			host.getPRs, host.getIssues, worktrees.prepares, worktrees.commits, worktrees.pushes)
	}
	if _, err := os.Stat(checkpoint); !os.IsNotExist(err) {
		t.Fatalf("paused Lead kept a resumable checkpoint: %v", err)
	}
}

func TestAdoptedLeadTimeoutAfterSteeringReleasesSlot(t *testing.T) {
	testAdoptedLeadTimeoutReleasesSlot(t, "", false)
}

func TestAdoptedLeadTimeoutAfterNaturalReplyReleasesSlot(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		testAdoptedLeadTimeoutReleasesSlot(t, "Proceed with option one", false)
	})
	t.Run("retained blocker", func(t *testing.T) {
		testAdoptedLeadTimeoutReleasesSlot(t, "One more detail about the first option", true)
	})
}

func testAdoptedLeadTimeoutReleasesSlot(t *testing.T, reply string, retainedBlocker bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := testRepo("unused")
	repo.Roles.Lead.Backend = config.BackendCodex
	const branch = "cv/issue-7"
	task := newResumeTask(t, db, repo.Repo, branch, 7)
	if _, err := db.BindBaseBranch(ctx, task.ID, "main"); err != nil {
		t.Fatal(err)
	}
	var old store.Attention
	if retainedBlocker {
		if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, store.NeedsInput, "Which option?"); err != nil {
			t.Fatal(err)
		}
		old, err = db.OpenAttention(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		replyToNeedsInput(t, ctx, db, task.ID, "Use the first option")
		var ok bool
		task, ok, err = db.Claim(ctx, 1, []string{repo.Repo})
		if err != nil || !ok || task.State != store.Running {
			t.Fatalf("claim with retained blocker: %+v, %t (%v)", task, ok, err)
		}
	}
	lead := newMockDetached()
	lead.running, lead.blockSteer = true, true
	task, err = db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.LeadSessionID = lead.SessionID()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
		Repo: repo.Repo, IssueKey: repo.Repo + "#8", IssueNumber: 8, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	wsDir, head := initGitWorkspace(t, root, branch)
	ws := Workspace{Dir: wsDir, Branch: branch, BaseSHA: head}
	if _, err := writeLeadCheckpoint(logs, task.ID, ws, head, 0, true); err != nil {
		t.Fatal(err)
	}
	actor := newLeadActor(task.ID, repo, filepath.Join(root, "lead-sessions"), ws)
	actor.SessionID = lead.SessionID()
	actor.PID, actor.ProcessStartTime = lead.ProcessInfo()
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if retainedBlocker {
			if err := tx.HydrateLeadActor(&actor); err != nil {
				return err
			}
			if err := tx.SaveActor(&actor); err != nil {
				return err
			}
		} else if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, func(active *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(logs, task, actor, active, "already sent")
			if err != nil {
				return err
			}
			return log.Close()
		})
	}); err != nil {
		t.Fatal(err)
	}
	engine := &Engine{
		Store: db, LogRoot: logs, GitHub: &reconHost{t: t}, Worktrees: &fakeWorktrees{t: t},
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
		Detached: &DetachedSessions{Attach: func(_ context.Context, _ SessionConfig, meta shim.Meta, anchor string) (DetachableSession, error) {
			if meta.ActorID != actor.ID || anchor != turnAnchor(&turn) {
				return nil, errors.New("unexpected Lead turn adoption")
			}
			return lead, nil
		}},
	}
	ready, result, adoptedDone := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	resumeDone := make(chan struct{})
	go func() {
		defer close(resumeDone)
		err := engine.ResumeActors(ctx, task, []shim.Meta{{TaskID: task.ID, ActorID: actor.ID, Role: "lead", ShimPID: 4242}},
			func(err error) { ready <- err })
		result <- err
		adoptedDone <- err
	}()
	defer func() { cancel(); <-resumeDone }()
	if err := nextValue(t, ctx, ready); err != nil {
		t.Fatal(err)
	}

	// Gate the next claim so we can observe the released slot first.
	admit := make(chan struct{})
	next := make(chan store.Task, 1)
	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		scheduler.DispatchOwnedWithClaim(ctx, ctx, db, func(ctx context.Context, exclude store.ClaimExclusion) (store.Task, bool, error) {
			select {
			case <-admit:
				return db.ClaimExcluding(ctx, 1, []string{repo.Repo}, exclude)
			default:
				return store.Task{}, false, nil
			}
		}, func(ctx context.Context, task store.Task) error {
			next <- task
			<-ctx.Done()
			return ctx.Err()
		}, nil, []scheduler.Adopted{{Task: task, Done: adoptedDone}}, nil)
	}()
	defer func() { cancel(); <-dispatchDone }()
	changed, unwatch := db.WatchTask(task.ID)
	defer unwatch()
	const steering = "Preserve my new direction"
	apply := func(action, body string) (updated store.Task, err error) {
		err = db.Change(ctx, func(tx *store.Tx) error {
			var err error
			updated, err = hitl.Apply(ctx, tx, task.ID, action, hitl.ChannelControlAPI, []byte(body))
			return err
		})
		return updated, err
	}
	var pending []store.ActorMessage
	if reply != "" {
		replied, err := apply("reply", `{"text":"`+reply+`"}`)
		if err != nil || replied.Revision != task.Revision+1 || replied.State != store.Running ||
			len(replied.Steering) != len(task.Steering) {
			t.Fatalf("ordinary reply changed the wrong task snapshot: %+v (%v)", replied, err)
		}
	}
	if retainedBlocker {
		stillOpen, err := db.OpenAttention(ctx, task.ID)
		if err != nil || stillOpen.ID != old.ID {
			t.Fatalf("reply did not retain the original blocker: %+v (%v)", stillOpen, err)
		}
		// Mirror the in-place task metadata writes made by saveDriverIdentity
		// and the fresh Lead turn's session reset.
		for _, session := range []string{"replacement-session", ""} {
			saved, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
				row.LeadSessionID = session
				return nil
			})
			if err != nil || saved.ExecutionGeneration != task.ExecutionGeneration {
				t.Fatalf("Lead session metadata write changed ownership: %+v (%v)", saved, err)
			}
		}
	}
	steered, err := apply("steer", `{"text":"`+steering+`"}`)
	if err != nil || steered.State != store.Running || steered.ExecutionGeneration != task.ExecutionGeneration {
		t.Fatalf("steer changed the wrong task snapshot: %+v (%v)", steered, err)
	}
	if retainedBlocker {
		pending, err = db.PendingActorMessages(ctx, task.ID, actor.ID)
		found := false
		for _, message := range pending {
			found = found || message.Kind == store.MailboxHumanReply && strings.Contains(string(message.Payload), reply)
		}
		if err != nil || !found {
			t.Fatalf("reply missing before timeout: %+v (%v)", pending, err)
		}
	}
	_, cursor, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	lead.events <- SessionEvent{Kind: SessionTurnFinished, Err: fmt.Errorf("Lead execution: %w\nBearer fixtureSecret", context.DeadlineExceeded)}
	if err := nextValue(t, ctx, result); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, store.ErrConflict) {
		t.Fatalf("adopted Lead exit = %v", err)
	}
	var paused store.Task
	for {
		paused, err = db.Task(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if paused.State == store.Reconcile {
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
			count, err := db.ActiveCount(context.WithoutCancel(ctx))
			t.Fatalf("adopted revision=%d steered revision=%d persisted state=%s active_slots=%d (%v)",
				task.Revision, steered.Revision, paused.State, count, err)
		}
	}
	if paused.ResumeState != store.Running || paused.ReplyText != reply ||
		!reflect.DeepEqual(paused.Steering, []string{steering}) {
		t.Fatalf("pause lost the running phase or human input: %+v", paused)
	}
	att, err := db.OpenAttention(ctx, task.ID)
	if err != nil || att.Kind != store.AttentionReconcile || att.Revision != paused.Revision ||
		!strings.Contains(att.Prompt, "running stage: Lead execution: context deadline exceeded") ||
		strings.Contains(att.Prompt, "fixtureSecret") || strings.ContainsAny(att.Prompt, "\r\n") {
		t.Fatalf("incorrect or unsafe reconcile Attention: %+v (%v)", att, err)
	}
	phase, cause, bound := audit.PauseEvidence(att)
	if !bound || phase != store.Running || !strings.Contains(cause.String(), "deadline exceeded") || strings.Contains(cause.String(), "fixtureSecret") {
		t.Fatalf("incorrect outbound pause evidence: %s, %q, %t", phase, cause.String(), bound)
	}
	if retainedBlocker {
		var retired store.Attention
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			retired, err = tx.Attention(task.ID, old.ID)
			return err
		}); err != nil || retired.Status != "resolved" || retired.ResolvedAt == nil ||
			retired.ResolvedByChannel != "" || retired.Response != "" || retired.Revision != old.Revision {
			t.Fatalf("original reminder was not retired without a human decision: %+v (%v)", retired, err)
		}
		events, _, _, err := db.Events(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		var attentionEvents []store.Attention
		for _, event := range events {
			if event.TaskID != task.ID || event.Type != "attention.changed" {
				continue
			}
			var changed store.Attention
			if err := json.Unmarshal(event.Payload, &changed); err != nil {
				t.Fatal(err)
			}
			attentionEvents = append(attentionEvents, changed)
		}
		if len(attentionEvents) != 2 || attentionEvents[0].ID != old.ID || attentionEvents[0].Status != "resolved" ||
			attentionEvents[1].ID != att.ID || attentionEvents[1].Status != "open" ||
			attentionEvents[1].Kind != store.AttentionReconcile || attentionEvents[1].Revision != paused.Revision {
			t.Fatalf("wrong attention events: %+v", attentionEvents)
		}
	}
	if count, err := db.ActiveCount(ctx); err != nil || count != 0 {
		t.Fatalf("paused execution still consumes capacity: %d (%v)", count, err)
	}
	close(admit)
	if claimed := nextValue(t, ctx, next); claimed.IssueNumber != 8 {
		t.Fatalf("expected next task to acquire the slot, got %+v", claimed)
	}
	recovery := func(att store.Attention) error {
		_, err := apply("resume", fmt.Sprintf(`{"text":"/resume","attention_id":%d,"revision":%d}`, att.ID, att.Revision))
		return err
	}
	if retainedBlocker {
		if err := recovery(old); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("stale blocker accepted for recovery: %v", err)
		}
	}
	if err := recovery(att); err != nil {
		t.Fatalf("valid recovery action rejected: %v", err)
	}
	if !retainedBlocker {
		return
	}
	saved, err := db.PendingActorMessages(ctx, task.ID, actor.ID)
	if err != nil || !reflect.DeepEqual(saved, pending) {
		t.Fatalf("pause and resume changed pending mailbox: before=%+v after=%+v (%v)", pending, saved, err)
	}
	resumed, ok, err := db.Claim(ctx, 2, []string{repo.Repo})
	if err != nil || !ok || resumed.ID != task.ID || resumed.State != store.Running {
		t.Fatalf("claim after /resume: %+v, %t (%v)", resumed, ok, err)
	}
	resumedLead := newMockDetached()
	recoveryEngine := &Engine{
		Store: db, LogRoot: logs, GitHub: &reconHost{t: t},
		Worktrees:   &startupFetchWorktrees{fakeWorktrees: &fakeWorktrees{t: t}, ws: ws},
		ResolveRepo: engine.ResolveRepo,
		Detached:    &DetachedSessions{New: func(ShimIdentity) DetachableSession { return resumedLead }},
	}
	recovered := make(chan error, 1)
	go func() { recovered <- recoveryEngine.Run(ctx, resumed) }()
	defer func() { cancel(); <-recovered }()
	if prompt := nextValue(t, ctx, resumedLead.initial); !strings.Contains(prompt, reply) {
		t.Fatalf("resumed Lead did not receive pending reply: %s", prompt)
	}
	// Completing the turn also waits for the controller to acknowledge the
	// send. Mailbox delivery alone does not wake task watchers.
	resumedLead.finish(t, `{"status":"answer","summary":"Proceeding with the first option"}`)
	if prompt := nextValue(t, ctx, resumedLead.initial); !strings.Contains(prompt, "Continue the work") {
		t.Fatalf("reply tried to restore the retired blocker: %s", prompt)
	}
	var delivered store.LeadReply
	if err := db.Change(ctx, func(tx *store.Tx) error {
		var err error
		delivered, err = tx.LastDeliveredLeadReply(task.ID)
		return err
	}); err != nil || delivered.Message != reply || delivered.AttentionID == nil ||
		*delivered.AttentionID != old.ID || delivered.Phase != store.NeedsInput {
		t.Fatalf("pending reply delivery was not persisted: %+v (%v)", delivered, err)
	}
}

type adoptedPushTimeoutWorktrees struct {
	*fakeWorktrees
	pushes int
	push   func() error
}

func (*adoptedPushTimeoutWorktrees) Commit(context.Context, Workspace) (string, error) {
	return "fixture-candidate", nil
}

func (*adoptedPushTimeoutWorktrees) FetchBase(_ context.Context, _ config.Repo, ws Workspace) (string, error) {
	return ws.BaseSHA, nil
}

func (w *adoptedPushTimeoutWorktrees) PushSHA(context.Context, config.Repo, Workspace, string) error {
	w.pushes++
	return w.push()
}

type adoptedDeliveryTimeoutHost struct {
	*reconHost
	create func() error
	find   func() error
	body   func() error
}

func (h *adoptedDeliveryTimeoutHost) CreatePR(context.Context, config.Repo, string, string, string) (merge.PullRequest, error) {
	return merge.PullRequest{}, h.create()
}

func (h *adoptedDeliveryTimeoutHost) FindPR(ctx context.Context, repo config.Repo, branch string) (merge.PullRequest, bool, error) {
	if h.find == nil {
		return h.reconHost.FindPR(ctx, repo, branch)
	}
	return merge.PullRequest{}, false, h.find()
}

func (h *adoptedDeliveryTimeoutHost) UpdatePRBody(context.Context, config.Repo, int, string) error {
	return h.body()
}

type adoptedDeliveryTimeoutCase struct {
	name, operation, effect                   string
	pushes, branchReads, creates, bodyUpdates int
}

func TestAdoptedPushTimeoutReleasesSlot(t *testing.T) {
	for _, tc := range []adoptedDeliveryTimeoutCase{
		{name: "push", operation: "push candidate", effect: "push:fixture-candidate", pushes: 1},
		{name: "branch read", operation: "read pushed branch", effect: "push:fixture-candidate", pushes: 1, branchReads: 1},
		{name: "create PR", operation: "create PR", effect: "create_pr:fixture-candidate", pushes: 1, branchReads: 1, creates: 1},
		{name: "same HEAD PR body", operation: "update PR body", effect: "update_pr_body:fixture-candidate", branchReads: 1, bodyUpdates: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAdoptedDeliveryTimeoutReleasesSlot(t, tc)
		})
	}
}

func testAdoptedDeliveryTimeoutReleasesSlot(t *testing.T, tc adoptedDeliveryTimeoutCase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := testRepo("unused")
	const branch = "cv/issue-63"
	dir, head := initGitWorkspace(t, root, branch)
	ws := Workspace{Dir: dir, Branch: branch, BaseSHA: head}
	worktrees := &adoptedPushTimeoutWorktrees{fakeWorktrees: &fakeWorktrees{t: t}}
	task := newResumeTask(t, db, repo.Repo, branch, 63)
	if tc.bodyUpdates != 0 {
		task, err = db.UpdateTask(ctx, task.ID, store.Running, func(current *store.Task) error {
			current.PRNumber = 63
			current.ReviewedBaseSHA = head
			current.ReviewReport = `{"baseline":"fixture-candidate"}`
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	if err := db.CommitDiscovery(ctx, task.Repo, now, []store.Task{
		{Repo: task.Repo, IssueKey: task.Repo + "#64", IssueNumber: 64, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	_, err = writeLeadCheckpoint(logs, task.ID, ws, ws.BaseSHA, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	actor := newLeadActor(task.ID, repo, filepath.Join(root, "lead-sessions"), ws)
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, func(active *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(logs, task, actor, active, "already sent")
			if err != nil {
				return err
			}
			return log.Close()
		})
	}); err != nil {
		t.Fatal(err)
	}
	var prior store.Attention
	var cursor int64
	seedBlocker := func(wantEffect string) error {
		// A normal done verdict retires its dialogue blocker on admission.
		// Seed an open blocker after the journal commits to exercise its
		// replacement during finalization.
		if err := db.Change(ctx, func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			if current.PendingEffect != wantEffect {
				return errors.New("delivery called before its intent was durable")
			}
			return tx.NewAttention(current, store.NeedsInput, "Retained blocker fixture")
		}); err != nil {
			return err
		}
		var err error
		prior, err = db.OpenAttention(ctx, task.ID)
		if err != nil {
			return err
		}
		_, cursor, _, err = db.Events(ctx, 0)
		return err
	}
	timeout := fmt.Errorf("%s: %w\nBearer fixturePushSecret %s", tc.operation, context.DeadlineExceeded, strings.Repeat("x", 500))
	worktrees.push = func() error {
		if err := seedBlocker("push:fixture-candidate"); err != nil {
			return err
		}
		if tc.branchReads == 0 {
			return timeout
		}
		return nil
	}
	branchReads, creates, bodyUpdates := 0, 0, 0
	host := &adoptedDeliveryTimeoutHost{reconHost: &reconHost{t: t, failIssue: true}}
	if tc.bodyUpdates != 0 {
		host.pr = merge.PullRequest{Number: 63, State: "open", Body: "prior body",
			URL: "https://example.test/pull/63", HeadBranch: branch, BaseBranch: repo.BaseBranch, HeadSHA: "fixture-candidate"}
	}
	host.branchSHA = func(branch string) (string, bool, error) {
		branchReads++
		if branch != task.Branch || worktrees.pushes != tc.pushes {
			return "", false, errors.New("unexpected branch read")
		}
		if tc.creates == 0 && tc.bodyUpdates == 0 {
			return "", false, timeout
		}
		return "fixture-candidate", true, nil
	}
	host.create = func() error {
		creates++
		current, err := db.Task(ctx, task.ID)
		if err != nil {
			return err
		}
		if tc.creates == 0 || branchReads != 1 || current.PendingEffect != tc.effect {
			return errors.New("create called without branch confirmation and durable create intent")
		}
		return timeout
	}
	host.body = func() error {
		bodyUpdates++
		if tc.bodyUpdates == 0 || branchReads != 1 || host.getPRs != 1 {
			return errors.New("body update called without branch and PR confirmation")
		}
		if err := seedBlocker(tc.effect); err != nil {
			return err
		}
		return timeout
	}
	lead := newMockDetached()
	engine := &Engine{
		Store: db, LogRoot: logs, Worktrees: worktrees, GitHub: host,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
		Detached: &DetachedSessions{
			Attach: func(_ context.Context, cfg SessionConfig, meta shim.Meta, anchor string) (DetachableSession, error) {
				if anchor != turnAnchor(&turn) || meta.ActorID != actor.ID || cfg.WorkDir != ws.Dir {
					return nil, errors.New("unexpected Lead adoption identity")
				}
				return lead, nil
			},
		},
	}
	ready, done, adoptedDone := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() {
		err := engine.ResumeActors(ctx, task,
			[]shim.Meta{{TaskID: task.ID, ActorID: actor.ID, Role: "lead", ShimPID: 4242}},
			func(err error) { ready <- err })
		done <- err
		adoptedDone <- err
	}()
	if err := nextValue(t, ctx, ready); err != nil {
		t.Fatalf("could not adopt Lead: %v", err)
	}
	dispatchCtx, stopDispatch := context.WithCancel(ctx)
	admit := make(chan struct{})
	next := make(chan store.Task, 1)
	stopped := make(chan struct{})
	changed, unwatch := db.WatchTask(task.ID)
	defer unwatch()
	go func() {
		defer close(stopped)
		scheduler.DispatchOwnedWithClaim(dispatchCtx, dispatchCtx, db, func(ctx context.Context, exclusions store.ClaimExclusion) (store.Task, bool, error) {
			select {
			case <-admit:
				return db.ClaimExcluding(ctx, 1, []string{task.Repo}, exclusions)
			default:
				return store.Task{}, false, nil
			}
		}, func(ctx context.Context, current store.Task) error {
			next <- current
			<-ctx.Done()
			return ctx.Err()
		}, nil, []scheduler.Adopted{{Task: task, Done: adoptedDone}}, nil)
	}()
	defer func() { stopDispatch(); <-stopped }()
	lead.events <- SessionEvent{Kind: SessionTurnFinished, leadSubmission: `{"status":"done","summary":"Delivered"}`}
	exit := nextValue(t, ctx, done)
	if !errors.Is(exit, context.DeadlineExceeded) || worktrees.pushes != tc.pushes ||
		branchReads != tc.branchReads || creates != tc.creates || bodyUpdates != tc.bodyUpdates {
		t.Fatalf("wrong delivery operations: pushes=%d reads=%d creates=%d body updates=%d exit=%v",
			worktrees.pushes, branchReads, creates, bodyUpdates, exit)
	}
	pauseDeadline := time.NewTimer(3 * time.Second)
	defer pauseDeadline.Stop()
	var paused store.Task
	var opened store.Attention
	for {
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			paused, err = tx.Task(task.ID)
			if err != nil || paused.State != store.Reconcile {
				return err
			}
			opened, err = tx.OpenAttention(task.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if paused.State == store.Reconcile {
			break
		}
		select {
		case <-changed:
		case <-pauseDeadline.C:
			close(admit)
			nextClaim := false
			select {
			case <-next:
				nextClaim = true
			case <-time.After(350 * time.Millisecond):
			}
			slots, _ := db.ActiveCount(ctx)
			attention, _ := db.OpenAttention(ctx, task.ID)
			t.Fatalf("delivery did not reconcile: state=%s pending=%s slots=%d attention=%s next_claim=%t",
				paused.State, paused.PendingEffect, slots, attention.Kind, nextClaim)
		}
	}
	if paused.ResumeState != store.Running || paused.PendingEffect != tc.effect ||
		opened.Kind != store.AttentionReconcile || opened.ID == prior.ID || opened.Revision != paused.Revision ||
		opened.Prompt != paused.ReconcileReason {
		t.Fatal("push intent and replacement reconcile Attention did not settle together")
	}
	// The scheduler names the running phase, then the diagnostic operation
	// chain: each delivery case may add its own wrapper operation (push,
	// branch read, create, body update) before the case-specific operation,
	// so require the phase prefix and bind the exact operation to the
	// timeout cause instead of assuming phase adjacency.
	phasePrefix := fmt.Sprintf("Execution paused during the %s stage: ", store.Running)
	if !strings.HasPrefix(opened.Prompt, phasePrefix) ||
		!strings.Contains(opened.Prompt, ": "+tc.operation+": context deadline exceeded") ||
		strings.Contains(opened.Prompt, "fixturePushSecret") || strings.ContainsAny(opened.Prompt, "\r\n") ||
		len([]rune(opened.Prompt)) > 300 {
		t.Fatalf("invalid reconcile diagnostic: %q", opened.Prompt)
	}
	phase, cause, bound := audit.PauseEvidence(opened)
	if !bound || phase != store.Running || !strings.Contains(cause.String(), "deadline exceeded") ||
		strings.Contains(cause.String(), "fixturePushSecret") || strings.ContainsAny(cause.String(), "\r\n") {
		t.Fatal("unsafe or missing outbound pause evidence")
	}
	events, _, _, err := db.Events(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	var attentions []store.Attention
	for _, event := range events {
		if event.TaskID == task.ID && event.Type == "attention.changed" {
			var att store.Attention
			if err := json.Unmarshal(event.Payload, &att); err != nil {
				t.Fatal(err)
			}
			attentions = append(attentions, att)
		}
	}
	if len(attentions) != 2 || attentions[0].ID != prior.ID || attentions[0].Status != "resolved" ||
		attentions[0].Revision != prior.Revision || attentions[0].ResolvedAt == nil ||
		attentions[0].ResolvedByChannel != "" || attentions[0].Response != "" ||
		attentions[1].ID != opened.ID || attentions[1].Status != "open" ||
		attentions[1].Revision != paused.Revision || attentions[1].Kind != store.AttentionReconcile {
		t.Fatal("reconcile did not retire the retained blocker and publish its replacement")
	}
	if slots, err := db.ActiveCount(ctx); err != nil || slots != 0 {
		t.Fatalf("finalized push still occupies capacity: slots=%d err=%v", slots, err)
	}
	close(admit)
	if claimed := nextValue(t, ctx, next); claimed.IssueNumber != 64 {
		t.Fatalf("unexpected next claim: issue=%d", claimed.IssueNumber)
	}
	stopDispatch()
	<-stopped

	// Resume must read the result of the recorded effect. A conflicting
	// branch or unavailable PR evidence precludes replay.
	readBacks := 0
	const lookupFailure = "could not read existing PR after create timeout"
	host.find = func() error {
		readBacks++
		return errors.New(lookupFailure)
	}
	if tc.bodyUpdates != 0 {
		host.getPRErr = errors.New(lookupFailure)
		host.onLifecycleRead = func() { readBacks++ }
	}
	host.branchSHA = func(branch string) (string, bool, error) {
		if branch != task.Branch || worktrees.pushes != 1 {
			t.Fatal("recovery read the wrong branch or replayed before readback")
		}
		readBacks++
		return "different-remote-commit", true, nil
	}
	apply := func(action, command string) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			body := fmt.Sprintf(`{"text":%q,"attention_id":%d,"revision":%d}`, command, opened.ID, opened.Revision)
			_, err := hitl.Apply(ctx, tx, task.ID, action, hitl.ChannelControlAPI, []byte(body))
			return err
		})
	}
	if err := apply("resolve_unmerged", "/resolve-unmerged"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("push pause accepted an unrelated recovery command: %v", err)
	}
	if err := apply("resume", "/resume"); err != nil {
		t.Fatalf("valid push recovery rejected: %v", err)
	}
	resumed, claimed, err := db.Claim(ctx, 2, []string{task.Repo})
	if err != nil || !claimed || resumed.ID != task.ID {
		t.Fatalf("claim after push recovery authorization: claimed=%t err=%v", claimed, err)
	}
	if err := engine.Run(ctx, resumed); err != nil {
		t.Fatal(err)
	}
	recovered, err := db.Task(ctx, task.ID)
	wantRecoveryCause := "different commit"
	if tc.creates != 0 || tc.bodyUpdates != 0 {
		wantRecoveryCause = lookupFailure
	}
	if err != nil || readBacks != 1 || worktrees.pushes != tc.pushes ||
		creates != tc.creates || bodyUpdates != tc.bodyUpdates || recovered.State != store.Reconcile ||
		recovered.PendingEffect != paused.PendingEffect || !strings.Contains(recovered.ReconcileReason, wantRecoveryCause) {
		t.Fatalf("recovery did not stop after proving the conflicting remote tip: reads=%d pushes=%d state=%s err=%v",
			readBacks, worktrees.pushes, recovered.State, err)
	}
}

func TestAdoptedLeadWorkerReplyFinalization(t *testing.T) {
	t.Run("retained timeout", func(t *testing.T) { testAdoptedLeadWorkerReply(t, false, false) })
	t.Run("parked reclaim timeout", func(t *testing.T) { testAdoptedLeadWorkerReply(t, true, false) })
	t.Run("retained delivery", func(t *testing.T) { testAdoptedLeadWorkerReply(t, false, true) })
}

func testAdoptedLeadWorkerReply(t *testing.T, parked, deliver bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := testRepo("unused")
	repo.Roles.Lead.Backend = config.BackendCodex
	origin := newOriginRepo(t)
	worktrees := newWorktrees(t, origin)
	ws := mustPrepare(t, worktrees, 63)
	task := newResumeTask(t, db, repo.Repo, ws.Branch, 63)
	now := time.Now()
	if err := db.CommitDiscovery(ctx, task.Repo, now, []store.Task{
		{Repo: task.Repo, IssueKey: task.Repo + "#64", IssueNumber: 64, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeLeadCheckpoint(logs, task.ID, ws, ws.BaseSHA, 0, true); err != nil {
		t.Fatal(err)
	}

	lead, worker := newMockDetached(), newMockDetached()
	lead.running, worker.running = true, true
	leadActor := newLeadActor(task.ID, repo, filepath.Join(root, "lead-sessions"), ws)
	const workerID = "w-fixture"
	workerWS, err := worktrees.CreateSubtask(ctx, ws, workerID)
	if err != nil {
		t.Fatal(err)
	}
	workerActor := store.Actor{
		ID: workerID, TaskID: task.ID, Role: "worker",
		Backend: config.BackendCodex, WorktreePath: workerWS.Dir,
		SessionDir: filepath.Join(root, "worker-sessions"), BaseSHA: workerWS.BaseSHA,
	}
	var metas []shim.Meta
	for _, actor := range []*store.Actor{&leadActor, &workerActor} {
		turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			if err := tx.CreateActor(actor); err != nil {
				return err
			}
			return tx.StartActorTurn(&turn, func(active *store.ActorTurn) error {
				log, err := runlog.PrepareActorLog(logs, task, *actor, active, "already sent")
				if err != nil {
					return err
				}
				return log.Close()
			})
		}); err != nil {
			t.Fatal(err)
		}
		metas = append(metas, shim.Meta{TaskID: task.ID, ActorID: actor.ID, Role: actor.Role, ShimPID: 4242})
	}

	engine := &Engine{
		Store: db, LogRoot: logs, GitHub: &reconHost{t: t}, Worktrees: worktrees,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
		Detached: &DetachedSessions{Attach: func(_ context.Context, _ SessionConfig, meta shim.Meta, _ string) (DetachableSession, error) {
			switch meta.ActorID {
			case leadActor.ID:
				return lead, nil
			case workerActor.ID:
				return worker, nil
			default:
				return nil, errors.New("unexpected adoption")
			}
		}},
	}
	host := &fakePRHost{branchHead: func(branch string) string {
		cmd := exec.CommandContext(ctx, "git", "-C", origin, "rev-parse", "--verify", "refs/heads/"+branch)
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}}
	if deliver {
		engine.GitHub = host
		engine.DrainMode = func(context.Context) (string, error) {
			if host.published != 0 {
				return "stage", nil
			}
			return "", nil
		}
	}
	ready, result, adoptedDone := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	resumeDone := make(chan struct{})
	go func() {
		defer close(resumeDone)
		err := engine.ResumeActors(ctx, task, metas, func(err error) { ready <- err })
		result <- err
		adoptedDone <- err
	}()
	defer func() { cancel(); <-resumeDone }()
	if err := nextValue(t, ctx, ready); err != nil {
		t.Fatal(err)
	}
	next := make(chan store.Task, 1)
	dispatched := make(chan struct{})
	admit := make(chan struct{})
	reclaim := make(chan struct{})
	reclaimed := make(chan store.Task, 1)
	wake := make(chan struct{}, 1)
	go func() {
		defer close(dispatched)
		var reclaimedOnce bool
		scheduler.DispatchOwnedWithClaim(ctx, ctx, db, func(ctx context.Context, exclude store.ClaimExclusion) (store.Task, bool, error) {
			select {
			case <-admit:
			default:
				select {
				case <-reclaim:
					if reclaimedOnce {
						return store.Task{}, false, nil
					}
				default:
					return store.Task{}, false, nil
				}
			}
			current, ok, err := db.ClaimExcluding(ctx, 1, []string{repo.Repo}, exclude)
			if ok && current.ID == task.ID {
				reclaimedOnce = true
				reclaimed <- current
			}
			return current, ok, err
		}, func(ctx context.Context, current store.Task) error {
			next <- current
			<-ctx.Done()
			return ctx.Err()
		}, wake, []scheduler.Adopted{{Task: task, Done: adoptedDone}}, nil)
	}()
	defer func() { cancel(); <-dispatched }()
	changed, unwatch := db.WatchTask(task.ID)
	defer unwatch()
	lead.finish(t, `{"status":"needs_input","question":"Which option?"}`)
	for {
		current, err := db.Task(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State == store.NeedsInput {
			break
		}
		select {
		case <-changed:
		case err := <-result:
			t.Fatalf("adopted controller ended before asking: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	old, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if slots, err := db.ActiveCount(ctx); err != nil || slots != 1 {
		t.Fatalf("waiting with a live Worker uses %d slots (%v)", slots, err)
	}
	if parked {
		worker.finish(t, "The Worker finished before the reply")
		for {
			slots, err := db.ActiveCount(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if slots == 0 {
				break
			}
			nextValue(t, ctx, changed)
		}
	}
	apply := func(action, text string, attention store.Attention) error {
		raw := fmt.Appendf(nil, `{"text":%q,"attention_id":%d,"revision":%d}`, text, attention.ID, attention.Revision)
		return db.Change(ctx, func(tx *store.Tx) error {
			_, err := hitl.Apply(ctx, tx, task.ID, action, hitl.ChannelControlAPI, raw)
			return err
		})
	}
	if err := apply("reply", "Use option one", old); err != nil {
		t.Fatal(err)
	}
	awakened, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if parked {
		if awakened.State != store.Queued || awakened.ExecutionGeneration <= task.ExecutionGeneration {
			t.Fatalf("parked reply did not request a new claim: %+v", awakened)
		}
		close(reclaim)
		wake <- struct{}{}
		claim := nextValue(t, ctx, reclaimed)
		if claim.State != store.Running || claim.ExecutionGeneration <= awakened.ExecutionGeneration {
			t.Fatalf("parked controller did not get a new claim: %+v", claim)
		}
	} else if awakened.State != store.Running {
		t.Fatalf("reply did not resume in place: %+v", awakened)
	}
	if prompt := nextValue(t, ctx, lead.initial); !strings.Contains(prompt, "Use option one") {
		t.Fatalf("reply not delivered to the same Lead: %s", prompt)
	}
	_, cursor, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if deliver {
		if err := os.WriteFile(filepath.Join(ws.Dir, "delivery.txt"), []byte("option one\n"), 0600); err != nil {
			t.Fatal(err)
		}
		worker.finish(t, "The Worker finished after the reply")
		if prompt := nextValue(t, ctx, lead.steers); !strings.Contains(prompt, "The Worker finished after the reply") {
			t.Fatalf("Worker result did not reach the resumed Lead: %s", prompt)
		}
		lead.finish(t, doneVerdict())
		if err := nextValue(t, ctx, result); err != nil {
			t.Fatalf("resumed Lead could not deliver: %v", err)
		}
	} else {
		timeout := fmt.Errorf("Lead execution: %w\nBearer fixtureSecret %s", context.DeadlineExceeded, strings.Repeat("x", 500))
		lead.fail(t, "", timeout)
		if err := nextValue(t, ctx, result); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, store.ErrConflict) {
			t.Fatalf("wrong adopted Lead exit: %v", err)
		}
	}
	var delivered store.LeadReply
	if err := db.Change(ctx, func(tx *store.Tx) error {
		var err error
		delivered, err = tx.LastDeliveredLeadReply(task.ID)
		return err
	}); err != nil || delivered.Message != "Use option one" || delivered.Phase != store.NeedsInput ||
		delivered.ResumePhase != store.Running || delivered.AttentionID == nil ||
		*delivered.AttentionID != old.ID || delivered.Channel != hitl.ChannelControlAPI {
		t.Fatalf("delivered reply lost its routing evidence: %+v (%v)", delivered, err)
	}
	if deliver {
		current, err := db.Task(ctx, task.ID)
		head, headErr := worktrees.Head(ctx, ws)
		if err != nil || current.State != store.Queued || current.ResumeState != store.Reviewing ||
			current.PRNumber != 17 || current.PendingEffect != "" || host.published != 1 ||
			headErr != nil || head == ws.BaseSHA || head != host.branchHead(ws.Branch) {
			t.Fatalf("ordinary delivery did not settle before stage drain: %+v (%v, %v)", current, err, headErr)
		}
		if open, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("completed delivery left an open blocker: %+v (%v)", open, err)
		}
		return
	}

	var current store.Task
	var open, retired store.Attention
	for {
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			current, err = tx.Task(task.ID)
			if err != nil || current.State != store.Reconcile {
				return err
			}
			open, err = tx.OpenAttention(task.ID)
			if err != nil {
				return err
			}
			retired, err = tx.Attention(task.ID, old.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if current.State == store.Reconcile {
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("Lead timeout left task in %s: %v", current.State, ctx.Err())
		}
	}
	if current.ResumeState != store.Running || current.PendingEffect != "" || open.Kind != store.AttentionReconcile ||
		open.ID == old.ID || open.Revision != current.Revision || open.Prompt != current.ReconcileReason ||
		retired.Status != "resolved" || retired.ResolvedAt == nil || retired.Revision != old.Revision ||
		retired.ResolvedByChannel != "" || retired.Response != "" {
		t.Fatalf("timeout did not atomically supersede the blocker: task=%+v open=%+v retired=%+v", current, open, retired)
	}
	if !strings.Contains(open.Prompt, "running stage: Lead execution: context deadline exceeded") ||
		strings.Contains(open.Prompt, "fixtureSecret") || strings.ContainsAny(open.Prompt, "\r\n") ||
		len([]rune(open.Prompt)) > 300 {
		t.Fatalf("unsafe or unbounded reconcile diagnostic: %q", open.Prompt)
	}
	phase, cause, bound := audit.PauseEvidence(open)
	if !bound || phase != store.Running || !strings.Contains(cause.String(), "deadline exceeded") ||
		strings.Contains(cause.String(), "fixtureSecret") || strings.ContainsAny(cause.String(), "\r\n") {
		t.Fatalf("wrong persisted recovery evidence: %s %q", phase, cause.String())
	}
	events, _, resync, err := db.Events(ctx, cursor)
	if err != nil || resync {
		t.Fatalf("could not replay finalization events: resync=%t (%v)", resync, err)
	}
	var attentionEvents []store.Attention
	for _, event := range events {
		if event.TaskID == task.ID && event.Type == "attention.changed" {
			var attention store.Attention
			if err := json.Unmarshal(event.Payload, &attention); err != nil {
				t.Fatal(err)
			}
			attentionEvents = append(attentionEvents, attention)
		}
	}
	if len(attentionEvents) != 2 || attentionEvents[0].ID != old.ID || attentionEvents[0].Status != "resolved" ||
		attentionEvents[1].ID != open.ID || attentionEvents[1].Status != "open" ||
		attentionEvents[1].Kind != store.AttentionReconcile || attentionEvents[1].Revision != open.Revision {
		t.Fatalf("unexpected finalization attention events: %+v", attentionEvents)
	}
	if slots, err := db.ActiveCount(ctx); err != nil || slots != 0 {
		t.Fatalf("reconciled task retained capacity: slots=%d (%v)", slots, err)
	}
	close(admit)
	wake <- struct{}{}
	if claimed := nextValue(t, ctx, next); claimed.IssueNumber != 64 {
		t.Fatalf("wrong task acquired the freed slot: issue=%d", claimed.IssueNumber)
	}
	if err := apply("resolve_unmerged", "/resolve-unmerged", open); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("merge recovery was accepted in the running stage: %v", err)
	}
	if err := apply("resume", "/resume --confirm", open); !errors.Is(err, hitl.ErrInvalid) {
		t.Fatalf("explicit replay was accepted without a journal: %v", err)
	}
	if err := apply("resume", "/resume", old); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("superseded blocker authorized a recovery: %v", err)
	}
	if err := apply("resume", "/resume", open); err != nil {
		t.Fatalf("the live reconcile Attention could not authorize resume: %v", err)
	}
}
