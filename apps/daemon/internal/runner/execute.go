package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
)

const (
	maxSubtaskFiles = 2
	maxSubtaskLines = 400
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
	CreateSubtask(context.Context, Workspace, string) (Workspace, error)
	ReopenSubtask(context.Context, Workspace, string, string) (Workspace, bool, error)
	ResumeSubtask(context.Context, Workspace, string) (Workspace, error)
	Integrate(context.Context, Workspace, Workspace) error
	PushSHA(context.Context, config.Repo, Workspace, string) error
}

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
}

func (e *Engine) Run(ctx context.Context, task store.Task) error {
	for ctx.Err() == nil {
		repo, err := e.ResolveRepo(ctx, task.Repo)
		if err != nil {
			return e.fail(ctx, task, err)
		}
		if task.PendingEffect != "" {
			err = e.recoverEffect(ctx, &task, repo)
		} else {
			switch task.State {
			case store.Evaluating:
				err = e.evaluate(ctx, &task, repo)
			case store.Executing:
				err = e.execute(ctx, &task, repo)
			case store.Reviewing:
				err = e.review(ctx, &task, repo)
			case store.Merging:
				err = e.merge(ctx, &task, repo)
			default:
				return nil
			}
		}
		if err != nil {
			return e.fail(ctx, task, err)
		}
	}
	return ctx.Err()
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

func (e *Engine) evaluate(ctx context.Context, task *store.Task, repo config.Repo) error {
	issue, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return fmt.Errorf("read issue: %w", err)
	}
	if issue.IsPullRequest || issue.State != "open" {
		return e.update(ctx, task, func(t *store.Task) { t.State = store.Cancelled })
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		return err
	}
	res, err := e.runAgent(ctx, task.ID, store.Run{Stage: "evaluate"}, AgentRequest{
		Role: repo.Roles.Orchestrator, WorkDir: ws.Dir, ReadOnly: true,
		Prompt: evaluatePrompt(repo, issue, task.Steering, task.ReplyText),
	})
	if err != nil {
		return err
	}
	plan, err := parsePlan(res.Text)
	if err != nil {
		return err
	}
	if plan.NeedsInput != nil {
		prompt := plan.NeedsInput.Question
		for _, option := range plan.NeedsInput.Options {
			prompt += "\n- " + option
		}
		return e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, nil)
	}
	blob, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	return e.update(ctx, task, func(t *store.Task) {
		t.PlanJSON = string(blob)
		t.Branch = ws.Branch
		t.State = store.Executing
	})
}

func (e *Engine) runAgent(ctx context.Context, taskID string, record store.Run, req AgentRequest) (Result, error) {
	record.TaskID, record.Backend, record.Model = taskID, req.Role.Backend, req.Role.Model
	if req.SessionID == "" && !req.ReadOnly {
		req.SessionID = uuid.NewString()
	}
	record.SessionID = req.SessionID
	run, err := e.Store.StartRun(ctx, record)
	if err != nil {
		return Result{}, err
	}
	hooks := Hooks{
		Started: func(pid int, marker string) error {
			return e.Store.SetProcess(ctx, run.ID, pid, marker)
		},
		Progress: func(progress json.RawMessage) error {
			return e.Store.AppendEvent(ctx, "wave.progress", taskID, map[string]any{
				"task_id": taskID, "stage": run.Stage, "wave_index": run.WaveIndex, "subtask_id": run.SubtaskID, "event": progress,
			})
		},
	}
	result, err := e.Agent.Run(ctx, req, hooks)
	if ctx.Err() != nil {
		// Keep pre-stop in-flight process records available for startup recovery.
		return Result{}, ctx.Err()
	}
	run.Status = "done"
	if result.SessionID != "" {
		run.SessionID = result.SessionID
	}
	run.TokensIn, run.TokensOut = result.Usage.In, result.Usage.Out
	if err != nil {
		run.Status = "failed"
		run.Summary = "agent execution failed"
	}
	finishErr := e.Store.FinishRun(ctx, run)
	return result, errors.Join(err, finishErr)
}
