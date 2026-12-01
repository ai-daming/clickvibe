package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestLogRetentionExpiresCompletedFilesAndKeepsActiveFiles(t *testing.T) {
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
	task, claimed, err := db.Claim(ctx, 1, []store.RepoLimit{{Repo: repo, Limit: 1}})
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
	defer func() {
		run := active.Run
		run.Status = "done"
		_ = active.Finish(ctx, run)
	}()
	m := Maintenance{Repos: Repos{Config: config.Config{LogRoot: logRoot, LogRetentionDays: 30}, Store: db}}
	if err := m.expireLogs(ctx, now.Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{completed.Run.LogPath, completed.Run.PromptPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expired file remains: %s (%v)", path, err)
		}
	}
	for _, path := range []string{active.Run.LogPath, active.Run.PromptPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("active file was removed: %s (%v)", path, err)
		}
	}
}
