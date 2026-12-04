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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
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
	// Fresh Lead preflight: a recorded PR may already be merged — possibly
	// externally onto a non-default base — which ends the task without any
	// Lead session, worktree preparation or remote write. A PR closed without
	// merge initially pauses with valid instructions (reopen the same PR
	// before requesting delivery, or explicitly confirm no further code);
	// after a human reply the Lead is allowed to run, and the closed startup
	// snapshot keeps a normal done verdict from pushing to the known-closed
	// PR.
	pr, merged, err := e.provenMergedPR(ctx, task, repo)
	if err != nil {
		return err
	}
	if merged {
		if err := e.finalizeMergedTask(ctx, task, pr); err != nil {
			return err
		}
		e.dropStaleLeadCheckpoint(task.ID)
		return nil
	}
	closed := task.PRNumber > 0 && pr.State == "closed"
	if closed && strings.TrimSpace(task.ReplyText) == "" {
		if err := e.pauseClosedPR(ctx, task, pr, ""); err != nil {
			return err
		}
		e.dropStaleLeadCheckpoint(task.ID)
		return nil
	}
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
	// repeating this remote read, preparation or worktree setup. The
	// closed-startup-PR snapshot above is carried as a minimal marker so an
	// adopted controller keeps refusing delivery to the known-closed PR.
	checkpoint := ""
	if e.Detached != nil && e.LogRoot != "" {
		if checkpoint, err = writeLeadCheckpoint(e.LogRoot, task.ID, ws, before, startupClosedPR(pr), false); err != nil {
			return fmt.Errorf("persist lead checkpoint: %w", err)
		}
	}
	return e.controlLead(ctx, task, repo, issue, ws, before, pr, e.Detached, nil, nil, checkpoint, false)
}

