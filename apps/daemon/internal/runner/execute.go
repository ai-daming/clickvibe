package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type GitHub interface {
	GetIssue(context.Context, config.Repo, string) (discovery.Issue, error)
	GetPR(context.Context, config.Repo, int) (merge.PullRequest, error)
	FindPR(context.Context, config.Repo, string) (merge.PullRequest, bool, error)
	CreatePR(context.Context, config.Repo, string, string, string) (merge.PullRequest, error)
	UpdatePRBody(context.Context, config.Repo, int, string) error
	GetBranchSHA(context.Context, config.Repo, string) (string, bool, error)
}

type WorktreeManager interface {
	Prepare(context.Context, config.Repo, int) (Workspace, error)
	PrepareReview(context.Context, Workspace, string) (Workspace, error)
	CleanupReview(context.Context, Workspace, Workspace) error
	Head(context.Context, Workspace) (string, error)
	Diff(context.Context, Workspace) (string, error)
	Commit(context.Context, Workspace) (string, error)
	LeadChangedFiles(context.Context, Workspace, string, string) ([]string, error)
	PushSHA(context.Context, config.Repo, Workspace, string) error
	// FetchBase refreshes origin/<repo.BaseBranch> and returns its current
	// tip SHA. Strict baseline gates use it as the authoritative Git read;
	// a failed fetch must surface as an error, never as inferred drift.
	FetchBase(context.Context, config.Repo, Workspace) (string, error)
	// ContainsBase reports whether the workspace HEAD already contains the
	// given base SHA as an ancestor (git merge-base --is-ancestor).
	ContainsBase(context.Context, Workspace, string) (bool, error)
}

// Engine drives the Lead-based execution kernel. The Lead agent owns dynamic
// decomposition and delegation (via the cv-worker toolchain injected through
// TaskEnvironment); the daemon owns every remote write (branch push, PR,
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

	// Audit is the non-blocking GitHub milestone side channel (nil-safe: the
	// nil interface and the zero value are no-ops). It is invoked only after
	// the corresponding main-state persistence has committed, never inside a
	// store transaction. Production wires audit.NewDispatcher so a stalled
	// milestone POST cannot delay lifecycle transitions; tests keep the
	// synchronous *audit.Publisher for deterministic ordering.
	Audit audit.Sink

	// LogRoot is the base directory for run telemetry (runlog) and sessions.
	LogRoot         string
	NewDriver       func(config.Role) (SessionDriver, error)
	TaskEnvironment func(context.Context, store.Task, Workspace, *TaskController) (map[string]string, func() error, error)
}

// nopAudit is the no-op side channel for an unwired Engine.Audit.
type nopAudit struct{}

func (nopAudit) Review(context.Context, config.Repo, store.Task, int, int64, merge.PullRequest, *review.Verdict) {
}

func (nopAudit) Merged(context.Context, config.Repo, store.Task, merge.PullRequest) {
}

func (nopAudit) Reconcile(context.Context, config.Repo, store.Task, int64, string, error) {
}

// auditSink returns the milestone side channel, degrading an unwired engine
// to a no-op instead of panicking on the nil interface.
func (e *Engine) auditSink() audit.Sink {
	if e.Audit == nil {
		return nopAudit{}
	}
	return e.Audit
}

func (e *Engine) Run(ctx context.Context, task store.Task) error {
	for ctx.Err() == nil && store.IsActive(task.State) {
		repo, err := e.ResolveRepo(ctx, task.Repo)
		if err != nil {
			// The repo config is unresolved: fail without a repo identity so
			// the audit side channel cannot POST with guessed credentials.
			return e.fail(ctx, task, config.Repo{}, err)
		}
		err = e.runPhase(ctx, &task, repo)
		if err != nil {
			return e.fail(ctx, task, repo, err)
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

// stageLabel maps internal task states to readable stage names for the
// human-facing reconcile prompt; unknown states fall back verbatim.
func stageLabel(state string) string {
	switch state {
	case store.Running:
		return "开发执行"
	case store.Reviewing:
		return "代码审查"
	case store.Merging:
		return "合并交付"
	}
	return state
}

func (e *Engine) fail(ctx context.Context, task store.Task, repo config.Repo, cause error) error {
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
	phase := task.State
	prompt := fmt.Sprintf("%s阶段暂停，需要核对：%v", stageLabel(phase), cause)
	err := e.setAttention(ctx, &task, store.Reconcile, "reconcile_required", prompt, func(t *store.Task) {
		t.ReconcileReason = prompt
		t.ResumeState = phase
		t.ReconcileAction = ""
	})
	if err != nil {
		return errors.Join(cause, err)
	}
	// The reconcile_required commit succeeded: record the pause on the public
	// trail with the persisted revision and the phase the task failed in. An
	// unresolved repo (Run's initial ResolveRepo) stays silent — the POST
	// needs the same resolved credentials, never guessed values.
	if repo.Repo != "" {
		e.auditSink().Reconcile(ctx, repo, task, task.Revision, phase, cause)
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

// runAgent executes the independent review with durable runlog telemetry.
func (e *Engine) runAgent(ctx context.Context, task *store.Task, record store.Run, req AgentRequest,
	complete func(Result, *store.Run) error) error {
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

	result, runErr := e.Agent.Run(ctx, req, hooks)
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
