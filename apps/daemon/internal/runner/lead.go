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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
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
	// A detached production run leaves a small private checkpoint so a
	// restarted daemon can re-attach to the live controller without
	// repeating this remote read, preparation or worktree setup.
	checkpoint := ""
	if e.Detached != nil && e.LogRoot != "" {
		if checkpoint, err = writeLeadCheckpoint(e.LogRoot, task.ID, ws, before, false); err != nil {
			return fmt.Errorf("persist lead checkpoint: %w", err)
		}
	}
	return e.controlLead(ctx, task, repo, &issue, ws, before, e.Detached, nil, nil, checkpoint, false)
}

func resumeLeadPrompt(repo config.Repo, task store.Task, base string) string {
	issue := discovery.Issue{
		Number: task.IssueNumber,
		Title:  task.Title,
		Body:   "Use the existing Lead conversation for the original requirements if it is available.",
	}
	return leadPrompt(repo, issue, base, task.Steering, task.ReplyText, task.ReviewReport)
}

// controlLead drives the shared Lead control phase: the task controller
// (with identical callbacks, worker TaskEnvironment creation and delivery
// phase for both the fresh lead path and ResumeActors), then hands the
// verified Lead worktree to the existing delivery phase. det routes fresh
// sessions through detached shim processes; adopted carries the shim metas
// of processes left running by a previous daemon; ready is fired exactly
// once by the controller once initialization and adoption attach completed.
// checkpoint is the durable lead checkpoint path, removed only after an
// ordinary successful phase completion or a hard cancellation with no live
// actor left; a hot detach preserves it. The issue is nil on hot takeover,
// which skips the remote issue read.
func (e *Engine) controlLead(ctx context.Context, task *store.Task, repo config.Repo,
	issue *discovery.Issue, ws Workspace, before string, det *DetachedSessions,
	adopted map[string]shim.Meta, ready func(error), checkpoint string, checkPendingDelivery bool) error {
	var prompt string
	if issue != nil {
		prompt = leadPrompt(repo, *issue, ws.BaseSHA, task.Steering, task.ReplyText, task.ReviewReport)
	}
	ctrl := NewTaskController(ControllerConfig{
		Store: e.Store, Task: *task, Repo: repo, Workspace: ws, NewDriver: e.NewDriver,
		DrainMode:            e.DrainMode,
		LogRoot:              e.LogRoot,
		Detached:             det,
		Adopted:              adopted,
		CheckPendingDelivery: checkPendingDelivery,
		Ready:                ready,
		LeadSessionDir:       filepath.Join(filepath.Dir(ws.Dir), ".lead-sessions", fmt.Sprint(task.IssueNumber)),
		LeadPrompt:           prompt,
		LeadIssueUnavailable: issue == nil,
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
		WorkerChanges: func(ctx context.Context, actor store.Actor, commit bool, activePeers []PeerScope) ([]string, []string, error) {
			if w, ok := e.Worktrees.(*Worktrees); ok {
				return w.FinalizeActorWorktree(ctx, ws, actor, commit, activePeers)
			}
			return nil, nil, errors.New("runner: worker worktree is unavailable")
		},
	})
	// The Lead layer joins the hand-off registry before the task IPC
	// endpoint is built, and leaves it when the control phase ends.
	if !ctrl.joinHandoff(ctx) {
		// A rejection means the hand-off quiesce already started: a fresh
		// lead here would fake reconciliation while the scheduler shuts
		// down. Hold until cancellation and surface the cancellation.
		<-ctx.Done()
		err := ctx.Err()
		if ready != nil {
			ready(err)
		}
		return err
	}
	defer ctrl.leaveHandoff()
	var closeEndpoint func() error
	if e.TaskEnvironment != nil {
		env, cleanup, err := e.TaskEnvironment(ctx, *task, ws, ctrl)
		if err != nil {
			if ctrl.handoffRequested() {
				// The controller is already paused on this failure and its
				// live processes are untouched: hold this daemon until
				// cancellation so the restart takes ownership instead of a
				// false clean reconcile.
				<-ctx.Done()
				err = ctx.Err()
				if ready != nil {
					ready(err)
				}
				return err
			}
			if ready != nil {
				ready(err)
			}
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
		// Any controller failure, including a hot detach, preserves the
		// checkpoint so the next daemon can adopt the live actors again. A
		// hot detach additionally records whether the outbound delivery had
		// already settled, so an unclean replay can refuse redelivery.
		if readErr == nil && checkpoint != "" && ctx.Err() != nil && errors.Is(context.Cause(ctx), ErrHotDetach) {
			if _, werr := writeLeadCheckpoint(e.LogRoot, task.ID, ws, before, ctrl.handoffSettled()); werr != nil {
				err = errors.Join(err, fmt.Errorf("mark lead checkpoint clean-detach state: %w", werr))
			}
		}
		return errors.Join(err, readErr)
	}
	if outcome.Parked {
		// Sessions were closed and the task was concurrently reclaimed for
		// the queue; rereading task state above may already show the parked
		// row. Never fall through to delivery with a zero verdict. The
		// checkpoint is preserved for the eventual resume.
		return errTaskParked
	}
	if outcome.Cancelled {
		if w, ok := e.Worktrees.(*Worktrees); ok {
			if err := w.Cleanup(cleanupCtx, repo, task.IssueNumber); err != nil {
				return err
			}
		}
		// A hard cancellation leaves no live actor behind: drop the stale
		// checkpoint. Removal is best-effort; a leftover file only reserves
		// a hashed name and never resurrects a cancelled task.
		removeLeadCheckpoint(checkpoint)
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
	if task.PRNumber > 0 && task.ReviewedBaseSHA != "" && storedReviewBaseline(task.ReviewReport) == head {
		// Same-HEAD bypass requires a prior freeze. CI routing clears the
		// freeze, so a historical report alone follows normal delivery.
		if task.ReviewedBaseSHA != latest {
			if err := e.update(ctx, task, func(t *store.Task) { t.ReviewedBaseSHA = latest }); err != nil {
				return err
			}
		}
		if err := e.afterPush(ctx, task, repo, head); err != nil {
			return err
		}
		// Only a fully delivered phase serves the checkpoint; a failed
		// afterPush must keep it for the resume path.
		removeLeadCheckpoint(checkpoint)
		return nil
	}
	// The controller completed cleanly and the lead phase is delivering:
	// the checkpoint is only served once pushLeadCandidate succeeded, so a
	// failed push keeps it for the resume path.
	if err := e.pushLeadCandidate(ctx, task, repo, ws, head, latest); err != nil {
		return err
	}
	removeLeadCheckpoint(checkpoint)
	return nil
}

func leadNeedsInput(tx *store.Tx, taskID string, verdict leadResult) error {
	task, err := tx.Task(taskID)
	if err != nil {
		return err
	}
	if task.State != store.Running {
		return store.ErrConflict
	}
	question := github.RedactDiagnostic(verdict.Question)
	for _, option := range verdict.Options {
		question += "\n- " + github.RedactDiagnostic(option)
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
