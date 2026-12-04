package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	roleLead   = "lead"
	roleReview = "reviewer"
	roleMerge  = "merge"
)

type leadResult struct {
	Status   string   `json:"status"`
	Summary  string   `json:"summary"`
	PRBody   string   `json:"pr_body"`
	Question string   `json:"question"`
	Options  []string `json:"options"`
}

// errTaskParked signals that the controller parked the task for a drain at
// its final boundary: sessions are closed, nothing was delivered, and the
// task was already reclaimed back to the queue by a concurrent undrain.
// Engine.Run recognizes the sentinel before any failure write and returns
// cleanly so the scheduler's reclaimed branch requeues the task.
var errTaskParked = errors.New("runner: task parked for drain at the controller boundary")

// lead keeps the task controller alive across Lead and Worker turns, then
// hands the verified Lead worktree to the existing delivery phase.
func (e *Engine) lead(ctx context.Context, task *store.Task, repo config.Repo) error {
	issue, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return fmt.Errorf("read issue: %w", err)
	}
	if issue.IsPullRequest || issue.State != "open" {
		return e.update(ctx, task, func(t *store.Task) {
			t.State = store.Cancelled
			t.ReconcileReason, t.ReconcileAction = "", ""
		})
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		return err
	}
	if task.Branch == "" {
		if err := e.update(ctx, task, func(t *store.Task) { t.Branch = ws.Branch }); err != nil {
			return err
		}
	} else if ws.Branch != task.Branch {
		return errors.New("Lead worktree does not match the recorded issue branch")
	}
	if err := e.setupWorktree(ctx, task, repo, ws); err != nil || task.State != store.Running {
		return err
	}
	before, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	ctrl := NewTaskController(ControllerConfig{
		Store: e.Store, Task: *task, Repo: repo, Workspace: ws, NewDriver: e.NewDriver,
		DrainMode:      e.DrainMode,
		LogRoot:        e.LogRoot,
		LeadSessionDir: filepath.Join(filepath.Dir(ws.Dir), ".lead-sessions", fmt.Sprint(task.IssueNumber)),
		LeadPrompt:     leadPrompt(repo, issue, ws.BaseSHA, task.Steering, task.ReplyText, task.ReviewReport),
		NeedsInput: func(tx *store.Tx, verdict leadResult) error {
			return leadNeedsInput(tx, task.ID, verdict)
		},
		CreateWorker: func(ctx context.Context, id string) (Workspace, error) {
			if w, ok := e.Worktrees.(*Worktrees); ok {
				return w.CreateSubtask(ctx, ws, id)
			}
			return Workspace{}, errors.New("runner: worker worktree creation is unavailable")
		},
		RemoveWorker: func(ctx context.Context, actor store.Actor) error {
			if w, ok := e.Worktrees.(*Worktrees); ok {
				return w.RemoveActorWorktree(ctx, ws, actor)
			}
			return errors.New("runner: worker worktree removal is unavailable")
		},
		WorkerChanges: func(ctx context.Context, actor store.Actor, commit bool) ([]string, error) {
			if w, ok := e.Worktrees.(*Worktrees); ok {
				return w.FinalizeActorWorktree(ctx, ws, actor, commit)
			}
			return nil, errors.New("runner: worker worktree is unavailable")
		},
	})
	var closeEndpoint func() error
	if e.TaskEnvironment != nil {
		env, cleanup, err := e.TaskEnvironment(ctx, *task, ws, ctrl)
		if err != nil {
			return err
		}
		ctrl.SetLeadEnv(env)
		closeEndpoint = cleanup
	}
	outcome, err := ctrl.Run(ctx)
	if closeEndpoint != nil {
		err = errors.Join(err, closeEndpoint())
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// NeedsInput and its reply are applied by the controller and HITL
	// transaction respectively. Continue from the current durable revision.
	current, readErr := e.Store.Task(cleanupCtx, task.ID)
	if readErr == nil {
		*task = current
	}
	if err != nil || readErr != nil {
		return errors.Join(err, readErr)
	}
	if outcome.Parked {
		// Sessions were closed and the task was concurrently reclaimed for
		// the queue; rereading task state above may already show the parked
		// row. Never fall through to delivery with a zero verdict.
		return errTaskParked
	}
	if outcome.Cancelled {
		if w, ok := e.Worktrees.(*Worktrees); ok {
			return w.Cleanup(cleanupCtx, repo, task.IssueNumber)
		}
		return nil
	}
	if task.State != store.Running {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	head, err := e.Worktrees.Commit(ctx, ws)
	if err != nil {
		return err
	}
	changed, err := e.Worktrees.LeadChangedFiles(ctx, ws, before, head)
	if err != nil {
		return err
	}
	if err := e.Store.Change(ctx, func(tx *store.Tx) error {
		actor, err := tx.Actor(task.ID, store.LeadActorID(task.ID))
		if err != nil {
			return err
		}
		actor.ChangedFiles = changed
		if err := tx.SaveActor(&actor); err != nil {
			return err
		}
		return tx.UpdateActorTurnFiles(task.ID, outcome.LeadTurnID, changed)
	}); err != nil {
		return err
	}
	// Done Gate (strict baseline, daemon.md §6.3): the candidate must
	// contain the latest origin/<base> before any push, PR write or review
	// hand-off. The check runs after the controller released its workers and
	// before the same-HEAD bypass below, so a stale candidate can never be
	// pushed or frozen into a PR.
	latest, err := e.Worktrees.FetchBase(ctx, repo, ws)
	if err != nil {
		return err
	}
	contains, err := e.Worktrees.ContainsBase(ctx, ws, latest)
	if err != nil {
		return err
	}
	if !contains {
		// Use the previously frozen baseline as stale evidence when present;
		// on a first Done it is empty, so fall back to the prepared base.
		stale := task.ReviewedBaseSHA
		if stale == "" {
			stale = ws.BaseSHA
		}
		return e.handleBaseDrift(ctx, task, repo, ws, stale, latest)
	}
	if task.PRNumber > 0 && storedReviewBaseline(task.ReviewReport) == head {
		// Same-HEAD bypass: no normal push follows, so persist the latest
		// base separately before handing off.
		if task.ReviewedBaseSHA != latest {
			if err := e.update(ctx, task, func(t *store.Task) { t.ReviewedBaseSHA = latest }); err != nil {
				return err
			}
		}
		return e.afterPush(ctx, task, repo, head)
	}
	if err := e.update(ctx, task, func(t *store.Task) {
		t.ResumeState, t.ReconcileReason, t.ReconcileAction = "", "", ""
		t.PendingEffect = "push:" + head
		t.ReviewedBaseSHA = latest
	}); err != nil {
		return err
	}
	if err := e.Worktrees.PushSHA(ctx, repo, ws, head); err != nil {
		return err
	}
	return e.afterPush(ctx, task, repo, head)
}

func leadNeedsInput(tx *store.Tx, taskID string, verdict leadResult) error {
	task, err := tx.Task(taskID)
	if err != nil {
		return err
	}
	if task.State != store.Running {
		return store.ErrConflict
	}
	question := verdict.Question
	for _, option := range verdict.Options {
		question += "\n- " + option
	}
	task.State, task.ResumeState, task.ReconcileAction = store.NeedsInput, store.Running, ""
	if err := tx.SaveTask(&task); err != nil {
		return err
	}
	return tx.NewAttention(task, "needs_input", safeAttentionReport(question))
}

func (w *Worktrees) LeadChangedFiles(ctx context.Context, ws Workspace, before, after string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", before, after, "--")
	cmd.Dir, cmd.Env = ws.Dir, w.operationEnv(nil)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list Lead changes: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// parseLeadResult requires exactly one JSON object with an unambiguous
// status verdict; prose, multiple objects or unknown statuses are rejected.
func parseLeadResult(text string) (leadResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return leadResult{}, errors.New("lead returned no result")
	}
	if strings.HasPrefix(text, "```") {
		fence, body, ok := strings.Cut(text, "\n")
		if !ok || (fence != "```" && fence != "```json") || !strings.HasSuffix(body, "\n```") {
			return leadResult{}, errors.New("Lead result has an invalid JSON code fence")
		}
		text = strings.TrimSuffix(body, "\n```")
	}
	var res leadResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		return leadResult{}, fmt.Errorf("lead result is not a single JSON object: %w", err)
	}
	switch res.Status {
	case "done":
		if strings.TrimSpace(res.Summary) == "" || strings.TrimSpace(res.Question) != "" {
			return leadResult{}, errors.New("Lead status done requires a summary and no open question")
		}
	case "needs_input":
		if strings.TrimSpace(res.Question) == "" {
			return leadResult{}, errors.New(`lead status "needs_input" requires a non-empty question`)
		}
	default:
		return leadResult{}, fmt.Errorf("lead returned an unknown status %q", res.Status)
	}
	return res, nil
}
