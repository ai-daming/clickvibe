package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const logRetention = 30 * 24 * time.Hour

type Maintenance struct {
	Repos          Repos
	Worktrees      *runner.Worktrees
	CleanupRuntime func(context.Context, store.Task) error
	RefreshSlots   func(context.Context)
}

func (m Maintenance) Run(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	var nextLogSweep time.Time
	for ctx.Err() == nil {
		if m.RefreshSlots != nil {
			m.RefreshSlots(ctx)
		}
		if err := m.cleanTerminalResources(ctx); err != nil && ctx.Err() == nil {
			log.Printf("clean terminal worktrees and run logs: %v", err)
		}
		if now := time.Now(); now.After(nextLogSweep) {
			nextLogSweep = now.Add(time.Hour)
			if err := m.expireLogs(ctx, now); err != nil && ctx.Err() == nil {
				log.Printf("expire run logs: %v", err)
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func (m Maintenance) cleanTerminalResources(ctx context.Context) error {
	tasks, err := m.Repos.Store.TerminalResources(ctx)
	if err != nil {
		return err
	}
	var result error
	for _, task := range tasks {
		if err := m.cleanTask(ctx, task); err != nil {
			result = errors.Join(result, fmt.Errorf("%s: %w", task.IssueKey, err))
		}
	}
	return result
}

func (m Maintenance) cleanTask(ctx context.Context, task store.Task) error {
	runs, err := m.Repos.Store.Runs(ctx, task.ID, true)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if task.State == store.Merged || recovery.ProcessMayBeLive(ctx, run.PID, run.ProcessStartTime) {
			return nil
		}
	}
	actors, err := m.Repos.Store.Actors(ctx, task.ID)
	if err != nil {
		return err
	}
	for _, actor := range actors {
		if actor.State == store.ActorRunning || recovery.ProcessMayBeLive(ctx, actor.PID, actor.ProcessStartTime) {
			return nil
		}
	}
	repo, err := m.Repos.Resolve(ctx, task.Repo)
	if errors.Is(err, store.ErrNotFound) {
		repo = config.Repo{Repo: task.Repo}
	} else if err != nil {
		return err
	}
	if err := m.Worktrees.Cleanup(ctx, repo, task.IssueNumber); err != nil {
		return err
	}
	if m.CleanupRuntime != nil {
		if err := m.CleanupRuntime(ctx, task); err != nil {
			return err
		}
	}
	if task.State == store.Merged {
		runs, err := m.Repos.Store.Runs(ctx, task.ID, false)
		if err != nil {
			return err
		}
		if err := runlog.RemoveTaskRunLogs(m.Repos.Config.LogRoot, task, runs); err != nil {
			return err
		}
	}
	return m.Repos.Store.MarkTerminalResourcesCleaned(ctx, task)
}

func (m Maintenance) expireLogs(ctx context.Context, now time.Time) error {
	cfg := m.Repos.Config
	expired := now.Add(-logRetention)
	paths, err := m.Repos.Store.ExpiredLogFiles(ctx, expired)
	if err != nil || len(paths) == 0 {
		return err
	}
	rootPath, err := filepath.Abs(cfg.LogRoot)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(rootPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	var result error
	for _, path := range paths {
		relative, err := filepath.Rel(rootPath, path)
		if err != nil || relative == "." || !filepath.IsLocal(relative) {
			result = errors.Join(result, errors.New("stored run log is outside log_root"))
			continue
		}
		if !strings.HasSuffix(relative, ".ndjson") && !strings.HasSuffix(relative, "-prompt.md") {
			continue
		}
		if err := root.Remove(relative); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}
