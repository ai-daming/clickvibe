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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

const (
	logRetention = 30 * 24 * time.Hour
	// cleanTickInterval is the maintenance cadence for terminal resources.
	cleanTickInterval = 10 * time.Second
)

type Maintenance struct {
	Repos          Repos
	Worktrees      *runner.Worktrees
	CleanupRuntime func(context.Context, store.Task) error
	RefreshSlots   func(context.Context)
	// logFailure is an unexported hook replacing log.Printf for the terminal
	// cleanup notice, letting tests observe the reporting cadence.
	logFailure func(string)
	// sweepSockets is an unexported hook replacing sysproc.SweepSocketBuckets,
	// letting tests observe the socket bucket sweep of the storage sweep.
	sweepSockets func() (int, error)
	// tickEvery is an unexported hook overriding cleanTickInterval in tests.
	tickEvery time.Duration
	// recheckTerminal is an unexported hook replacing the store-backed
	// terminal recheck, letting tests drive the continue transition into
	// any of the cleanup's looks. Nil keeps the store-backed recheck.
	recheckTerminal func(store.Task) func(context.Context) (bool, error)
	// markCleaned is an unexported hook replacing the final cleaned mark,
	// letting tests refuse it while the task is still selected.
	markCleaned func(context.Context, store.Task) error
}

// cleanFailureState remembers the last reported terminal cleanup failure so
// a persisting identical failure is logged once instead of on every tick.
type cleanFailureState struct {
	message string
	failed  bool
}

// reportCleanFailure reports a terminal cleanup failure when it first appears
// or changes, stays silent while it repeats unchanged, and reports a single
// recovery notice when the loop cleans again. Nothing is reported during
// shutdown.
func (m Maintenance) reportCleanFailure(ctx context.Context, state *cleanFailureState, err error) {
	if ctx.Err() != nil {
		return
	}
	logf := m.logFailure
	if logf == nil {
		logf = func(message string) { log.Printf("%s", message) }
	}
	if err == nil {
		if state.failed {
			state.failed, state.message = false, ""
			logf("clean terminal worktrees and run logs: recovered")
		}
		return
	}
	message := cleanNoticePrefix + cleanFailureLine(err)
	if state.failed && state.message == message {
		return
	}
	state.message, state.failed = message, true
	logf(message)
}

// cleanNoticePrefix names the terminal cleanup notice in the journal.
const cleanNoticePrefix = "clean terminal worktrees and run logs: "

// cleanFailureLine renders the per-task failures of one tick as one bounded
// line. They arrive joined with line breaks and every task's cause is already
// a phase-named single line; the notice that carries them must be one too,
// or a journal that reads a line at a time splits it.
func cleanFailureLine(err error) string {
	lines := strings.Split(err.Error(), "\n")
	for i, line := range lines {
		lines[i] = github.SummarizeCause(line)
	}
	return strings.Join(lines, "; ")
}

func (m Maintenance) Run(ctx context.Context) {
	interval := m.tickEvery
	if interval <= 0 {
		interval = cleanTickInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var nextStorageSweep time.Time
	var cleanFailures cleanFailureState
	for ctx.Err() == nil {
		if m.RefreshSlots != nil {
			m.RefreshSlots(ctx)
		}
		m.reportCleanFailure(ctx, &cleanFailures, m.cleanTerminalResources(ctx))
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
	if err := m.Repos.Store.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.DeleteUnboundMaterials(now.Add(-agentTempRetention).UnixMilli())
		return err
	}); err != nil && ctx.Err() == nil {
		log.Printf("expire unbound intake uploads: %s", github.SummarizeDiagnostic(err.Error()))
	}
	m.sweepAgentStorage(ctx, now)
	m.sweepSocketBuckets(ctx)
}

// sweepSocketBuckets removes the fallback socket buckets that no runtime
// directory needs any more. One is left behind by every process that hosts
// sockets from a temporary runtime directory, a test suite included, and
// nothing else removes them. Like the sweeps before it, it is silent when
// it works and reports a failure as one line.
func (m Maintenance) sweepSocketBuckets(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	sweep := m.sweepSockets
	if sweep == nil {
		sweep = sysproc.SweepSocketBuckets
	}
	if _, err := sweep(); err != nil && ctx.Err() == nil {
		log.Printf("sweep socket buckets: %v", err)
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
	// The cleanup re-checks the selected terminal revision under its own
	// repository locks before removing anything (runner.CleanupTerminal), so
	// a task that started its next round keeps that round's live worktree
	// and temp storage. Its stale result needs no branch of its own: the look
	// before the next step ends the cleanup the same way, without a failure.
	recheck := m.terminalRecheck
	if m.recheckTerminal != nil {
		recheck = m.recheckTerminal
	}
	if _, err := m.Worktrees.CleanupTerminal(ctx, repo, task.IssueNumber, recheck(task)); err != nil {
		return err
	}
	// The removal above re-checks under the repository locks. The steps below
	// act on the selected snapshot outside them, and a continue takes no such
	// lock: the runtime cleanup fails on the next round's live runner, and the
	// run-log removal deletes the files of every recorded run, one of which
	// the next round may already be writing. Each step is therefore preceded
	// by the same look, and a task that moved on ends this cleanup without a
	// failure. A continue landing after the last look is refused by the final
	// mark; that refusal is the same race and is not a failure either. The
	// task stays unmarked, so its next terminal state cleans every round's
	// leftovers.
	if m.CleanupRuntime != nil {
		if still, err := recheck(task)(ctx); err != nil || !still {
			return err
		}
		if err := m.CleanupRuntime(ctx, task); err != nil {
			return err
		}
	}
	if task.State == store.Merged {
		if still, err := recheck(task)(ctx); err != nil || !still {
			return err
		}
		runs, err := m.Repos.Store.DisposableRuns(ctx, task.ID)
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
	mark := m.markCleaned
	if mark == nil {
		mark = m.Repos.Store.MarkTerminalResourcesCleaned
	}
	if err := mark(ctx, task); err != nil {
		if errors.Is(err, store.ErrConflict) {
			if still, recheckErr := recheck(task)(ctx); recheckErr == nil && !still {
				return nil
			}
		}
		return err
	}
	return nil
}

// terminalRecheck re-reads the selected task and reports whether it is still
// the same terminal revision. The cleanup runs it under its repository locks
// and again before each step that follows the removal, so a continue that
// starts the task's next round after the selection makes the cleanup skip:
// the next round's live resources stay intact and the earlier round's
// leftovers are cleaned at the next terminal state.
func (m Maintenance) terminalRecheck(task store.Task) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		current, err := m.Repos.Store.Task(ctx, task.ID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return current.State == task.State && current.Revision == task.Revision, nil
	}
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
