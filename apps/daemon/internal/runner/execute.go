package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/budget"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type GitHub interface {
	GetIssue(context.Context, config.Repo, string) (discovery.Issue, error)
	GetPR(context.Context, config.Repo, int) (merge.PullRequest, error)
	FindPR(context.Context, config.Repo, string) (merge.PullRequest, bool, error)
	CreatePR(context.Context, config.Repo, string, string, string) (merge.PullRequest, error)
	GetBranchSHA(context.Context, config.Repo, string) (string, bool, error)
}

type WorktreeManager interface {
	Prepare(context.Context, config.Repo, int) (Workspace, error)
	Head(context.Context, Workspace) (string, error)
	Diff(context.Context, Workspace) (string, error)
	Commit(context.Context, Workspace) (string, error)
	LeadChangedFiles(context.Context, Workspace, string, string) ([]string, error)
	PushSHA(context.Context, config.Repo, Workspace, string) error
}

// Engine drives the Lead-based execution kernel. The Lead agent owns dynamic
// decomposition and delegation (via the cv-worker toolchain injected through
// LeadEnvironment); the daemon owns every remote write (branch push, PR,
// merge) and gates them behind durable pending-effect records.
type Engine struct {
	Store          *store.Store
	GitHub         GitHub
	Worktrees      WorktreeManager
	Agent          AgentRunner
	Guard          *merge.Guard
	SkillsDir      string
	ResolveRepo    func(context.Context, string) (config.Repo, error)
	CIPollInterval time.Duration
	CIWaitLimit    time.Duration

	// LogRoot is the base directory for run telemetry (runlog) and sessions.
	LogRoot string
	// LeadEnvironment is registered by the daemon's worker manager. It receives
	// the final Lead run record (with its durable ID) and returns the
	// CLICKVIBE_* environment for the Lead plus a cleanup function that must
	// join every spawned worker before the Lead's result may be published.
	LeadEnvironment func(context.Context, store.Task, config.Repo, Workspace, store.Run) (map[string]string, func() error, error)
}

func (e *Engine) Run(ctx context.Context, task store.Task) error {
	for ctx.Err() == nil && store.IsActive(task.State) {
		repo, err := e.ResolveRepo(ctx, task.Repo)
		if err != nil {
			return e.fail(ctx, task, err)
		}
		activeCtx, stop := startTaskBudget(ctx, task, repo.MaxTaskDurationMinutes)
		err = e.runPhase(activeCtx, &task, repo)
		limit := budget.Exceeded(activeCtx)
		stop()
		if limit != nil && ctx.Err() == nil {
			return budget.Pause(ctx, e.Store, task, limit)
		}
		if err != nil {
			return e.fail(ctx, task, err)
		}
	}
	return ctx.Err()
}

func (e *Engine) runPhase(ctx context.Context, task *store.Task, repo config.Repo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if task.PendingEffect != "" {
		return e.recoverEffect(ctx, task, repo)
	}
	switch task.State {
	case store.Running:
		return e.lead(ctx, task, repo)
	case store.Reviewing:
		return e.review(ctx, task, repo)
	case store.Merging:
		return e.merge(ctx, task, repo)
	}
	return nil
}

