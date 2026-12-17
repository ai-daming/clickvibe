package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	issueadm "github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

const (
	roleLead   = "lead"
	roleReview = "reviewer"
	roleMerge  = "merge"
)

// Rejected-verdict fixtures. leadVerdictRejectedPrefix opens every fixed
// cause for a Lead answer that failed the strict verdict validation;
// leadRequestAppendixHeading and leadRequestLabel frame the private-channel
// evidence appendix the Feishu bridge splits out of the stored reconcile
// reason (the heading must keep matching the bridge's appendix detector).
const (
	leadVerdictRejectedPrefix  = "Lead answer failed verdict validation: "
	leadRequestAppendixHeading = "## 技术证据附录"
	leadRequestLabel           = "Lead 请求："
	// leadRequestLineRunes bounds the one appendix line; the audit field
	// policy already redacted and bounded the intact request before this
	// final display cut.
	leadRequestLineRunes = 400
)

// leadVerdictRejectionError reports one attempted Lead verdict — a bare JSON
// object, a fenced JSON block, or any other valid JSON value emitted for the
// protocol — that failed the strict parser. Reason is
// fixed daemon-owned wording — never model text — so the typed value carries
// audit.FreshCause provenance for the pause cause and renders on public
// GitHub evidence through the existing bind path. The optional request
// excerpt is diagnostic context for the private channel only: it never takes
// part in Error(), so no public surface can retain it.
type leadVerdictRejectionError struct {
	reason  string
	shape   string // applicable valid shape, "" for the supported-shape guide
	request string
}

func (e *leadVerdictRejectionError) Error() string {
	return leadVerdictRejectedPrefix + e.reason
}

// Unwrap provides audit.FreshCause provenance for the fixed cause only.
func (e *leadVerdictRejectionError) Unwrap() error {
	return audit.FreshCause{Detail: e.Error()}
}

// nudge is the mailbox system_nudge message after one rejected verdict: the
// fixed validation reason plus the applicable valid shape, or every supported
// shape for an unknown or malformed verdict. Only fixed vocabulary enters the
// mailbox — the rejected model text is never retained there.
func (e *leadVerdictRejectionError) nudge() string {
	message := "Your previous answer was rejected: " + e.reason + ". Submit a decision with cv-worker decide"
	if e.shape != "" {
		return message + ": " + e.shape
	}
	return message + " with one supported status:\n" + leadVerdictShapeGuide()
}

// privateAppendix renders the audit-judged request excerpt for the stored
// reconcile reason: the intact model text is judged by the outbound privacy
// policy first (credential shapes redact, unprovable fields stay withheld
// with the fixed label), then folded into one bounded "Lead 请求" line under
// the bridge's evidence-appendix heading. The appendix travels only in
// task.ReconcileReason; callers keep it out of the attention prompt and every
// public GitHub surface.
func (e *leadVerdictRejectionError) privateAppendix() string {
	if e.request == "" {
		return ""
	}
	return "\n\n" + leadRequestAppendixHeading + "\n\n" + leadRequestLabel +
		leadRequestLine((audit.Privacy{}).Text(e.request).String())
}

