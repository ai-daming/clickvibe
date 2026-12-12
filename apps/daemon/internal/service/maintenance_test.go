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
