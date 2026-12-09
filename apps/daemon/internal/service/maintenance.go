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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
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
	var nextStorageSweep time.Time
	for ctx.Err() == nil {
		if m.RefreshSlots != nil {
			m.RefreshSlots(ctx)
		}
		if err := m.cleanTerminalResources(ctx); err != nil && ctx.Err() == nil {
			log.Printf("clean terminal worktrees and run logs: %v", err)
		}
		if now := time.Now(); !now.Before(nextStorageSweep) {
			nextStorageSweep = now.Add(time.Hour)
			m.sweepStorage(ctx, now)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func (m Maintenance) sweepStorage(ctx context.Context, now time.Time) {
	if err := m.expireLogs(ctx, now); err != nil && ctx.Err() == nil {
		log.Printf("expire run logs: %v", err)
	}
	if _, err := m.Repos.Store.DeleteExpiredWebSessions(ctx, now); err != nil && ctx.Err() == nil {
		log.Printf("expire web sessions: %v", err)
	}
	m.sweepAgentStorage(ctx, now)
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
	inactive, err := m.issueTempInactive(ctx, task.Repo, task.IssueNumber)
	if err != nil || !inactive {
		return err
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
	if err := runlog.RemoveMergeCheckDiagnostics(m.Repos.Config.LogRoot, task.ID); err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return fmt.Errorf("remove merge check diagnostics: %s", github.SummarizeDiagnostic(err.Error()))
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