// controlLead drives the shared Lead control phase: the task controller
// (with identical callbacks, worker TaskEnvironment creation and delivery
// phase for both the fresh lead path and ResumeActors), then hands the
// verified Lead worktree to the existing delivery phase. det routes fresh
// sessions through detached shim processes; adopted carries the shim metas
// of processes left running by a previous daemon; ready is fired exactly
// once by the controller once initialization and adoption attach completed.
// startupPR carries the preflight PR snapshot of the fresh lead path (zero
// for resumes): while that snapshot is closed, a normal done verdict must
// never push to the known-closed PR. checkpoint is the durable lead
// checkpoint path, removed only after an ordinary successful phase completion
// or a hard cancellation with no live actor left; a hot detach preserves it.
func (e *Engine) controlLead(ctx context.Context, task *store.Task, repo config.Repo,
	issue discovery.Issue, ws Workspace, before string, startupPR merge.PullRequest,
	det *DetachedSessions, adopted map[string]shim.Meta, ready func(error), checkpoint string,
	checkPendingDelivery bool) error {
	ctrl := NewTaskController(ControllerConfig{
		Store: e.Store, Task: *task, Repo: repo, Workspace: ws, NewDriver: e.NewDriver,
		DrainMode:            e.DrainMode,
		LogRoot:              e.LogRoot,
		Detached:             det,
		Adopted:              adopted,
		CheckPendingDelivery: checkPendingDelivery,
		Ready:                ready,
		LeadSessionDir:       filepath.Join(filepath.Dir(ws.Dir), ".lead-sessions", fmt.Sprint(task.IssueNumber)),
		LeadPrompt:           leadPrompt(repo, issue, ws.BaseSHA, task.Steering, task.ReplyText, task.ReviewReport),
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
			if _, werr := writeLeadCheckpoint(e.LogRoot, task.ID, ws, before, startupClosedPR(startupPR), ctrl.handoffSettled()); werr != nil {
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
	if outcome.Verdict.Status == "no_changes" {
		return e.concludeNoChanges(ctx, task, repo, ws, before, checkpoint)
	}
	// A closed startup PR must never receive a push: recheck once and pause
	// again when a delivery is attempted while it is still closed. A PR that
	// merged meanwhile converges, and a human-reopened PR falls through to
	// the ordinary delivery gates.
	if startupPR.Number > 0 && startupPR.State == "closed" {
		pr, err := e.GitHub.GetPR(ctx, repo, startupPR.Number)
		if err != nil {
			return fmt.Errorf("recheck recorded PR #%d: %s", startupPR.Number, summarizeExecutionError(err.Error()))
		}
		switch {
		case pr.State == "merged":
			if err := verifyPRIdentity(task, repo, pr); err != nil {
				return err
			}
			if err := e.finalizeMergedTask(ctx, task, pr); err != nil {
				return err
			}
			removeLeadCheckpoint(checkpoint)
			return nil
		case pr.State == "closed":
			if err := e.pauseClosedPR(ctx, task, pr, "交付尝试被拒绝：关联 PR 仍处于已关闭状态。"); err != nil {
				return err
			}
			removeLeadCheckpoint(checkpoint)
			return nil
		}
	}
	head, err := e.Worktrees.Commit(ctx, ws)
	if err != nil {
		if errors.Is(err, ErrNoChanges) {
			return e.pauseNoChanges(ctx, task, repo, err, checkpoint)
		}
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

// provenMergedPR runs the single read-only PR preflight for tasks with a
// recorded PR: it reports whether GitHub proves that PR merged onto the
// configured base with the task's own identity (number, task branch,
// configured base). Tasks without a PR never trigger a remote PR read; a
// merged PR with a foreign identity is rejected without any terminal
// transition, and an unmerged PR leaves journal recovery untouched. Read
// failures reuse the existing execution sanitizer and carry the PR context.
func (e *Engine) provenMergedPR(ctx context.Context, task *store.Task, repo config.Repo) (merge.PullRequest, bool, error) {
	if task.PRNumber <= 0 {
		return merge.PullRequest{}, false, nil
	}
	pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return merge.PullRequest{}, false, fmt.Errorf("recheck recorded PR #%d: %s",
			task.PRNumber, summarizeExecutionError(err.Error()))
	}
	if pr.State != "merged" {
		return pr, false, nil
	}
	if err := verifyPRIdentity(task, repo, pr); err != nil {
		return merge.PullRequest{}, false, err
	}
	return pr, true, nil
}

// verifyPRIdentity matches a remote PR against the task's recorded identity:
// the PR number, the task branch and the configured base. It deliberately
// does not compare the PR head against the old ReviewedSHA — an external
// merge may sit on a newer commit — and it is the identity boundary for both
// the proven-merge finalization and the explicit no-change closure.
func verifyPRIdentity(task *store.Task, repo config.Repo, pr merge.PullRequest) error {
	if pr.Number != task.PRNumber || pr.HeadBranch != task.Branch || pr.BaseBranch != repo.BaseBranch || pr.URL == "" {
		return fmt.Errorf("PR #%d identity does not match the task branch %q and base %q",
			task.PRNumber, task.Branch, repo.BaseBranch)
	}
	return nil
}

// startupClosedPR reports the number of the PR whose startup snapshot was
// closed and unmerged; 0 when there is no PR or the startup PR is open, so
// the checkpoint marker stays minimal and no-PR tasks never gain a remote
// PR read on resume.
func startupClosedPR(pr merge.PullRequest) int {
	if pr.Number > 0 && pr.State == "closed" {
		return pr.Number
	}
	return 0
}

// dropStaleLeadCheckpoint removes a leftover Lead checkpoint from an earlier
// control phase when the fresh Lead preflight ends the phase before any new
// checkpoint is written. Best-effort: a leftover file only reserves a hashed
// name and never resurrects anything on its own.
func (e *Engine) dropStaleLeadCheckpoint(taskID string) {
	if e.LogRoot == "" {
		return
	}
	if path, _, err := leadCheckpointPath(e.LogRoot, taskID); err == nil {
		removeLeadCheckpoint(path)
	}
}

// pauseClosedPR parks a task whose recorded PR was closed without merging:
// the daemon never pushes to the known-closed PR. The needs_input pause
// states the only valid choices — reopen the same PR before requesting
// delivery, or explicitly confirm that no further code is needed so the
// task closes as cancelled. The generic cancel command is deliberately not
// offered: the Feishu channel rejects /cancel while a task is in
// needs_input. cause, when non-empty, preserves the diagnostic that
// triggered the pause.
func (e *Engine) pauseClosedPR(ctx context.Context, task *store.Task, pr merge.PullRequest, cause string) error {
	prompt := fmt.Sprintf("关联 PR #%d（%s）已关闭且未合入，任务不会向已关闭的 PR 推送提交。请先在 GitHub 上重新打开该 PR 后再要求继续交付；如果确认无需继续改动并结单，请明确回复「无需继续改动，结单」。", task.PRNumber, pr.URL)
	if cause != "" {
		prompt += "\n" + cause
	}
	return e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
		t.ResumeState = store.Running
		t.ReconcileReason, t.ReconcileAction = "", ""
	})
}

// concludeNoChanges closes a task whose Lead reported the explicit
// "no_changes" verdict, which the controller accepts only on a persistent
// human reply. The read-only workspace guard first verifies the claim: the
// worktree must be clean (no staged, tracked or untracked edits) and its
// HEAD must still be the checkpoint captured before the turn, so pre-existing
// commits may remain but the turn left nothing new. Commit, push and the
// whole delivery phase are skipped. The recorded PR is rechecked once at this
// explicit closure and its identity is verified before any terminal
// transition: a proven merge converges the task to merged, and a verified
// unmerged PR — open or closed — ends cancelled under the human-confirmed
// no-change closure. An identity mismatch or a failed recheck transitions
// nothing and surfaces the sanitized cause.
func (e *Engine) concludeNoChanges(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, before, checkpoint string) error {
	// The controller accepts the explicit no-change closure only on a
	// persistent human reply; this durable daemon-side gate keeps that true
	// even against a stale or regressed controller.
	if strings.TrimSpace(task.ReplyText) == "" {
		return errors.New("runner: no_changes closure requires a persisted human reply")
	}
	if err := assertUnchangedWorkspace(ctx, e.Worktrees, ws, before); err != nil {
		return err
	}
	pr, merged, err := e.provenMergedPR(ctx, task, repo)
	if err != nil {
		return err
	}
	if task.PRNumber > 0 {
		if err := verifyPRIdentity(task, repo, pr); err != nil {
			return err
		}
	}
	if merged {
		if err := e.finalizeMergedTask(ctx, task, pr); err != nil {
			return err
		}
		removeLeadCheckpoint(checkpoint)
		return nil
	}
	if err := e.cancelNoChanges(ctx, task); err != nil {
		return err
	}
	// The control phase already released its sessions; the terminal closure
	// also releases the retained Lead worktree and serves the checkpoint
	// exactly like a cancelled run.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := e.Worktrees.Cleanup(cleanupCtx, repo, task.IssueNumber); err != nil {
		return err
	}
	removeLeadCheckpoint(checkpoint)
	return nil
}

// cancelNoChanges applies the human-confirmed no-change closure in one
// transaction: the task ends cancelled with any pending-effect and
// reconciliation bookkeeping cleared, and any remaining Lead actor is closed
// with its mailbox dropped — exactly like the merged finalization, since the
// control phase's terminal closure must not strand a live actor or an
// undelivered message against a terminal task.
func (e *Engine) cancelNoChanges(ctx context.Context, task *store.Task) error {
	var cancelled store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		// CAS on the expected state only: this closure never widens to other
		// transitions.
		if current.State != task.State {
			return store.ErrConflict
		}
		if err := closeLeadActorTerminal(tx, task.ID); err != nil {
			return err
		}
		current.State = store.Cancelled
		current.ResumeState = ""
		current.PendingEffect, current.ReconcileAction, current.ReconcileReason = "", "", ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		cancelled = current
		return nil
	})
	if err == nil {
		*task = cancelled
	}
	return err
}