type leadResult struct {
	Status              string           `json:"status"`
	Summary             string           `json:"summary"`
	PRBody              string           `json:"pr_body"`
	Question            string           `json:"question"`
	Options             []string         `json:"options"`
	TakeOver            bool             `json:"take_over,omitempty"`
	ContinueWork        bool             `json:"continue_work,omitempty"`
	GitHubEdits         *leadGitHubEdits `json:"github_edits,omitempty"`
	GitHubAuthorization *[]string        `json:"github_authorization,omitempty"`
	// DeliveryDecision and DeferredEvidence record the human's partial
	// delivery decision on an answer; PartialDelivery declares the work that
	// remains on a done verdict while that decision is in effect.
	DeliveryDecision string               `json:"delivery_decision,omitempty"`
	DeferredEvidence []string             `json:"deferred_evidence,omitempty"`
	PartialDelivery  *leadPartialDelivery `json:"partial_delivery,omitempty"`
	turnID           int64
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
	// A recorded PR may already be merged, which ends the task before any
	// Lead session or worktree preparation. A PR closed without merge
	// initially pauses with valid instructions (reopen the same PR
	// before requesting delivery, or explicitly confirm no further code);
	// after a human reply the Lead is allowed to run, and the closed startup
	// snapshot keeps a normal done verdict from pushing to the known-closed
	// PR.
	pr, merged, err := e.provenMergedPR(ctx, task, repo)
	if err != nil {
		return err
	}
	if merged {
		// HITL clears the reason when it queues a plain resume. That
		// admission also gets branch cleanup after the terminal CAS.
		if task.State == store.Running && task.PendingEffect == "" &&
			task.ReconcileAction == reconcile.Resume && task.ReconcileReason == "" {
			return e.finalizeRecoveredMergedTask(ctx, task, repo, pr)
		}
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
	// Re-check the admission rules on the issue just fetched (no extra
	// remote read): a task queued before its first execution whose issue was
	// opted out or lost its required label must cancel before any worktree,
	// agent session or PR exists. Tasks that already started Lead keep the
	// ordinary resume flow (#246 non-goal: never kill a Lead that began
	// working) — they are identified by the branch recorded at first
	// preparation.
	if task.Branch == "" && !issueadm.Admits(repo, issue) {
		return e.update(ctx, task, func(t *store.Task) {
			t.State = store.Cancelled
			t.ReconcileReason, t.ReconcileAction = "", ""
		})
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber, taskDeliveryRound(task))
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
	return e.controlLead(ctx, task, repo, &issue, ws, before, pr, e.Detached, nil, nil, checkpoint, false)
}

func resumeLeadPrompt(repo config.Repo, task store.Task, base string) string {
	issue := issueadm.Issue{
		Number: task.IssueNumber,
		Title:  task.Title,
		Body:   "Use the existing Lead conversation for the original requirements if it is available.",
	}
	return leadPrompt(repo, issue, base, task.Steering, task.ReplyText, task.ReviewReport, task.DeliveryHistory...)
}

// controlLead drives the shared Lead control phase: the task controller
// (with identical callbacks, worker TaskEnvironment creation and delivery
// phase for both the fresh lead path and ResumeActors), then hands the
// verified Lead worktree to the existing delivery phase. det routes fresh
// sessions through detached shim processes; adopted carries the shim metas
// of processes left running by a previous daemon; ready is fired exactly
// once by the controller once initialization and adoption attach completed.
// startupPR carries the preflight PR snapshot or the restored closed-PR
// marker. A done verdict must recheck a known-closed PR before delivery.
// checkpoint is the durable lead checkpoint path, removed only after an
// ordinary successful phase completion or a hard cancellation with no live
// actor left; a hot detach preserves it. The issue is nil on hot takeover,
// which skips the remote issue read.
func (e *Engine) controlLead(ctx context.Context, task *store.Task, repo config.Repo,
	issue *issueadm.Issue, ws Workspace, before string, startupPR merge.PullRequest, det *DetachedSessions,
	adopted map[string]shim.Meta, ready func(error), checkpoint string, checkPendingDelivery bool) error {
	// The opaque snapshot proofs published by this control phase belong to
	// it alone; a later phase re-publishes them from its own reads.
	defer clearLeadSnapshotProofs(task.ID)
	var prompt, dispatch, workerText, verificationDigest string
	// declaredEvidence is nil on hot takeover: that controller cannot check a
	// deferred evidence name against the Issue's declarations.
	var declaredEvidence []review.Requirement
	if issue != nil {
		identityValid := validateReviewIssue(*issue, task, repo) == nil
		if identityValid {
			verificationDigest = issueReviewDigest(issue.Body)
			workerText = workerIssueText(*issue)
		}
		prompt = leadPrompt(repo, *issue, ws.BaseSHA, task.Steering, task.ReplyText, task.ReviewReport, task.DeliveryHistory...)
		spec, err := e.taskSpecContext(ctx, task, *issue, ws.BaseSHA)
		if err != nil {
			return err
		}
		extra := spec
		if metadataContext := e.leadGitHubEditContext(ctx, task, repo); metadataContext != "" {
			extra += metadataContext
			if identityValid {
				extra += e.leadIssueSnapshotProofContext(task, repo, issue.Body)
			}
		}
		candidate := verification.Candidate{Commit: before, IssueDigest: verificationDigest}
		extra += e.observeCandidateVerification(ctx, task.ID, ws.Dir, candidate,
			taskRequirements(task, issue.Body), nil).prompt()
		if identityValid {
			declaredEvidence = review.Requirements(issue.Body)
			if task.ReviewReport == "" && len(task.DeliveryHistory) == 0 && task.PartialDelivery == nil && task.ReplyText == "" && task.PRNumber == 0 && workerText != "" {
				dispatch = leadDispatchPrompt(repo, *issue, task.Steering) + extra
			}
		}
		prompt += extra
	}
	var discussionRoot string
	if w, ok := e.Worktrees.(*Worktrees); ok && w.StateDir != "" {
		discussionRoot = filepath.Join(w.StateDir, "intake", "repos", "lead")
	}
	ctrl := NewTaskController(ControllerConfig{
		DiscussionRoot: discussionRoot,
		Store:          e.Store, Task: *task, Repo: repo, Workspace: ws, NewDriver: e.NewDriver,
		DrainMode:            e.DrainMode,
		LogRoot:              e.LogRoot,
		Detached:             det,
		Adopted:              adopted,
		CheckPendingDelivery: checkPendingDelivery,
		Ready:                ready,
		DeclaredEvidence:     declaredEvidence,
		LeadClosingCommits: func(commitCtx context.Context, base string, issueNumber int) ([]string, error) {
			w, ok := e.Worktrees.(*Worktrees)
			if !ok {
				return nil, errLeadCandidateUnavailable
			}
			return w.LeadClosingCommits(commitCtx, ws, base, issueNumber)
		},
		LeadSessionDir:          filepath.Join(filepath.Dir(ws.Dir), ".lead-sessions", fmt.Sprint(task.IssueNumber)),
		LeadPrompt:              prompt,
		DispatchPrompt:          dispatch,
		WorkerIssueText:         workerText,
		LeadBefore:              before,
		LeadIssueUnavailable:    issue == nil,
		VerificationIssueDigest: verificationDigest,
		LeadReplyContext: func(replyCtx context.Context) (string, *workerIssueSnapshot) {
			return e.refreshLeadGitHubReplyContext(replyCtx, task.ID, repo)
		},
		NeedsInput: func(tx *store.Tx, verdict leadResult) error {
			return leadNeedsInput(tx, task.ID, verdict)
		},
		Answer: func(tx *store.Tx, verdict leadResult) error {
			return e.routeLeadAnswer(tx, *task, verdict)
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
		if _, ok := e.Worktrees.(*Worktrees); ok {
			e.cleanupCancelledWorktrees(cleanupCtx, repo, task)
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
	return e.executeLeadDecision(ctx, task, repo, ws, startupPR, checkpoint, outcome.LeadTurnID)
}

func (e *Engine) deliverLeadDone(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	before string, startupPR merge.PullRequest, checkpoint string, decision store.LeadDecision) error {

	// A closed startup PR must never receive a push: recheck once and pause
	// again when a delivery is attempted while it is still closed. A PR that
	// merged meanwhile converges, and a human-reopened PR falls through to
	// the ordinary delivery gates.
	if startupPR.Number > 0 && startupPR.State == "closed" {
		if startupPR.Number != task.PRNumber {
			return fmt.Errorf("recorded PR changed from #%d to #%d since Lead startup", startupPR.Number, task.PRNumber)
		}
		pr, err := e.readRecordedPR(ctx, task, repo)
		if err != nil {
			return err
		}
		switch {
		case pr.State == "merged":
			if err := e.claimLeadDecision(ctx, task, decision, nil); err != nil {
				return err
			}
			if err := e.finalizeMergedTask(ctx, task, pr); err != nil {
				return err
			}
			removeLeadCheckpoint(checkpoint)
			return nil
		case pr.State == "closed":
			if err := e.claimLeadDecision(ctx, task, decision, nil); err != nil {
				return err
			}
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
			if claimErr := e.claimLeadDecision(ctx, task, decision, nil); claimErr != nil {
				return claimErr
			}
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
		return tx.UpdateActorTurnFiles(task.ID, decision.TurnID, changed)
	}); err != nil {
		return err
	}
	// Done Gate (strict baseline, daemon.md §6.3): the candidate must
	// contain the latest origin/<base> before any push, PR write or review
	// hand-off. The check runs after the controller released its workers and
	// before the same-HEAD bypass below, so a stale candidate can never be
	// pushed or frozen into a PR. On drift the accepted decision is claimed
	// first (admission, authority/state checks and the human-reply budget
	// reset) and only then does the drift transition account the round.
	latest, drifted, err := e.gateCandidateAncestryAdmission(ctx, task, repo, ws, func() error {
		return e.claimLeadDecision(ctx, task, decision, nil)
	})
	if err != nil || drifted {
		return err
	}
	plan, err := decodeLeadDecision(decision)
	if err != nil {
		return err
	}
	sameHead := task.PRNumber > 0 && task.ReviewedBaseSHA != "" && storedReviewBaseline(task.ReviewReport) == head
	if !sameHead && plan.Verdict.GitHubEdits != nil && task.PRNumber > 0 && head == before {
		// An older task may have no review freeze. A matching open PR and
		// its remote branch can prove the unchanged candidate directly.
		pr, err := e.readDeliveryPR(ctx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		if !matchesTaskPR(task, repo, pr, head) || !pr.SameRepositoryHead || pr.State != "open" {
			return errors.New("GitHub metadata delivery could not verify the recorded PR on the unchanged candidate")
		}
		sameHead = true
	}
	if sameHead {
		ctx = context.WithValue(ctx, sameHeadDeliveryKey{}, sameHeadDelivery{
			base: latest, body: leadDoneBody(*task, plan.Verdict), verdict: plan.Verdict,
		})
	}
	if err := e.deliverLeadCandidate(ctx, task, repo, ws, head, latest, decision, sameHead); err != nil {
		return err
	}
	// Only a fully delivered phase serves the checkpoint.
	removeLeadCheckpoint(checkpoint)
	return nil
}

// provenMergedPR reports whether the validated PR has already merged.
func (e *Engine) provenMergedPR(ctx context.Context, task *store.Task, repo config.Repo) (merge.PullRequest, bool, error) {
	pr, err := e.readRecordedPR(ctx, task, repo)
	return pr, pr.State == "merged", err
}

// readRecordedPR checks the recorded PR's identity and state at Lead
// lifecycle boundaries. A task without a PR requires no remote read.
func (e *Engine) readRecordedPR(ctx context.Context, task *store.Task, repo config.Repo) (merge.PullRequest, error) {
	if task.PRNumber <= 0 {
		return merge.PullRequest{}, nil
	}
	pr, err := e.GitHub.GetPRLifecycle(ctx, repo, task.PRNumber)
	if err != nil {
		cause := fmt.Errorf("recheck recorded PR #%d: %w", task.PRNumber, err)
		// The execution summary also removes password and cookie assignments.
		return merge.PullRequest{}, boundedPhaseError{
			detail: summarizeExecutionError(github.RedactDiagnostic(cause.Error())),
			cause:  cause,
		}
	}
	if err := verifyPRIdentity(task, repo, pr); err != nil {
		return merge.PullRequest{}, err
	}
	return pr, nil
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
	prompt := fmt.Sprintf("关联 PR #%d（%s）已关闭且未合入，任务不会向已关闭的 PR 推送提交。请先在 GitHub 上重新打开该 PR 后再要求继续交付；如果确认无需继续改动并结单，请单独回复「无需继续改动，结单」或「暂不修复」。", task.PRNumber, pr.URL)
	if cause != "" {
		prompt += "\n" + cause
	}
	return e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
		t.ResumeState = store.Running
		t.ReconcileReason, t.ReconcileAction = "", ""
	})
}

// authorizeNoChanges binds the latest resolved human confirmation to the
// exact Lead turn that received it. The first turn may receive it via the
// seed prompt if no actor existed when the human replied.
func authorizeNoChanges(tx *store.Tx, task store.Task, turnID int64) error {
	if !store.IsNoChangesConfirmation(task.ReplyText) {
		return errUnauthorizedNoChanges
	}
	leadID := store.LeadActorID(task.ID)
	turns, err := tx.RecentActorTurns(task.ID, leadID)
	if err != nil {
		return err
	}
	if len(turns) == 0 || turns[0].ID != turnID || turns[0].Status != store.TurnDone {
		return errUnauthorizedNoChanges
	}
	attention, err := tx.LatestAttention(task.ID)
	if errors.Is(err, store.ErrNotFound) {
		return errUnauthorizedNoChanges
	}
	if err != nil {
		return err
	}
	if attention.Kind != "needs_input" || attention.Status != "resolved" ||
		attention.ResolvedByChannel == "" || attention.Response != task.ReplyText ||
		attention.ResolvedAt == nil || !attention.ResolvedAt.Before(turns[0].StartedAt) {
		return errUnauthorizedNoChanges
	}
	if len(turns) == 2 && (turns[0].TriggerKind != "human_input" ||
		!attention.ResolvedAt.After(turns[1].StartedAt)) {
		return errUnauthorizedNoChanges
	}
	inputs, err := tx.LeadTurnInputs(task.ID, turnID)
	if err != nil {
		return err
	}
	if len(inputs) > 0 {
		for i := len(inputs) - 1; i >= 0; i-- {
			if inputs[i].Kind != store.MailboxHumanReply {
				continue
			}
			var input store.LeadReply
			if err := json.Unmarshal(inputs[i].Payload, &input); err != nil {
				return err
			}
			if input.Phase == store.NeedsInput && input.AttentionID != nil &&
				*input.AttentionID == attention.ID && input.Message == task.ReplyText {
				return nil
			}
			break
		}
		return errUnauthorizedNoChanges
	}
	return nil
}

// concludeNoChanges verifies the worktree and recorded PR without delivery,
// then settles the task using the same durable authorization as the controller.
func (e *Engine) concludeNoChanges(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, before, checkpoint string, turnID int64) error {
	if err := assertUnchangedWorkspace(ctx, e.Worktrees, ws, before); err != nil {
		return err
	}
	pr, merged, err := e.provenMergedPR(ctx, task, repo)
	if err != nil {
		return err
	}
	if err := e.settleNoChanges(ctx, task, pr, merged, ws, before, turnID); err != nil {
		return err
	}
	removeLeadCheckpoint(checkpoint)
	if !merged {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		e.cleanupCancelledWorktrees(cleanupCtx, repo, task)
	}
	return nil
}

func (e *Engine) cleanupCancelledWorktrees(ctx context.Context, repo config.Repo, task *store.Task) {
	if err := e.Worktrees.Cleanup(ctx, repo, task.IssueNumber); err != nil {
		slog.Warn("runner: cancelled task worktree cleanup failed",
			"task", task.ID, "error", summarizeExecutionError(err.Error()))
	}
}

// settleNoChanges rechecks ownership, authorization and mailbox state after
// the read-only PR lookup, in the same transaction as the terminal write.
func (e *Engine) settleNoChanges(ctx context.Context, task *store.Task, pr merge.PullRequest, merged bool, ws Workspace, before string, turnID int64) error {
	var settled store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		leadID := store.LeadActorID(task.ID)
		pending, err := tx.PendingActorMessages(task.ID, leadID)
		if err != nil {
			return err
		}
		if len(pending) != 0 {
			return errUndeliveredLeadInput
		}
		if current.State != store.Running || current.Revision != task.Revision || current.PendingEffect != "" {
			return store.ErrConflict
		}
		if err := authorizeNoChanges(tx, current, turnID); err != nil {
			return err
		}
		lead, err := tx.Actor(task.ID, leadID)
		if err != nil {
			return err
		}
		if lead.State != store.ActorIdle || lead.LastAction != leadDone {
			return store.ErrConflict
		}
		hasWorkers, err := tx.HasRunningWorkers(task.ID)
		if err != nil {
			return err
		}
		if hasWorkers {
			return store.ErrConflict
		}
		if err := closeLeadActorTerminal(tx, task.ID); err != nil {
			return err
		}
		if merged {
			current.State, current.PRURL = store.Merged, pr.URL
			current.BaseDriftRounds = 0
		} else {
			current.State = store.Cancelled
		}
		current.ResumeState = ""
		current.ReconcileAction, current.ReconcileReason = "", ""
		if err := assertUnchangedWorkspace(ctx, e.Worktrees, ws, before); err != nil {
			return err
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		settled = current
		return nil
	})
	if err == nil {
		*task = settled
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
// explicit no-further-change confirmation. A failed PR recheck pauses with
// both diagnostics, including when the controller was adopted.
func (e *Engine) pauseNoChanges(ctx context.Context, task *store.Task, repo config.Repo,
	cause error, checkpoint string) error {
	pr, merged, err := e.provenMergedPR(ctx, task, repo)
	if err != nil {
		if errors.Is(context.Cause(ctx), ErrHotDetach) {
			return ErrHotDetach
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cause = fmt.Errorf("%w (%v)", cause, err)
		if err := e.pauseForNoChanges(ctx, task, cause); err != nil {
			return errors.Join(cause, err)
		}
		removeLeadCheckpoint(checkpoint)
		return nil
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
		if err := e.pauseForNoChanges(ctx, task, cause); err != nil {
			return err
		}
	}
	// The controller completed, so its sessions are closed; the paused task
	// resumes through a fresh Lead phase and never through this checkpoint.
	removeLeadCheckpoint(checkpoint)
	return nil
}

func (e *Engine) pauseForNoChanges(ctx context.Context, task *store.Task, cause error) error {
	return e.setAttention(ctx, task, store.NeedsInput, "needs_input", noChangesPrompt(cause), func(t *store.Task) {
		t.ResumeState = store.Running
		t.ReconcileReason, t.ReconcileAction = "", ""
	})
}

// noChangesPrompt is the actionable needs_input text for a real ErrNoChanges
// delivery failure: it names both diagnostics (the no-change cause, which may
// already carry a failed PR recheck summary) and offers only the choices
// valid for needs_input — concrete remaining changes or the explicit
// no-change closure. Slash recovery commands belong to the reconcile state.
func noChangesPrompt(cause error) string {
	return fmt.Sprintf("工作区相对基线没有任何待交付改动（%v）。请回复仍需完成的具体改动；如果确认无需继续改动并结单，请单独回复「无需继续改动，结单」或「暂不修复」。", cause)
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
	if err := tx.SaveLeadWait(&task); err != nil {
		return err
	}
	return tx.NewAttention(task, "needs_input", safeAttentionReport(question))
}

func (w *Worktrees) LeadChangedFiles(ctx context.Context, ws Workspace, before, after string) ([]string, error) {
	cmd := gitexec.Command(ctx, "diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", before, after, "--")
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
// An attempted verdict — a bare JSON object, a fenced JSON block, or any
// other valid JSON value the model emitted for the protocol — fails as a
// typed leadVerdictRejectionError whose fixed reason and shape guidance feed
// the Lead's recovery nudge and the bounded pause cause. Ordinary prose and
// empty output stay plain parse failures with their unchanged branch-E
// handling.
func parseLeadResult(text string) (leadResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return leadResult{}, errors.New("lead returned no result")
	}
	if !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "```") && !json.Valid([]byte(text)) {
		// Ordinary prose carries no verdict attempt: json.Valid already
		// failed, so nothing can decode here. The plain fixed failure never
		// reaches the plain nudge or the three-turn pause cause.
		return leadResult{}, errors.New("lead result is not a single JSON object")
	}
	if strings.HasPrefix(text, "```") {
		fence, body, ok := strings.Cut(text, "\n")
		if !ok || (fence != "```" && fence != "```json") || !strings.HasSuffix(body, "\n```") {
			return leadResult{}, &leadVerdictRejectionError{reason: "Lead result has an invalid JSON code fence"}
		}
		text = strings.TrimSuffix(body, "\n```")
	}
	var res leadResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		// Fixed wording only: JSON syntax and type detail would echo arbitrary
		// model text into nudges, mailbox payloads and pause causes.
		return leadResult{}, &leadVerdictRejectionError{reason: "Lead result is not a single JSON object"}
	}
	if err := validateLeadVerdict(res); err != nil {
		return leadResult{}, err
	}
	return res, nil
}

// validateLeadVerdict enforces the strict cross-field and per-status rules.
// Every failure is a typed rejection with the exact existing wording and the
// applicable valid shape; an unknown status never quotes the model's value.
func validateLeadVerdict(res leadResult) error {
	if res.GitHubEdits != nil && res.Status != "done" {
		return &leadVerdictRejectionError{reason: "GitHub edits require a done verdict", shape: leadShapeDone}
	}
	if res.TakeOver && res.Status != "answer" {
		return &leadVerdictRejectionError{reason: "take_over requires an answer verdict", shape: leadShapeAnswer}
	}
	if res.ContinueWork && res.Status != "answer" {
		return &leadVerdictRejectionError{reason: "continue_work requires an answer verdict", shape: leadShapeAnswer}
	}
	if err := validateLeadDeliveryProperties(res); err != nil {
		return err
	}
	switch res.Status {
	case "done":
		if strings.TrimSpace(res.Summary) == "" || strings.TrimSpace(res.Question) != "" {
			return &leadVerdictRejectionError{reason: "Lead status done requires a summary and no open question", shape: leadShapeDone}
		}
	case "needs_input":
		if strings.TrimSpace(res.Question) == "" {
			return &leadVerdictRejectionError{reason: `lead status "needs_input" requires a non-empty question`, shape: leadShapeNeedsInput}
		}
	case "no_changes":
		if strings.TrimSpace(res.Summary) == "" {
			return &leadVerdictRejectionError{reason: `lead status "no_changes" requires a non-empty summary`, shape: leadShapeNoChanges}
		}
		if strings.TrimSpace(res.Question) != "" || len(res.Options) > 0 || strings.TrimSpace(res.PRBody) != "" {
			return &leadVerdictRejectionError{reason: `lead status "no_changes" rejects a question, options and a PR body`, shape: leadShapeNoChanges}
		}
	case "review":
		if strings.TrimSpace(res.Summary) == "" {
			return &leadVerdictRejectionError{reason: `lead status "review" requires a non-empty summary`, shape: leadShapeReview}
		}
		if strings.TrimSpace(res.Question) != "" || len(res.Options) > 0 || strings.TrimSpace(res.PRBody) != "" {
			return &leadVerdictRejectionError{reason: `lead status "review" rejects a question, options and a PR body`, shape: leadShapeReview}
		}
	case "answer":
		if strings.TrimSpace(res.Summary) == "" {
			return &leadVerdictRejectionError{reason: `lead status "answer" requires a non-empty summary`, shape: leadShapeAnswer}
		}
		if strings.TrimSpace(res.Question) != "" || len(res.Options) > 0 || strings.TrimSpace(res.PRBody) != "" {
			return &leadVerdictRejectionError{reason: `lead status "answer" rejects a question, options and a PR body`, shape: leadShapeAnswer}
		}
	default:
		// The raw status value is model text: state the fixed fact and point
		// at every supported shape instead.
		return &leadVerdictRejectionError{reason: "lead returned an unknown status"}
	}
	return nil
}

// rejectedLeadRequest extracts the diagnostic request context from one
// rejected verdict: only a single decodable needs_input object contributes
// its question (or the legacy required_input field, accepted solely as
// diagnostic context — never as a protocol alias), and nothing else from the
// payload is read. The result feeds only the private-channel appendix.
func rejectedLeadRequest(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if strings.HasPrefix(text, "```") {
		fence, body, ok := strings.Cut(text, "\n")
		if !ok || (fence != "```" && fence != "```json") || !strings.HasSuffix(body, "\n```") {
			return ""
		}
		text = strings.TrimSuffix(body, "\n```")
	}
	var probe struct {
		Status        string `json:"status"`
		Question      string `json:"question"`
		RequiredInput string `json:"required_input"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &probe); err != nil || probe.Status != "needs_input" {
		return ""
	}
	if question := strings.TrimSpace(probe.Question); question != "" {
		return question
	}
	return strings.TrimSpace(probe.RequiredInput)
}