func (e *Engine) update(ctx context.Context, task *store.Task, fn func(*store.Task)) error {
	updated, err := e.Store.UpdateTask(ctx, task.ID, task.State, func(latest *store.Task) error {
		fn(latest)
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

func (e *Engine) fail(ctx context.Context, task store.Task, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if task.State == store.Reviewing && errors.Is(cause, merge.ErrChecksFailed) {
		prompt := "GitHub CI 未通过。请回复需要 Lead 处理的检查或修复意见，也可以取消任务。"
		return e.setAttention(ctx, &task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
			t.ResumeState = store.Running
			t.ReviewedSHA, t.ApprovedSHA = "", ""
			t.ReconcileReason, t.ReconcileAction = "", ""
		})
	}
	prompt := fmt.Sprintf("%s 阶段暂停，需要核对。%v", task.State, cause)
	err := e.setAttention(ctx, &task, store.Reconcile, "reconcile_required", prompt, func(t *store.Task) {
		t.ReconcileReason = prompt
		t.ResumeState = task.State
		t.ReconcileAction = ""
	})
	if err != nil {
		return errors.Join(cause, err)
	}
	return nil
}

func (e *Engine) setAttention(ctx context.Context, task *store.Task, state, kind, text string,
	update func(*store.Task)) error {
	var changed store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != task.State {
			return store.ErrConflict
		}
		current.State = state
		if update != nil {
			update(&current)
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if err := tx.NewAttention(current, kind, text); err != nil {
			return err
		}
		changed = current
		return nil
	})
	if err == nil {
		*task = changed
	}
	return err
}

// runAgent executes one agent run with durable runlog telemetry. The run
// record (and its ID) is created by runlog.Open before the agent starts so
// that spawned workers can reference it as their parent. Telemetry is always
// finished — including on cancellation — and the LeadEnvironment cleanup
// (worker join/stop) always runs before the result is returned, so a Lead
// result is never observed while workers are still live.
//
// env, when non-nil, receives the final run record and returns the worker
// environment plus a cleanup function that is invoked after the agent exits.
func (e *Engine) runAgent(ctx context.Context, task *store.Task, record store.Run, req AgentRequest,
	env func(store.Run) (map[string]string, func() error, error), complete func(Result, *store.Run) error) error {
	record.TaskID, record.Backend, record.Model = task.ID, req.Role.Backend, req.Role.Model
	writer, err := runlog.Open(ctx, e.Store, e.LogRoot, *task, record, req.Prompt)
	if err != nil {
		return err
	}
	run := writer.Run

	saveSession := func(id string) error {
		if id == "" {
			return nil
		}
		if req.Resume && id != req.SessionID {
			return errors.New("agent did not resume the recorded session")
		}
		if run.SessionID != id {
			if err := e.Store.SetRunSession(ctx, run.ID, id); err != nil {
				return err
			}
			run.SessionID = id
		}
		if run.Role == roleLead && task.LeadSessionID != id {
			return e.update(ctx, task, func(t *store.Task) { t.LeadSessionID = id })
		}
		return nil
	}
	hooks := Hooks{
		Started: func(pid int, marker string) error {
			return e.Store.SetProcess(ctx, run.ID, pid, marker)
		},
		Trace: func(entry runlog.Entry) error {
			return writer.Trace(ctx, entry)
		},
		Session: saveSession,
	}

	var cleanup func() error
	if env != nil {
		req.Env, cleanup, err = env(run)
		if err != nil {
			return finishRun(ctx, writer, run, err)
		}
	}

	result, runErr := e.Agent.Run(ctx, req, hooks)
	// The worker manager's cleanup joins every spawned cv-worker. A failure
	// here means unfinished workers exist; the joined error prevents the
	// caller from publishing anything.
	if cleanup != nil {
		runErr = errors.Join(runErr, cleanup())
	}
	if runErr != nil && ctx.Err() == nil {
		runErr = fmt.Errorf("%s: %w", run.Role, runErr)
	}
	run.TokensIn, run.TokensOut = result.Usage.In, result.Usage.Out
	if runErr == nil {
		runErr = saveSession(result.SessionID)
	}
	if runErr == nil {
		runErr = complete(result, &run)
	}
	return finishRun(ctx, writer, run, runErr)
}

// finishRun closes run telemetry even when the ambient context is cancelled,
// so no log writer or run row is left dangling across daemon stops.
func finishRun(ctx context.Context, writer *runlog.Writer, run store.Run, runErr error) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	run.Status = "done"
	switch {
	case ctx.Err() != nil:
		run.Status, run.Summary = "interrupted", "Agent process interrupted"
	case runErr != nil:
		run.Status = "failed"
		run.Summary = safeAttentionReport(runErr.Error())
	}
	return errors.Join(ctx.Err(), runErr, writer.Finish(fctx, run))
}

func (e *Engine) latestRun(ctx context.Context, taskID, role string) (*store.Run, error) {
	runs, err := e.Store.Runs(ctx, taskID, false)
	if err != nil {
		return nil, err
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Role == role && runs[i].Label != "worktree setup" {
			return &runs[i], nil
		}
	}
	return nil, nil
}
