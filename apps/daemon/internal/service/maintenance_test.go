package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestLogRetentionKeepsRecoverableTasksAndExpiresCancelledLogs(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	repo := "fixture/retention"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	task, claimed, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !claimed {
		t.Fatalf("claim: %v %t", err, claimed)
	}
	logRoot := filepath.Join(root, "logs")
	completed, err := runlog.Open(ctx, db, logRoot, task, store.Run{TaskID: task.ID, Role: "lead"}, "old prompt")
	if err != nil {
		t.Fatal(err)
	}
	finished := completed.Run
	finished.Status = "done"
	if err := completed.Finish(ctx, finished); err != nil {
		t.Fatal(err)
	}
	active, err := runlog.Open(ctx, db, logRoot, task, store.Run{TaskID: task.ID, Role: "lead"}, "active prompt")
	if err != nil {
		t.Fatal(err)
	}
	m := Maintenance{Repos: Repos{Config: config.Config{LogRoot: logRoot}, Store: db}}
	expire := func() {
		t.Helper()
		if err := m.expireLogs(ctx, now.Add(31*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	transition := func(from, to string) {
		t.Helper()
		if _, err := db.UpdateTask(ctx, task.ID, from, func(task *store.Task) error {
			task.State = to
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	checkMaintenancePaths(t, true, completed.Run.LogPath, active.Run.LogPath)
	activeDone := active.Run
	activeDone.Status = "failed"
	if err := active.Finish(ctx, activeDone); err != nil {
		t.Fatal(err)
	}
	transition(store.Running, store.NeedsInput)
	expire()
	checkMaintenancePaths(t, true, completed.Run.LogPath, active.Run.LogPath, active.Run.PromptPath)
	transition(store.NeedsInput, store.Cancelled)
	expire()
	checkMaintenancePaths(t, false, completed.Run.LogPath, completed.Run.PromptPath, active.Run.LogPath, active.Run.PromptPath)
}

func TestMergedTaskReclaimsWorktreesAndRawLogsWithRetry(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	const repo = "fixture/delivery"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	var pending []store.Task
	for _, number := range []int{1, 2, 3} {
		pending = append(pending, store.Task{IssueKey: fmt.Sprintf("%s#%d", repo, number), Repo: repo,
			IssueNumber: number, State: store.Queued, CreatedAt: now})
	}
	if err := db.CommitDiscovery(ctx, repo, now, pending, nil); err != nil {
		t.Fatal(err)
	}
	claim := func() store.Task {
		t.Helper()
		task, ok, err := db.Claim(ctx, 3, []string{repo})
		if err != nil || !ok {
			t.Fatalf("claim: %t %v", ok, err)
		}
		return task
	}
	merged, paused, active := claim(), claim(), claim()
	workRoot, logRoot := filepath.Join(root, "work"), filepath.Join(root, "logs")
	cache := filepath.Join(workRoot, "fixture__delivery", "repo.git")
	worktreeRoot := filepath.Join(filepath.Dir(cache), "worktrees")
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.CommandContext(ctx, "git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, output, err)
		}
	}
	git("init", "--bare", cache)
	source := filepath.Join(root, "source")
	git("init", source)
	git("-C", source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base")
	git("-C", source, "push", cache, "HEAD:refs/heads/main")
	git("--git-dir="+cache, "config", "remote.origin.url", "https://github.com/fixture/delivery.git")
	worktree := func(task store.Task) string {
		return filepath.Join(worktreeRoot, fmt.Sprintf("issue-%d", task.IssueNumber))
	}
	for _, task := range []store.Task{merged, paused, active} {
		git("--git-dir="+cache, "worktree", "add", "--detach", worktree(task), "refs/heads/main")
	}
	subtree := filepath.Join(worktreeRoot, fmt.Sprintf("%d-sub-check", merged.IssueNumber))
	git("--git-dir="+cache, "worktree", "add", "--detach", subtree, "refs/heads/main")
	logged := func(task store.Task, role string) *runlog.Writer {
		t.Helper()
		w, err := runlog.Open(ctx, db, logRoot, task, store.Run{TaskID: task.ID, Role: role}, "saved prompt")
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	finish := func(w *runlog.Writer) {
		t.Helper()
		run := w.Run
		run.Status, run.Summary = "done", "delivery summary"
		if err := w.Finish(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	lead, worker, pausedLog, activeLog := logged(merged, "lead"), logged(merged, "worker"), logged(paused, "lead"), logged(active, "worker")
	finish(lead)
	finish(worker)
	finish(pausedLog)
	moveTask := func(task store.Task, state string) {
		t.Helper()
		if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
			task.State = state
			task.PRURL = "https://github.com/fixture/delivery/pull/7"
			task.ReviewReport = "build and tests passed"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	diagnosticPath := func(task store.Task) string {
		t.Helper()
		id, err := runlog.WriteMergeCheckDiagnostic(logRoot, task.ID, "check failed")
		if err != nil {
			t.Fatal(err)
		}
		path := runlog.MergeCheckDiagnosticPath(logRoot, task.ID, id)
		if path == "" {
			t.Fatal("missing check diagnostic")
		}
		return path
	}
	mergedDiagnostic, pausedDiagnostic := diagnosticPath(merged), diagnosticPath(paused)
	retained := filepath.Join(filepath.Dir(activeLog.Run.LogPath), "run-100-worker.ndjson")
	if err := os.WriteFile(retained, []byte("personal history"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&store.Actor{ID: "w-retained", TaskID: active.ID, Role: "worker", WorkerIdentity: "W-retained"}); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO actor_turns(id,task_id,actor_id,turn_index,trigger_kind,status,log_path,started_at,finished_at) VALUES(100,?,'w-retained',1,'initial','done',?,1,2)`, active.ID, retained)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	moveTask(merged, store.Merged)
	moveTask(paused, store.Reconcile)
	moveTask(active, store.Merged)
	// A displaced file exercises a mid-cleanup error after the worktrees and
	// the first run log have already been reclaimed.
	displaced := worker.Run.LogPath + ".backup"
	if err := os.Rename(worker.Run.LogPath, displaced); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(worker.Run.LogPath, 0o700); err != nil {
		t.Fatal(err)
	}
	workerCleanups := make(map[string]int)
	m := Maintenance{
		Repos:     Repos{Config: config.Config{LogRoot: logRoot}, Store: db},
		Worktrees: &runner.Worktrees{Root: workRoot},
		CleanupRuntime: func(_ context.Context, task store.Task) error {
			workerCleanups[task.ID]++
			return nil
		},
	}
	if err := m.cleanTerminalResources(ctx); err == nil {
		t.Fatal("cleanup did not report the obstructed raw log")
	}
	checkMaintenancePaths(t, false, worktree(merged), subtree, lead.Run.LogPath)
	checkMaintenancePaths(t, true, worktree(paused), pausedLog.Run.LogPath, worktree(active), activeLog.Run.LogPath)
	if err := os.Remove(worker.Run.LogPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(displaced, worker.Run.LogPath); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := m.cleanTerminalResources(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(workerCleanups) != 1 || workerCleanups[merged.ID] != 2 {
		t.Fatalf("worker cleanup must retry only the eligible merged task: %v", workerCleanups)
	}
	checkMaintenancePaths(t, false, worker.Run.LogPath, mergedDiagnostic)
	checkMaintenancePaths(t, true, lead.Run.PromptPath, worker.Run.PromptPath, worktree(paused), pausedLog.Run.LogPath,
		worktree(active), activeLog.Run.LogPath)
	task, runs, _, err := db.TaskDetails(ctx, merged.ID)
	if err != nil || task.PRURL == "" || task.ReviewReport != "build and tests passed" ||
		len(runs) != 2 || runs[0].Summary != "delivery summary" || runs[0].LogPath != "" || runs[1].LogPath != "" {
		t.Fatalf("delivery evidence after cleanup: task=%+v runs=%+v error=%v", task, runs, err)
	}
	finish(activeLog)
	if err := m.cleanTerminalResources(ctx); err != nil {
		t.Fatal(err)
	}
	if len(workerCleanups) != 2 || workerCleanups[active.ID] != 1 {
		t.Fatalf("worker cleanup did not wait for the active run: %v", workerCleanups)
	}
	checkMaintenancePaths(t, false, worktree(active), activeLog.Run.LogPath)
	checkMaintenancePaths(t, true, retained)
	if run, err := db.Run(ctx, active.ID, 100); err != nil || run.LogPath != retained {
		t.Fatalf("lost Worker log: %+v %v", run, err)
	}
	if tasks, err := db.TerminalResources(ctx); err != nil || len(tasks) != 0 {
		t.Fatalf("cleanup loop: %+v %v", tasks, err)
	}
	checkMaintenancePaths(t, true, worktree(paused), pausedLog.Run.LogPath, pausedDiagnostic)
	if _, err := db.UpdateTask(ctx, paused.ID, store.Reconcile, func(task *store.Task) error {
		task.State = store.Cancelled
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.cleanTerminalResources(ctx); err != nil {
		t.Fatal(err)
	}
	checkMaintenancePaths(t, false, pausedDiagnostic)
}

func checkMaintenancePaths(t *testing.T, present bool, paths ...string) {
	t.Helper()
	for _, path := range paths {
		_, err := os.Stat(path)
		if (present && err != nil) || (!present && !errors.Is(err, os.ErrNotExist)) {
			t.Fatalf("path %s present=%t, stat=%v", path, present, err)
		}
	}
}

func TestStorageSweepExpiresWebSessions(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now()
	expired, active := [32]byte{1}, [32]byte{2}
	session, err := db.SetupWebAuth(ctx, "admin", "test-hash", expired, now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatal("could not set up auth fixture")
	}
	if _, err := db.CreateWebSession(ctx, session.User.ID, "test-hash", active, now); err != nil {
		t.Fatal("could not create active auth fixture")
	}

	m := Maintenance{Repos: Repos{Store: db}}
	m.sweepStorage(ctx, now)
	if removed, err := db.DeleteExpiredWebSessions(ctx, now); err != nil || removed != 0 {
		t.Fatal("hourly storage sweep left an expired session")
	}
	if _, err := db.LookupWebSession(ctx, active, now); err != nil {
		t.Fatal("hourly storage sweep removed an active session")
	}
}

// continueCleanupFixture is a merged task with its round-1 worktree registered
// in the repository cache — the shape the maintenance tick selects for
// terminal cleanup — plus a maintenance whose runtime cleanup is counted.
type continueCleanupFixture struct {
	db              *store.Store
	merged          store.Task
	cache, round1   string
	logRoot         string
	worktreeRoot    string
	m               Maintenance
	runtimeCleanups *int
}

func newContinueCleanupFixture(t *testing.T) continueCleanupFixture {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now()
	const repo = "fixture/continue"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	merged, claimed, err := db.Claim(ctx, 3, []string{repo})
	if err != nil || !claimed {
		t.Fatalf("claim: %t %v", claimed, err)
	}
	workRoot, logRoot := filepath.Join(root, "work"), filepath.Join(root, "logs")
	cache := filepath.Join(workRoot, "fixture__continue", "repo.git")
	f := continueCleanupFixture{
		db: db, merged: merged, cache: cache, logRoot: logRoot,
		worktreeRoot:    filepath.Join(filepath.Dir(cache), "worktrees"),
		runtimeCleanups: new(int),
	}
	f.git(t, "init", "--bare", cache)
	source := filepath.Join(root, "source")
	f.git(t, "init", source)
	f.git(t, "-C", source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base")
	f.git(t, "-C", source, "push", cache, "HEAD:refs/heads/main")
	f.git(t, "--git-dir="+cache, "config", "remote.origin.url", "https://github.com/fixture/continue.git")
	f.round1 = filepath.Join(f.worktreeRoot, "issue-1")
	f.git(t, "--git-dir="+cache, "worktree", "add", "--detach", f.round1, "refs/heads/main")
	if _, err := db.UpdateTask(ctx, merged.ID, store.Running, func(task *store.Task) error {
		task.State = store.Merged
		task.Branch = "clickvibe/issue-1"
		task.PRNumber = 47
		task.PRURL = "https://github.com/fixture/continue/pull/47"
		task.PartialDelivery = &store.TaskPartialDelivery{TurnID: 3, Remaining: "- [ ] 真实机构验收"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The stored snapshot is the revision the cleanup selects and compares
	// against; the claimed one predates the merge.
	if f.merged, err = db.Task(ctx, merged.ID); err != nil {
		t.Fatal(err)
	}
	f.m = Maintenance{
		Repos:     Repos{Config: config.Config{LogRoot: logRoot}, Store: db},
		Worktrees: &runner.Worktrees{Root: workRoot},
		CleanupRuntime: func(context.Context, store.Task) error {
			*f.runtimeCleanups++
			return nil
		},
	}
	return f
}

func (f continueCleanupFixture) git(t *testing.T, args ...string) {
	t.Helper()
	if output, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s %v", args, output, err)
	}
}

// loggedRun opens the run log of a round's Lead for the task.
func (f continueCleanupFixture) loggedRun(t *testing.T, task store.Task, prompt string) *runlog.Writer {
	t.Helper()
	w, err := runlog.Open(t.Context(), f.db, f.logRoot, task, store.Run{TaskID: task.ID, Role: "lead"}, prompt)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func finishRun(t *testing.T, w *runlog.Writer) {
	t.Helper()
	run := w.Run
	run.Status = "done"
	if err := w.Finish(t.Context(), run); err != nil {
		t.Fatal(err)
	}
}

// selectedForCleanup checks that the maintenance tick selects the merged task
// and returns the selection.
func (f continueCleanupFixture) selectedForCleanup(t *testing.T) store.Task {
	t.Helper()
	selected, err := f.db.TerminalResources(t.Context())
	if err != nil || len(selected) != 1 || selected[0].ID != f.merged.ID {
		t.Fatalf("terminal selection = %+v (%v)", selected, err)
	}
	return selected[0]
}

// driveLooks numbers the cleanup's looks and hands each one to act together
// with the store-backed verdict of the selected task, so a test commits the
// continue transition inside the look that opens the window it pins, before
// or after reading that verdict. The looks of this fixture, a merged task
// without a managed state directory: under the repository lock (1), before
// the runtime cleanup (2) and before the run-log removal (3); a refused final
// mark looks once more (4).
func (f *continueCleanupFixture) driveLooks(act func(look int, ctx context.Context, task store.Task, verdict func(context.Context) (bool, error)) (bool, error)) *int {
	looks := new(int)
	f.m.recheckTerminal = func(task store.Task) func(context.Context) (bool, error) {
		production := f.m.terminalRecheck(task)
		return func(ctx context.Context) (bool, error) {
			*looks++
			return act(*looks, ctx, task, production)
		}
	}
	return looks
}

// continueTask is what the continue action does: the store transition that
// puts the merged task back in the queue without its round's branch, pull
// request and partial-delivery record.
func continueTask(ctx context.Context, db *store.Store, taskID string) error {
	_, err := db.ContinuePartialDeliveryRound(ctx, taskID)
	return err
}

// requireRepoLockHeld fails unless the repository lock is held by someone
// else, here by the cleanup whose look is running.
func requireRepoLockHeld(t *testing.T, f continueCleanupFixture) {
	t.Helper()
	probe, err := os.OpenFile(filepath.Join(filepath.Dir(f.cache), "cache.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := sysproc.TryLock(probe); !errors.Is(err, sysproc.ErrLockBusy) {
		t.Fatalf("the look under test runs outside the repository lock: %v", err)
	}
}

// requireCleanedAtTheNextTerminalState ends the continued round and checks
// that the tick, run again, cleans every round's leftovers.
func requireCleanedAtTheNextTerminalState(t *testing.T, f continueCleanupFixture, leftovers ...string) {
	t.Helper()
	if _, err := f.db.UpdateTask(t.Context(), f.merged.ID, store.Queued, func(task *store.Task) error {
		task.State = store.Merged
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requireCleaned(t, f, leftovers...)
}

// requireCleaned runs the tick again on the task, which must still be
// selected: a cleanup that met the continue race must have left the task
// unmarked, so this run cleans every round's leftovers.
func requireCleaned(t *testing.T, f continueCleanupFixture, leftovers ...string) {
	t.Helper()
	ctx := t.Context()
	f.m.recheckTerminal = nil
	if err := f.m.cleanTerminalResources(ctx); err != nil {
		t.Fatalf("the continued round's terminal cleanup failed: %v", err)
	}
	for _, path := range leftovers {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("terminal cleanup left %s in place: %v", path, err)
		}
	}
	if tasks, err := f.db.TerminalResources(ctx); err != nil || len(tasks) != 0 {
		t.Fatalf("terminal resources after the cleanup: %+v (%v)", tasks, err)
	}
}

// TestContinueDuringCleanupSkipsTheNextRoundsResources pins the first window
// of the cleanup race a continued task must not lose: the continue transition
// commits while the terminal cleanup holds the repository lock and is about
// to remove the issue's worktrees. The look under the lock then finds the task
// no longer terminal at the selected revision, removes nothing, and the step
// reports no failure. The next terminal state cleans every round's leftovers.
func TestContinueDuringCleanupSkipsTheNextRoundsResources(t *testing.T) {
	ctx := t.Context()
	f := newContinueCleanupFixture(t)
	f.driveLooks(func(look int, ctx context.Context, task store.Task, verdict func(context.Context) (bool, error)) (bool, error) {
		if look == 1 {
			requireRepoLockHeld(t, f)
			if err := continueTask(ctx, f.db, task.ID); err != nil {
				return false, err
			}
		}
		return verdict(ctx)
	})
	if err := f.m.cleanTask(ctx, f.selectedForCleanup(t)); err != nil {
		t.Fatalf("a continued task turned the terminal cleanup into a failure: %v", err)
	}
	if *f.runtimeCleanups != 0 {
		t.Fatalf("a stale terminal cleanup still ran %d runtime cleanups", *f.runtimeCleanups)
	}
	checkMaintenancePaths(t, true, f.round1)
	// The next round starts on its fresh branch while the leftover of the
	// first round is still in place.
	round2 := filepath.Join(f.worktreeRoot, "issue-1-r2")
	f.git(t, "--git-dir="+f.cache, "worktree", "add", "-b", "clickvibe/issue-1-r2", round2, "refs/heads/main")
	if stored, err := f.db.Task(ctx, f.merged.ID); err != nil || stored.State != store.Queued {
		t.Fatalf("continued task = %+v (%v)", stored, err)
	}
	requireCleanedAtTheNextTerminalState(t, f, f.round1, round2)
}

// TestContinueAfterTheLockedRemovalSkipsTheRuntimeCleanup pins the second
// window: the worktree cleanup found the task terminal and removed the
// earlier round's worktree, and the continue transition commits before the
// look that precedes the runtime cleanup. That cleanup must then not run,
// and the step reports no failure.
func TestContinueAfterTheLockedRemovalSkipsTheRuntimeCleanup(t *testing.T) {
	ctx := t.Context()
	f := newContinueCleanupFixture(t)
	looks := f.driveLooks(func(look int, ctx context.Context, task store.Task, verdict func(context.Context) (bool, error)) (bool, error) {
		if look == 2 {
			if err := continueTask(ctx, f.db, task.ID); err != nil {
				return false, err
			}
		}
		return verdict(ctx)
	})
	if err := f.m.cleanTask(ctx, f.selectedForCleanup(t)); err != nil {
		t.Fatalf("a continue after the locked removal turned the terminal cleanup into a failure: %v", err)
	}
	if *looks != 2 {
		t.Fatalf("looks = %d, want the locked one and the one before the runtime cleanup", *looks)
	}
	if *f.runtimeCleanups != 0 {
		t.Fatalf("a task that had started its next round had its runtime cleaned %d times", *f.runtimeCleanups)
	}
	checkMaintenancePaths(t, false, f.round1)
	if stored, err := f.db.Task(ctx, f.merged.ID); err != nil || stored.State != store.Queued {
		t.Fatalf("continued task = %+v (%v)", stored, err)
	}
	// Nothing is left to reclaim here, so the next tick proves the task was
	// left unmarked by selecting it again and running its runtime cleanup.
	requireCleanedAtTheNextTerminalState(t, f)
	if *f.runtimeCleanups != 1 {
		t.Fatalf("runtime cleanups = %d, want the next tick to select the continued task again", *f.runtimeCleanups)
	}
}

// TestContinueDuringTheRuntimeCleanupKeepsTheNextRoundsLog pins the third
// window: the continue transition commits while the runtime cleanup runs, and
// the next round's Lead is already writing its run log. The look before the
// run-log removal then finds the task moved on, the log of the live round is
// not deleted, and the step reports no failure.
func TestContinueDuringTheRuntimeCleanupKeepsTheNextRoundsLog(t *testing.T) {
	ctx := t.Context()
	f := newContinueCleanupFixture(t)
	finished := f.loggedRun(t, f.merged, "round 1 prompt")
	finishRun(t, finished)
	var round2 *runlog.Writer
	f.m.CleanupRuntime = func(runtimeCtx context.Context, task store.Task) error {
		*f.runtimeCleanups++
		if *f.runtimeCleanups != 1 { // the next terminal state's cleanup is ordinary
			return nil
		}
		if err := continueTask(runtimeCtx, f.db, task.ID); err != nil {
			return err
		}
		// The continued round is claimed and its Lead opens a run log before
		// the runtime cleanup returns.
		continued, err := f.db.Task(runtimeCtx, task.ID)
		if err != nil {
			return err
		}
		round2, err = runlog.Open(runtimeCtx, f.db, f.logRoot, continued, store.Run{TaskID: continued.ID, Role: "lead"}, "round 2 prompt")
		return err
	}
	if err := f.m.cleanTask(ctx, f.selectedForCleanup(t)); err != nil {
		t.Fatalf("a continue during the runtime cleanup was reported as a cleanup failure: %v", err)
	}
	if *f.runtimeCleanups != 1 {
		t.Fatalf("runtime cleanups = %d, want 1", *f.runtimeCleanups)
	}
	checkMaintenancePaths(t, true, finished.Run.LogPath, round2.Run.LogPath)
	finishRun(t, round2)
	requireCleanedAtTheNextTerminalState(t, f, f.round1, finished.Run.LogPath, round2.Run.LogPath)
}

// TestContinueAfterTheLastLookIsNotAFailure pins the last window: the continue
// transition commits right after the look that precedes the run-log removal,
// so that removal still reclaims the finished round's log, and the final mark
// then refuses the moved task. That refusal is the same race and is not
// reported as a cleanup failure; the task stays unmarked.
func TestContinueAfterTheLastLookIsNotAFailure(t *testing.T) {
	ctx := t.Context()
	f := newContinueCleanupFixture(t)
	finished := f.loggedRun(t, f.merged, "round 1 prompt")
	finishRun(t, finished)
	looks := f.driveLooks(func(look int, ctx context.Context, task store.Task, verdict func(context.Context) (bool, error)) (bool, error) {
		still, err := verdict(ctx)
		if err != nil || look != 3 {
			return still, err
		}
		return still, continueTask(ctx, f.db, task.ID)
	})
	if err := f.m.cleanTask(ctx, f.selectedForCleanup(t)); err != nil {
		t.Fatalf("a continue after the last look was reported as a cleanup failure: %v", err)
	}
	if *looks != 4 {
		t.Fatalf("looks = %d, want the three before the steps and the refused final mark's", *looks)
	}
	if *f.runtimeCleanups != 1 {
		t.Fatalf("runtime cleanups = %d, want 1", *f.runtimeCleanups)
	}
	checkMaintenancePaths(t, false, f.round1, finished.Run.LogPath)
	if stored, err := f.db.Task(ctx, f.merged.ID); err != nil || stored.State != store.Queued {
		t.Fatalf("continued task = %+v (%v)", stored, err)
	}
	// Nothing is left to reclaim here, so the next tick proves the refused
	// mark left the task unmarked: it selects the task again and runs its
	// runtime cleanup a second time.
	requireCleanedAtTheNextTerminalState(t, f)
	if *f.runtimeCleanups != 2 {
		t.Fatalf("runtime cleanups = %d, want the next tick to select the unmarked task again", *f.runtimeCleanups)
	}
}

// TestContinuedTaskIsCleanedAgainAfterItsNextTerminalState pins the ordinary
// sequence of a continued task: the earlier round's terminal cleanup has run
// to its mark by the time the human continues the task. The transition must
// leave the task selectable again, or the next round's leftovers would never
// be reclaimed.
func TestContinuedTaskIsCleanedAgainAfterItsNextTerminalState(t *testing.T) {
	ctx := t.Context()
	f := newContinueCleanupFixture(t)
	if err := f.m.cleanTerminalResources(ctx); err != nil {
		t.Fatal(err)
	}
	if selected, err := f.db.TerminalResources(ctx); err != nil || len(selected) != 0 {
		t.Fatalf("the earlier round's cleanup left the task selected: %+v (%v)", selected, err)
	}
	checkMaintenancePaths(t, false, f.round1)
	if err := continueTask(ctx, f.db, f.merged.ID); err != nil {
		t.Fatal(err)
	}
	// The next round runs on its fresh branch and reaches a terminal state.
	round2 := filepath.Join(f.worktreeRoot, "issue-1-r2")
	f.git(t, "--git-dir="+f.cache, "worktree", "add", "-b", "clickvibe/issue-1-r2", round2, "refs/heads/main")
	requireCleanedAtTheNextTerminalState(t, f, round2)
	if *f.runtimeCleanups != 2 {
		t.Fatalf("runtime cleanups = %d, want one per round", *f.runtimeCleanups)
	}
}

// TestCleanupSkipsATaskRevisedAfterSelection pins what a look compares: a
// task whose revision moved after the selection, here by a late write that
// leaves it merged, is not the selected snapshot the final mark would accept.
// The cleanup skips without a failure, as it does for a continue, and the
// next tick cleans it.
func TestCleanupSkipsATaskRevisedAfterSelection(t *testing.T) {
	ctx := t.Context()
	f := newContinueCleanupFixture(t)
	looks := f.driveLooks(func(look int, ctx context.Context, task store.Task, verdict func(context.Context) (bool, error)) (bool, error) {
		if look == 1 {
			if _, err := f.db.UpdateTask(ctx, task.ID, store.Merged, func(latest *store.Task) error {
				latest.ReviewReport = "a late report"
				return nil
			}); err != nil {
				return false, err
			}
		}
		return verdict(ctx)
	})
	if err := f.m.cleanTask(ctx, f.selectedForCleanup(t)); err != nil {
		t.Fatalf("a task revised after the selection turned the terminal cleanup into a failure: %v", err)
	}
	// The locked look reports the task stale; the look before the runtime
	// cleanup reads the same and ends the cleanup there.
	if *looks != 2 {
		t.Fatalf("looks = %d, want the locked one and the one before the runtime cleanup", *looks)
	}
	if *f.runtimeCleanups != 0 {
		t.Fatalf("a cleanup of a stale snapshot still ran %d runtime cleanups", *f.runtimeCleanups)
	}
	checkMaintenancePaths(t, true, f.round1)
	requireCleaned(t, f, f.round1)
}

// TestCleanupReportsARefusedMarkOfAnUnmovedTask pins the other half of the
// final mark's refusal: a conflict while the task is still the selected
// terminal revision is not the continue race and is reported as a failure.
func TestCleanupReportsARefusedMarkOfAnUnmovedTask(t *testing.T) {
	ctx := t.Context()
	f := newContinueCleanupFixture(t)
	f.m.markCleaned = func(context.Context, store.Task) error { return store.ErrConflict }
	if err := f.m.cleanTask(ctx, f.selectedForCleanup(t)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a refused mark of an unmoved task was swallowed: %v", err)
	}
}