// assertUnchangedWorkspace is the read-only no_changes workspace guard: the
// Lead worktree must be clean and its HEAD must still be the checkpoint
// captured before the turn.
func assertUnchangedWorkspace(ctx context.Context, m WorktreeManager, ws Workspace, before string) error {
	clean, err := m.LeadWorkspaceClean(ctx, ws)
	if err != nil {
		return err
	}
	if !clean {
		return errors.New("runner: Lead reported no changes but the worktree has staged, tracked or untracked edits")
	}
	head, err := m.Head(ctx, ws)
	if err != nil {
		return err
	}
	if head != before {
		return fmt.Errorf("runner: Lead reported no changes but the worktree HEAD moved from %s to %s during the turn",
			shortSHA(before), shortSHA(head))
	}
	return nil
}

// pauseNoChanges turns a real ErrNoChanges delivery failure into the
// actionable needs_input pause: the recorded PR is rechecked once and a
// proven merge converges the task to merged, a closed-unmerged PR pauses
// with its instructions while preserving the no-change diagnostic, and
// otherwise the human is asked for the concrete remaining changes or an
// explicit no-further-change confirmation. A failed PR recheck preserves
// both diagnostics and never claims a terminal state.
func (e *Engine) pauseNoChanges(ctx context.Context, task *store.Task, repo config.Repo,
	cause error, checkpoint string) error {
	pr, merged, err := e.provenMergedPR(ctx, task, repo)
	if err != nil {
		return fmt.Errorf("%w (%v)", cause, err)
	}
	if merged {
		if err := e.finalizeMergedTask(ctx, task, pr); err != nil {
			return err
		}
		removeLeadCheckpoint(checkpoint)
		return nil
	}
	if task.PRNumber > 0 && pr.State == "closed" {
		if err := e.pauseClosedPR(ctx, task, pr,
			fmt.Sprintf("交付失败原因：%v。", cause)); err != nil {
			return err
		}
	} else {
		if err := e.setAttention(ctx, task, store.NeedsInput, "needs_input", noChangesPrompt(cause), func(t *store.Task) {
			t.ResumeState = store.Running
			t.ReconcileReason, t.ReconcileAction = "", ""
		}); err != nil {
			return err
		}
	}
	// The controller completed, so its sessions are closed; the paused task
	// resumes through a fresh Lead phase and never through this checkpoint.
	removeLeadCheckpoint(checkpoint)
	return nil
}

// noChangesPrompt is the actionable needs_input text for a real ErrNoChanges
// delivery failure: it names both diagnostics (the no-change cause, which may
// already carry a failed PR recheck summary) and offers only the choices
// valid for needs_input — concrete remaining changes or the explicit
// no-change closure. It never advertises slash recovery commands, which are
// reserved for the reconcile state and a pending merge effect.
func noChangesPrompt(cause error) string {
	return fmt.Sprintf("工作区相对基线没有任何待交付改动（%v）。请回复仍需完成的具体改动；如果确认无需继续改动并结单，请明确回复「无需继续改动，结单」。", cause)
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
	case "no_changes":
		if strings.TrimSpace(res.Summary) == "" {
			return leadResult{}, errors.New(`lead status "no_changes" requires a non-empty summary`)
		}
		if strings.TrimSpace(res.Question) != "" || len(res.Options) > 0 || strings.TrimSpace(res.PRBody) != "" {
			return leadResult{}, errors.New(`lead status "no_changes" rejects a question, options and a PR body`)
		}
	default:
		return leadResult{}, fmt.Errorf("lead returned an unknown status %q", res.Status)
	}
	return res, nil
}
