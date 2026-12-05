package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestMaintenancePreservesPersistedAgentOwners(t *testing.T) {
	ctx := t.Context()
	state := t.TempDir()
	db, err := store.Open(filepath.Join(state, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	now := time.Now()
	const repo = "Owner/Removed"
	seed := func(number int, status string) store.Task {
		t.Helper()
		candidate := store.Task{
			IssueKey: fmt.Sprintf("%s#%d", repo, number), Repo: repo,
			IssueNumber: number, State: status, CreatedAt: now,
		}
		if err := db.CommitDiscovery(ctx, repo, now, []store.Task{candidate}, nil); err != nil {
			t.Fatal(err)
		}
		tasks, _, err := db.Tasks(ctx, store.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			if task.IssueNumber == number {
				return task
			}
		}
		t.Fatalf("missing fixture issue %d", number)
		return store.Task{}
	}
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	startReview := func(task store.Task) store.Run {
		t.Helper()
		run, err := db.StartRun(ctx, store.Run{TaskID: task.ID, Stage: "review", Role: "reviewer"})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	detached := startReview(seed(1, store.Merged))
	if err := db.SetProcess(ctx, detached.ID, os.Getpid(), ""); err != nil {
		t.Fatal(err)
	}
	startReview(seed(2, store.Cancelled))
	startWorker := func(task store.Task) {
		t.Helper()
		if err := db.Change(ctx, func(tx *store.Tx) error {
			worker := store.Actor{ID: task.ID + ":w-1", TaskID: task.ID, Role: "worker", Backend: "codex"}
			if err := tx.CreateActor(&worker); err != nil {
				return err
			}
			return tx.StartActorTurn(&store.ActorTurn{TaskID: task.ID, ActorID: worker.ID}, nil)
		}); err != nil {
			t.Fatal(err)
		}
	}
	startWorker(seed(3, store.NeedsInput))
	// Even a finished run can retain an ambiguous process identity.
	uncertain := startReview(seed(4, store.Cancelled))
	if err := db.SetProcess(ctx, uncertain.ID, os.Getpid(), ""); err != nil {
		t.Fatal(err)
	}
	uncertain.Status = "interrupted"
	if err := db.FinishRun(ctx, uncertain); err != nil {
		t.Fatal(err)
	}
	// A cancelled task can still owe Reviewer cleanup after its runs exit.
	held := seed(5, store.Cancelled)
	db.HoldTask(held.ID, "Reviewer cleanup pending")
	startWorker(seed(7, store.Cancelled))
	stale := now.Add(-agentTempRetention - time.Hour)
	repoPath := filepath.Join(state, "agent-tmp", "owner__removed")
	otherIssue5 := filepath.Join(state, "agent-tmp", "other__repo", "issue-5")
	issuePath := func(number int) string {
		return filepath.Join(repoPath, fmt.Sprintf("issue-%d", number))
	}
	for i := 1; i <= 7; i++ {
		makeOldAgentScope(t, issuePath(i), stale)
	}
	makeOldAgentScope(t, otherIssue5, stale)
	m := Maintenance{Repos: Repos{Store: db}, Worktrees: &runner.Worktrees{StateDir: state}}
	m.sweepAgentStorage(ctx, now)
	checkMaintenancePaths(t, true, issuePath(1), issuePath(2), issuePath(3), issuePath(4), issuePath(5), issuePath(7), repoPath)
	checkMaintenancePaths(t, false, issuePath(6), otherIssue5)
	db.ReleaseTaskHold(held.ID)
	m.sweepAgentStorage(ctx, now)
	checkMaintenancePaths(t, false, issuePath(5))
}

func TestMaintenanceRunSweepsAgentStorageAtStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	state := t.TempDir()
	db, err := store.Open(filepath.Join(state, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	issue := filepath.Join(state, "agent-tmp", "former__repo", "issue-7")
	makeOldAgentScope(t, issue, time.Now().Add(-agentTempRetention-time.Hour))
	m := Maintenance{Repos: Repos{Store: db}, Worktrees: &runner.Worktrees{StateDir: state}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("startup maintenance did not sweep the orphan before the first periodic tick")
		case <-poll.C:
			if _, err := os.Lstat(issue); os.IsNotExist(err) {
				return
			}
		}
	}
}

func makeOldAgentScope(t *testing.T, issue string, stamp time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(issue, "task"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(issue, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}
