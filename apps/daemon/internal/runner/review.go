package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
	"github.com/ai-daming/clickvibe/apps/internal/reviewwait"
)

// errDrainYield marks a stage-drain yield taken at a safe CI polling
// iteration boundary: no durable state was written, so the caller parks the
// task with its review state preserved.
var errDrainYield = errors.New("stage drain: yielding at CI iteration boundary")

// errReviewSuperseded marks a CI wait that stopped because the task row left
// the reviewing phase (a cancel, takeover, or another admission) while the
// daemon waited for the required checks. The task pointer carries the
// refreshed row, so callers stop benignly without persisting or publishing
// anything for a task the user no longer owns this way.
var errReviewSuperseded = errors.New("stage CI wait: the task left the reviewing phase")

var errReviewContractChanged = errors.New("stage CI wait: the Issue contract changed")

func (e *Engine) review(ctx context.Context, task *store.Task, repo config.Repo) error {
	// A pending natural lead reply routes the task back to Running before any
	// fresh review round starts (#350). The check is a single store
	// transaction: no GitHub, worktree, or reviewer read happens on a routed
	// or failed turn.
	routed, err := e.routeLeadReplyBeforeReview(ctx, task)
	if err != nil {
		return err
	}
	if routed {
		return nil
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber, taskDeliveryRound(task))
	if err != nil {
		return err
	}
	head, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	// Review entry baseline gate: compare the fresh Git base with the frozen
	// Done Gate baseline before any reviewer work, so a base that advanced
	// past the candidate is authoritative drift rather than a generic
	// reviewer failure.
	frozen, drifted, err := e.reviewBaseline(ctx, task, repo, ws)
	if err != nil {
		return err
	}
	if drifted {
		return e.handleBaseDrift(ctx, task, repo, ws, task.ReviewedBaseSHA, frozen)
	}
	pr, err := e.readReviewPR(ctx, task, repo, head)
	if err != nil {
		return err
	}
	if pr.BaseSHA == "" || (pr.BaseSHA != frozen && repo.GitMergeQueue == nil) {
		// A non-Draft mismatch can mean the target moved during the PR read.
		if pr.BaseSHA != "" && !pr.IsDraft {
			if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, frozen); err != nil {
				if errors.Is(err, baseDriftHandled) {
					return nil
				}
				return err
			}
		}
		return reviewBaseMismatch(pr, frozen)
	}
	if task.ReviewedSHA == head && task.ReviewReport != "" {
		// Issue contract gate (#350): the frozen reviewed outcome only
		// fast-paths when the live issue still matches the recorded contract.
		if repo.MergePolicy == "manual" {
			proceed, err := e.validateReviewBeforeMergeApproval(ctx, task, repo, &pr)
			if err != nil || !proceed {
				return err
			}
			return e.finishApprovedReview(ctx, task, repo, ws, pr)
		}
		proceed, err := e.validateMergeReviewContract(ctx, task, repo)
		if err != nil || !proceed {
			return err
		}
		return e.afterReview(ctx, task, repo, ws)
	}
	var liveIssue issue.Issue
	if repo.GitMergeQueue == nil {
		readIssueAndGate := func(readCtx context.Context) error {
			snapshot, err := e.GitHub.GetIssue(readCtx, repo, task.IssueKey)
			if err != nil {
				return boundedPhaseCause(fmt.Errorf("review entry: read Issue: %w", err))
			}
			liveIssue = snapshot
			// The frozen-base check fetches real Git refs: bound it by the
			// task context, never the hosted-CI poll window (see fetchBase in
			// the guarded merge) so an expiring window cannot kill a git
			// update-ref mid-flight.
			return e.gateFrozenBase(ctx, ctx, task, repo, ws, frozen)
		}
		if !pr.ChecksGreen && pr.ChecksPending && !pr.IsDraft && !pr.Conflicting {
			// An eligible reviewer can start during CI after the final entry gate.
			if e.drainStage(ctx) {
				return e.parkAndStop(ctx, task)
			}
			// The first observed pending instant starts the durable wait's
			// elapsed clock, including this parallel Reviewer turn (#380).
			ctx = withCIPendingSince(ctx, e.ciNow())
			err = readIssueAndGate(ctx)
		} else {
			pr, err = e.waitForChecksWithGreenGate(ctx, task, repo, ws, pr, head, frozen, true, readIssueAndGate)
		}
	} else {
		liveIssue, err = e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	}
	if err != nil {
		switch {
		case errors.Is(err, baseDriftHandled), errors.Is(err, errReviewSuperseded),
			errors.Is(err, errCIWaitParked), errors.Is(err, errCIWaitEscalated),
			errors.Is(err, errCIWaitSuperseded):
			return nil
		case errors.Is(err, errDrainYield):
			return e.parkAndStop(ctx, task)
		}
		return err
	}
	// A natural reply can send work to Lead, but the same frozen
	// candidate still belongs to the authorized takeover.
	issueDigest := issueReviewDigest(liveIssue.Body)
	requirements := taskRequirements(task, liveIssue.Body)
	// A hosted-CI wait can carry a validated detached Reviewer approval that
	// was discovered while checks were still pending. When every fresh
	// binding still matches it, apply that exact result through the ordinary
	// gated review path — never a second Reviewer turn and never a second
	// round increment. A changed binding retires the stale wait evidence.
	currentPRDigest := prDigest(pr.Title, pr.Body)
	if task.CIWait != nil {
		prior := e.ciWaitPriorForBase(task, store.Reviewing, head, frozen, repo.BaseBranch, currentPRDigest, issueDigest)
		if prior == nil || prior.DeferredReview == nil {
			task.CIWait = nil
		} else {
			deferred := prior.DeferredReview
			verdict, parseErr := review.Parse(deferred.Text)
			if parseErr == nil && verdict.Baseline == head && deferred.PRDigest == currentPRDigest &&
				(deferred.IssueDigest == "" || deferred.IssueDigest == issueDigest) {
				return e.completeReviewBound(ctx, task, repo, ws, head, frozen, currentPRDigest,
					issueDigest, verdict, deferred.Text, deferred.RunID)
			}
			task.CIWait = nil
		}
	}
	binding := store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: head, BaseSHA: frozen,
		BaseBranch: repo.BaseBranch, IssueDigest: issueDigest}
	previous, err := e.Store.PreviousReviewTakeover(ctx, task.ID, binding)
	if err != nil {
		return err
	}
	if previous != nil {
		previous.Requirements = review.EvaluateRequirements(requirements, head, pr.HeadSHA, pr.SuccessfulJobs(), nil)
		return e.restoreReviewerTakeover(ctx, task, *previous)
	}

	// No eager diff read here (#425): the prompt carries only the review
	// gate's authoritative frozen base and candidate head, and the Reviewer
	// reads the committed change on demand from its detached worktree.
	skill, err := review.LoadSkill(e.SkillsDir)
	if err != nil {
		return err
	}
	record := store.Run{Role: roleReview, Label: "independent review", Attempt: task.ReviewRounds + 1}
	runs, err := e.Store.Runs(ctx, task.ID, false)
	if err != nil {
		return err
	}
	execution := make([]reviewRunEvidence, 0, len(runs))
	for _, run := range runs {
		if run.Role == roleLead && run.Label != "worktree setup" {
			id := run.ID
			record.ParentRunID = &id
		}
		execution = append(execution, reviewRunEvidence{
			ID: run.ID, ParentRunID: run.ParentRunID, ResumedFrom: run.ResumedFrom,
			Role: run.Role, Model: run.Model, Status: run.Status,
		})
	}
	prompt := queueAwareReviewerPrompt(repo, skill, liveIssue, pr, execution, *task, head, frozen)
	prompt += "\n\nRecord the checks and actual outcomes for free-text Verification guidance in the normal `verification` field. Free-text guidance requires no evidence link. If you must WAIT, name the missing item and any known accessible place to inspect or provide it."
	candidate := verification.Candidate{Commit: head}
	if validateReviewIssue(liveIssue, task, repo) == nil {
		candidate.IssueDigest = issueDigest
	}
	prompt += e.observeCandidateVerification(ctx, task.ID, ws.Dir, candidate, requirements, &pr).prompt()
	hasManual := slices.ContainsFunc(requirements, func(r review.Requirement) bool { return r.Kind == review.Manual })
	if hasManual {
		prompt += "\n\nFor each explicit Manual declaration, provide a `manual_evidence` entry with name, candidate_sha, the executed command matching the declaration, result (pass for a successful measurement), and an HTTPS evidence_url pointing to the retained result. Use an existing PR comment, CI result, or authenticated Web Console run log that contains the evidence."
	}
	if e.Detached != nil {
		// The detached path owns the scratch checkout until the post-review
		// gates completed and the outcome is durable.
		return e.reviewDetachedBound(ctx, task, repo, ws, head, frozen, prDigest(pr.Title, pr.Body),
			record, prompt, issueDigest,
			review.EvaluateRequirements(requirements, head, pr.HeadSHA, pr.SuccessfulJobs(), nil)...)
	}
	verdict, reviewText, runID, err := e.runReviewer(ctx, task, repo, ws, head, record, prompt)
	if err != nil || task.State != store.Reviewing {
		return err
	}
	// The PR title/body digest binds the verdict to the exact snapshot the
	// reviewer saw, so a resume validates against the same frozen text.
	return e.completeReviewBound(ctx, task, repo, ws, head, frozen, prDigest(pr.Title, pr.Body), issueDigest, verdict, reviewText, runID)
}

// completeReview is the shared post-review path for fresh direct turns and
// resumed detached turns. It restores the original gate ordering: the
// candidate is revalidated against the exact frozen digest, the true latest
// Git base is confirmed for every approval, and green CI is awaited BEFORE
// any verdict or ReadyToMerge state is written, so a detached resume applies
// the same gates as a fresh direct turn.
func (e *Engine) completeReview(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	head, frozen, digest string, verdict *review.Verdict, reviewText string, runID ...int64,
) error {
	return e.completeReviewBound(ctx, task, repo, ws, head, frozen, digest, "", verdict, reviewText, runID...)
}

// completeReviewBound carries the frozen Issue contract digest. An empty
// digest keeps the legacy unbound behavior: no issue re-read and no digest
// persistence.
func (e *Engine) completeReviewBound(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	head, frozen, digest, issueDigest string, verdict *review.Verdict, reviewText string, runID ...int64,
) error {
	started := time.Now()
	local, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	if local != head {
		return fmt.Errorf("local candidate changed while reviewing (expected %s, got %s)", snapshotSHA(head), snapshotSHA(local))
	}
	if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, frozen); err != nil {
		if errors.Is(err, baseDriftHandled) {
			return nil
		}
		return err
	}
	latest, err := e.readReviewPR(ctx, task, repo, head)
	if err != nil {
		return err
	}
	if prDigest(latest.Title, latest.Body) != digest {
		return fmt.Errorf("PR title or body changed while reviewing")
	}
	if repo.GitMergeQueue == nil && latest.BaseSHA != frozen {
		// The target may have moved during the PR read. As at the CI gate,
		// a Draft does not trigger a drift check.
		if !latest.IsDraft {
			if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, frozen); err != nil {
				if errors.Is(err, baseDriftHandled) {
					return nil
				}
				return err
			}
		}
		return reviewBaseMismatch(latest, frozen)
	}
	if repo.GitMergeQueue != nil && verdict.Decision == review.Approve {
		// Confirm target existence while leaving live integration to the queue.
		if _, err := e.checkBase(ctx, repo, ws, ""); err != nil {
			return err
		}
	}
	var requirements []review.Requirement
	if issueDigest != "" {
		// Issue contract gate (#350): before any verdict application, re-read
		// only the base issue fields and compare the frozen digest. A changed
		// contract returns benignly with the task still in Reviewing, so the
		// scheduler reruns the review against the new contract; a failed read
		// or invalid identity fails loudly.
		live, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
		if err != nil {
			return err
		}
		if err := validateReviewIssue(live, task, repo); err != nil {
			return err
		}
		if issueReviewDigest(live.Body) != issueDigest {
			return nil
		}
		requirements = taskRequirements(task, live.Body)
	}
	waitedForApprovalChecks := false
	if verdict.Decision == review.Approve && repo.GitMergeQueue == nil {
		waitedForApprovalChecks = !latest.ChecksGreen && latest.ChecksPending
		var reviewRunID int64
		if len(runID) > 0 {
			reviewRunID = runID[0]
		}
		// A validated approval discovered while checks are still pending
		// freezes its exact result with the binding it was validated against:
		// a later admission applies it without a second Reviewer turn or a
		// second round increment. The ordinary review commit transaction
		// consumes it exactly once and clears the wait record.
		deferred := &store.DeferredReview{
			Text: reviewText, PRDigest: digest, IssueDigest: issueDigest,
			RunID: reviewRunID, Attempt: task.ReviewRounds + 1,
		}
		checked, err := e.waitForCheckSnapshotWith(ctx, task, repo, ws, latest, head, frozen, false,
			func(readCtx context.Context) error {
				if waitedForApprovalChecks {
					if issueDigest != "" {
						snapshot, err := e.GitHub.GetIssue(readCtx, repo, task.IssueKey)
						if err != nil {
							return boundedPhaseCause(fmt.Errorf("approval CI: re-read Issue: %w", err))
						}
						if err := validateReviewIssue(snapshot, task, repo); err != nil {
							return err
						}
						if issueReviewDigest(snapshot.Body) != issueDigest {
							return errReviewContractChanged
						}
					}
					local, err := e.Worktrees.Head(readCtx, ws)
					if err != nil {
						return boundedPhaseCause(fmt.Errorf("approval CI: re-read local HEAD: %w", err))
					}
					if local != head {
						return fmt.Errorf("candidate baseline changed while verifying required checks")
					}
				}
				return e.gateFrozenBase(ctx, ctx, task, repo, ws, frozen)
			}, ciWaitOptions{
				stage: store.Reviewing, head: head, baseBranch: repo.BaseBranch,
				prDigest: digest, issueDigest: issueDigest, deferred: deferred,
			})
		if err != nil {
			switch {
			case errors.Is(err, baseDriftHandled), errors.Is(err, errReviewSuperseded),
				errors.Is(err, errReviewContractChanged), errors.Is(err, errCIWaitParked),
				errors.Is(err, errCIWaitEscalated), errors.Is(err, errCIWaitSuperseded):
				return nil
			}
			return err
		}
		if prDigest(checked.Title, checked.Body) != digest {
			return fmt.Errorf("PR title or body changed while verifying required checks")
		}
		latest = checked
	} else if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, frozen); err != nil {
		if errors.Is(err, baseDriftHandled) {
			return nil
		}
		return err
	}
	requirements = redactReviewRequirements(requirements)
	verification := review.EvaluateRequirements(requirements, head, latest.HeadSHA, latest.SuccessfulJobs(), verdict.ManualEvidence)
	evidenceMissing := verdict.Decision == review.Approve && !review.RequirementsComplete(verification)
	detail := store.ReviewVerification{
		ReviewBinding: store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: head, BaseSHA: frozen, BaseBranch: repo.BaseBranch, IssueDigest: issueDigest},
		Requirements:  verification,
	}

	// Count only persisted verdicts. Baseline drift returns before this point.
	designTrip := isDesignTrip(verdict)
	applyVerdict := func(t *store.Task) {
		// The wait is over once the validated verdict commits: clear the
		// durable hosted-CI wait evidence in the same transaction.
		t.CIWait = nil
		t.ReviewReport = reviewText
		t.ReviewedIssueDigest = issueDigest
		t.ReviewedBaseSHA = frozen
		t.ReviewedSHA, t.ApprovedSHA = "", ""
		if verdict.Decision != review.Wait {
			t.ReviewRounds++
		}
		if verdict.Decision == review.Approve && !evidenceMissing {
			t.ReviewedSHA = head
		}
		if verdict.Decision == review.Approve && repo.GitMergeQueue == nil {
			// The post-wait green snapshot resets the repair budget.
			t.CIRepairRounds = 0
		}
		// Replacing the report also replaces its verification snapshot. Every
		// validated bound verdict can still reach an eligible human wait,
		// directly or through Lead, so each persists its frozen verification;
		// unbound verdicts keep no snapshot.
		t.ReviewerVerification = nil
		if issueDigest != "" {
			t.ReviewerVerification = &store.ReviewerVerification{ReviewVerification: detail, PRDigest: digest}
		}
		if designTrip {
			t.ConsecutiveDesignTrips++
		} else {
			t.ConsecutiveDesignTrips = 0
		}
	}
	round := task.ReviewRounds + 1
	var state, kind, prompt, resume string
	var pause error
	switch {
	case verdict.Decision == review.Wait:
		state, resume = store.Running, store.Reviewing
		previous, _ := review.Parse(task.ReviewReport)
		if prior := task.ReviewerVerification; prior != nil && prior.ReviewBinding == detail.ReviewBinding &&
			prior.PRDigest == digest && previous != nil && previous.Decision == review.Wait {
			// The Lead has already had a chance to act on this snapshot.
			state, kind, prompt = store.NeedsInput, store.NeedsInput, reviewWaitAttention(verdict, task)
		}
	case evidenceMissing:
		reason := reviewVerificationPauseReason(reviewPhaseLabel, detail)
		state, kind, prompt, resume = store.NeedsInput, store.NeedsInput, reason, store.Reviewing
		pause = reviewVerificationPause{reason: reason, detail: detail}
	case verdict.Decision == review.Approve && repo.MergePolicy == "manual":
		state, kind, prompt = store.ReadyToMerge, "ready_to_merge", readyToMergePrompt(task)
	case verdict.Decision == review.Approve:
		state = task.State
	case round >= repo.MaxReviewRounds:
		state, kind, prompt, resume = store.NeedsInput, "needs_input",
			"达到配置的审查轮次上限。请确认如何处理以下审查发现。"+reviewPauseSeparator+reviewAttentionContent(verdict, task), store.Running
	// A zero limit disables early escalation.
	case repo.MaxConsecutiveDesignTrips > 0 && designTrip &&
		task.ConsecutiveDesignTrips+1 >= repo.MaxConsecutiveDesignTrips:
		state, kind, prompt, resume = store.NeedsInput, "needs_input",
			designTripPrompt(task.ConsecutiveDesignTrips+1, verdict, task), store.Running
	default:
		state = store.Running
	}
	// The accepted verdict and its review milestone commit in ONE transaction
	// (issue #224), so a hard interruption can no longer lose the audit; an
	// isolated enqueue failure keeps the verdict and settles postcommit.
	milestone := func(ctx context.Context, tx *store.Tx, current *store.Task) error {
		if len(runID) == 0 {
			return nil
		}
		return audit.EnqueueReviewTx(tx, *current, runID[0], round, current.PRNumber, head, *verdict)
	}
	err = e.commitTaskTx(ctx, task, state, kind, prompt, pause, func(t *store.Task) {
		if !waitedForApprovalChecks {
			applyVerdict(t)
		}
		if resume != "" {
			t.ResumeState = resume
		}
	}, milestone, nil, func(tx *store.Tx, current *store.Task) (bool, error) {
		held, err := holdReviewForLead(tx, current)
		if err != nil {
			return false, err
		}
		// A Lead stop that raced the post-wait rechecks wins: commit the
		// hold as-is instead of applying the stale verdict.
		if waitedForApprovalChecks {
			if held {
				return true, nil
			}
			applyVerdict(current)
		}
		event := map[string]any{
			"decision":    verdict.Decision,
			"candidate":   head,
			"review_base": frozen,
			"round":       round,
			"summary":     summarizeExecutionError(verdict.DecisionBrief),
		}
		if verdict.Decision == review.Wait && state == store.Running {
			event["lead_coordination"] = true
			inputID, _, err := tx.WorkerInputBoundary(current.ID)
			if err != nil {
				return false, err
			}
			input, err := tx.DeliveredLeadInput(current.ID, inputID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, err
			}
			if trustedLeadReply(input) {
				event["human_input_id"] = inputID
			}
		}
		if len(runID) > 0 && runID[0] > 0 {
			event["review_run_id"] = runID[0]
		}
		data, err := json.Marshal(event)
		if err != nil {
			return false, err
		}
		return held, enqueueLeadReviewEvent(tx, *current, repo, ws, store.MailboxReviewOutcome, data)
	})
	if err != nil {
		return err
	}
	// The reviewer's own duration is available through run_id. This marker
	// measures only the final gates and states whether approval was recorded.
	timingFields := []any{"decision", verdict.Decision, "round", round,
		"candidate", head, "base", frozen, "approval_recorded", task.ReviewedSHA == head,
		"ci_evidence_matched", repo.GitMergeQueue == nil && verdict.Decision == review.Approve && latest.ChecksGreen && latest.HeadSHA == head}
	if len(runID) > 0 && runID[0] > 0 {
		timingFields = append(timingFields, "run_id", runID[0])
	}
	logPhaseTiming(task, "reviewer_verdict_gated", started, timingFields...)
	if verdict.Decision == review.Approve && repo.MergePolicy != "manual" &&
		task.State == store.Reviewing {
		return e.afterReview(ctx, task, repo, ws)
	}
	return nil
}

// The space on the blank line distinguishes synthesized prompts from the
// legacy exact match, which can reinsert raw verdict fields.
const reviewPauseSeparator = "\n \n"

func reviewWaitAttention(verdict *review.Verdict, task *store.Task) string {
	return reviewwait.LeadReplyHeading + reviewPauseSeparator + reviewAttentionContent(verdict, task)
}

// enqueueReview is the best-effort legacy replay entry repairing milestones
// for verdicts committed before the verdict transaction existed or whose
// isolated enqueue failed; the store skips queued or claimed markers.
func (e *Engine) enqueueReview(ctx context.Context, task store.Task, runID int64, round int, head string, verdict review.Verdict) {
	if e.Publisher == nil {
		return
	}
	e.enqueueAudit(ctx, "review", func(ctx context.Context) error {
		return e.Publisher.EnqueueReview(ctx, task, runID, round, task.PRNumber, head, verdict)
	})
}

const designTripSummaryLimit = 600

// suppressPrivateComponent reports whether normalized text quotes the
// current task reply or steering verbatim; whole-component suppression keeps
// overlapping quotations from leaving fragments exposed. Both sides use the
// caller's normalization.
func suppressPrivateComponent(normalized string, task *store.Task, normalize func(string) string) bool {
	private := make([]string, 0, len(task.Steering)+1)
	if reply := normalize(task.ReplyText); reply != "" {
		private = append(private, reply)
	}
	for _, entry := range task.Steering {
		if trimmed := normalize(entry); trimmed != "" {
			private = append(private, trimmed)
		}
	}
	for _, entry := range private {
		if strings.Contains(normalized, entry) {
			return true
		}
	}
	return false
}

// Omit a component that quotes private input, so overlapping quotations
// cannot leave fragments exposed through sequential replacement.
func sanitizeVerdictComponent(text string, task *store.Task) string {
	normalized := safeAttentionReport(text)
	if normalized == "" || suppressPrivateComponent(normalized, task, safeAttentionReport) {
		return ""
	}
	return summarizeExecutionError(normalized)
}

// Bounds for the shared review needs_input content (#233), strict with the
// ellipsis included, so the full prompt fits Feishu's 2600-rune main block:
// separate space for the brief and findings keeps room for blocking details.
const (
	reviewBriefLimit    = 800
	reviewFindingLimit  = 400
	reviewFindingsLimit = 1600
	reviewSummaryLimit  = 1800
	reviewAppendixLimit = 1800
	// Shortest useful partial entry kept when the findings budget is full.
	reviewFindingPartialMin = 16
	// Priority bit a brief reference adds; entries at or above it are cited
	// findings and claim the findings budget before anything else.
	reviewCitedPriority = 2
	// Practical reservation floor for one cited finding: its label plus a
	// readable fragment of text even when the findings budget is tight.
	reviewCitedFindingMin = 48
)

// reviewAttentionFallback keeps the needs_input prompt informative when the
// verdict carries no usable detail.
const reviewAttentionFallback = "审查结论未提供可用的明细内容，请回复本轮审查的处理决定。"

const reviewWaitReplyGuide = "请在原讨论中回复处理结果，或补充审查所需的决定或证据。"

var (
	// The Feishu bridge receives these prompts too. Its needs_input handler
	// accepts a reply and rejects these control commands.
	reviewPauseCommand    = regexp.MustCompile(`(?i)(^|[^a-z0-9_/.-])/(?:approve|merge|resume|steer|cancel|resolve[-_]unmerged|retry[-_]merge)($|[^a-z0-9_/-])`)
	embeddedReviewVerdict = regexp.MustCompile(`(?i)\\*"decision\\*"\s*:\s*\\*"(?:wait|approve|changes_required)\\*"`)
	reviewVerdictObject   = regexp.MustCompile(`(?i)\{\s*\\*"(?:decision|baseline|breakerState|scopeAudit|decisionBrief|structuredFindings)\\*"\s*:`)
	reviewJSONArray       = regexp.MustCompile(`^\[\s*(?:[\[{"\]0-9-]|\\+"|true\b|false\b|null\b)`)
)

// A WAIT main section is prose. Match the bridge's JSON shape checks before
// bounding, including truncated and string-encoded JSON.
func malformedReviewProse(text string) bool {
	line, rest, _ := strings.Cut(text, "\n")
	body := text
	if fence := attentionCodeFence.FindStringSubmatch(line); fence != nil {
		if strings.EqualFold(strings.TrimSpace(fence[2]), "json") {
			return true
		}
		body = rest
	}
	body = strings.TrimLeft(body, "\"\\`~ \t\r\n\uFEFF")
	if header, rest, ok := strings.Cut(body, "\n"); ok && strings.EqualFold(strings.TrimSpace(header), "json") {
		body = strings.TrimSpace(rest)
	}
	// Markdown links may have labels that start with a JSON scalar.
	jsonArray := reviewJSONArray.MatchString(body) && !strings.Contains(line, "](")
	return strings.HasPrefix(body, "{") || jsonArray || reviewVerdictObject.MatchString(text) || embeddedReviewVerdict.MatchString(text)
}

// Use the normal attention sanitizer before inspecting text that will be
// displayed. Keep the original verdict for the durable review report.
func reviewWaitBrief(brief, sanitized string) (main, evidence, reason string, commandFiltered bool) {
	normalized := attentionComparison(brief)
	main, evidence = splitReviewAppendix(sanitized)
	switch {
	case normalized == "":
		return "", "", "审查未提供供人工处理的简报。", false
	case sanitized == "":
		return "", "", "审查简报引用了私下提供的内容，已省略。", false
	case malformedReviewProse(main) ||
		strings.HasPrefix(main, "```") || strings.HasPrefix(main, "~~~"):
		return "", evidence, "审查简报格式有误，无法从中确认阻断原因。", false
	case main == "":
		reason = "审查简报只提供了技术证据，缺少供人工处理的说明。"
	default:
		if main, commandFiltered = reviewwait.FilterUnsafeActions(main); commandFiltered {
			if malformedReviewProse(main) {
				return "", evidence, "审查简报格式有误，无法从中确认阻断原因。", false
			}
			reason = "审查简报包含此阶段无法执行的命令，相关内容已省略。"
		} else if utf8.RuneCountInString(main) > reviewBriefLimit {
			reason = "审查简报超出显示长度，部分内容已截断。"
		} else if strings.Contains(main, "[REDACTED]") {
			reason = "审查简报中的敏感信息已隐藏。"
		}
	}
	return main, evidence, reason, commandFiltered
}

// clampMarkdownText bounds sanitized text on rune boundaries, including the ellipsis.
func clampMarkdownText(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return text
}

// attentionNewlines mirrors the bridge's visualReviewNewlines and gives
// actual LF and CRLF the same display form.
func attentionNewlines(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\\r\\n", "\n"), "\\n", "\n")
	return strings.ReplaceAll(text, "\r\n", "\n")
}

func attentionComparison(text string) string {
	return strings.TrimSpace(safeAttentionReport(attentionNewlines(text)))
}

// Match explicit assignments to common credential names, optionally qualified
// by a prefix so whole dotted mapping keys (e.g. auth.token) match. Token
// assignments follow the shared detector's key family.
var reviewConfigAssignKey = regexp.MustCompile(`(?i)\b(?:[\w.-]*[_.-])?(?:password|passwd|secret|(?:api|private|access)[_. -]?key|token)(["']?)[\p{Zs}\t]*([:=])[\p{Zs}\t]*`)

var (
	reviewBacktickRun     = regexp.MustCompile("`+")
	reviewYAMLBlockMarker = regexp.MustCompile(`^[|>]([1-9][+-]?|[+-][1-9]?)?(?:[ \t]+(?:#.*)?)?$`)
)

func reviewAttentionCredentialSpans(text string) []github.CredentialSpan {
	var masked []byte
	markers := make(map[int]struct{})
	var spans []github.CredentialSpan
	keys := reviewConfigAssignKey.FindAllStringSubmatchIndex(text, -1)
	for i, key := range keys {
		start := key[1]
		if start == len(text) || (len(spans) > 0 && key[0] < spans[len(spans)-1].End) {
			continue
		}
		quotedKey := key[2] != key[3]
		if quotedKey && (key[0] == 0 || text[key[0]-1] != text[key[2]]) {
			continue
		}
		// An empty slot immediately followed by another credential key
		// leaves that key and its own value available to the next iteration.
		if start > key[5] && i+1 < len(keys) {
			next := keys[i+1]
			if next[0] == start || (next[0] == start+1 && next[2] != next[3] && text[start] == text[next[2]]) {
				continue
			}
		}

		value := text[start:]
		colonAssignment := text[key[4]] == ':'
		if colonAssignment && (value[0] == '|' || value[0] == '>') {
			keyStart := key[0]
			if quotedKey {
				keyStart--
			}
			if block, ok := reviewConfigYAMLBlock(text, keyStart, start); ok {
				// The shared scanner can mistake even an empty block's marker for a value.
				markers[start] = struct{}{}
				if block.End > block.Start {
					spans = append(spans, block)
					if masked == nil {
						masked = []byte(text)
					}
					// Keep byte offsets and line breaks. Commas prevent body text
					// from becoming a shared credential key, scheme, or plain value.
					for at := block.Start; at < block.End; at++ {
						if masked[at] != '\n' {
							masked[at] = ','
						}
					}
				}
				continue
			}
		}
		// The shared scanner handles token assignments outside YAML blocks.
		if strings.HasSuffix(strings.ToLower(text[key[0]:key[2]]), "token") {
			continue
		}

		end := len(text)
		switch value[0] {
		case '`':
			start, end = reviewConfigBacktickValue(text, start)
		case '"', '\'':
			// Keep the opening quote and mask everything up to the close.
			// Without a close, the remainder could still be multiline data.
			close := failureQuotedEnd(value)
			for value[0] == '\'' && close+1 < len(value) && value[close+1] == '\'' {
				// YAML uses a doubled apostrophe within single quotes.
				close += 1 + failureQuotedEnd(value[close+1:])
			}
			end = start + close
			start++
		default:
			if stop := strings.IndexFunc(value, func(r rune) bool {
				return unicode.IsSpace(r) || r == '`' || (colonAssignment && strings.ContainsRune(",]}", r))
			}); stop >= 0 {
				end = start + stop
			}
		}
		if end > start {
			spans = append(spans, github.CredentialSpan{Start: start, End: end})
		}
	}
	scanText := text
	if masked != nil {
		scanText = string(masked)
	}
	shared := github.CredentialSpans(scanText, false)
	shared = slices.DeleteFunc(shared, func(span github.CredentialSpan) bool {
		_, isMarker := markers[span.Start]
		return isMarker
	})
	return append(shared, spans...)
}

// Match a Markdown code span on the assignment line. A run that closes an
// existing span, such as an empty assignment shown as code, opens no value.
func reviewConfigBacktickValue(text string, at int) (start, end int) {
	lineStart := strings.LastIndexByte(text[:at], '\n') + 1
	line, _, _ := strings.Cut(text[lineStart:], "\n")
	offset := at - lineStart
	var active, opening int
	for _, run := range reviewBacktickRun.FindAllStringIndex(line, -1) {
		width := run[1] - run[0]
		switch {
		case run[0] < offset:
			if active == 0 {
				active = width
			} else if active == width {
				active = 0
			}
		case run[0] == offset:
			if active == width {
				return at, at
			}
			opening = width
			start = lineStart + run[1]
		case width == opening:
			return start, lineStart + run[0]
		case width == active:
			return at, at
		}
	}
	return at, at
}

// A block belongs to a recognized mapping key only while its content meets
// the explicit or inferred indentation. Keep its marker and the whitespace
// before the first and after the last content line.
func reviewConfigYAMLBlock(text string, key, marker int) (github.CredentialSpan, bool) {
	lineStart := strings.LastIndexByte(text[:key], '\n') + 1
	prefix := text[lineStart:key]
	trimmed := strings.Trim(prefix, " ")
	if trimmed != "" && (trimmed != "-" || !strings.HasSuffix(prefix, " ")) {
		return github.CredentialSpan{}, false
	}
	header, rest, _ := strings.Cut(text[marker:], "\n")
	match := reviewYAMLBlockMarker.FindStringSubmatch(header)
	if match == nil {
		return github.CredentialSpan{}, false
	}

	base := len(prefix)
	minIndent := base + 1
	explicit := strings.Trim(match[1], "+-")
	if explicit != "" {
		minIndent = base + int(explicit[0]-'0')
	}

	var span github.CredentialSpan
	for offset := marker + len(header) + 1; rest != ""; {
		line, next, _ := strings.Cut(rest, "\n")
		if content := strings.TrimLeft(line, " "); strings.TrimSpace(content) != "" {
			indent := len(line) - len(content)
			if indent < minIndent {
				break
			}
			if span.End == 0 {
				span.Start = offset + indent
				if explicit == "" {
					minIndent = indent
				}
			}
			span.End = offset + len(line)
		}
		offset += len(line) + 1
		rest = next
	}
	return span, true
}

// Redact with visual line breaks and other controls intact so the redactor
// can recognize cross-line and control-obscured credentials. Callers split
// and bound the full sanitized component.
func sanitizeAttentionComponent(text string, task *store.Task) string {
	text = attentionNewlines(text)
	normalized := strings.TrimSpace(safeAttentionReport(text))
	if normalized == "" || suppressPrivateComponent(normalized, task, attentionComparison) {
		return ""
	}
	spans := reviewAttentionCredentialSpans(text)
	return strings.TrimSpace(safeAttentionReport(github.ApplyCredentialSpans(text, spans)))
}

// The Feishu bridge splits needs_input bodies at this exact headed appendix
// marker (optional B. part) outside code fences.
var (
	attentionAppendixHeading = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(?:B\.[ \t]*)?技术证据附录(?:[ \t]+#+)?[ \t]*$`)
	attentionCodeFence       = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
)

// scanReviewMarkdown locates an appendix heading or the final unclosed fence.
func scanReviewMarkdown(text string) (heading, opener int, fence string) {
	for rest := text; rest != ""; {
		line, next, _ := strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		marker := attentionCodeFence.FindStringSubmatch(line)
		offset := len(text) - len(rest)
		switch {
		case fence != "":
			if marker != nil && strings.HasPrefix(marker[1], fence) && strings.Trim(marker[2], " \t") == "" {
				fence = ""
			}
		case marker != nil:
			// Backtick info strings cannot contain backticks.
			if marker[1][0] == '~' || !strings.ContainsRune(marker[2], '`') {
				fence, opener = marker[1], offset
			}
		case attentionAppendixHeading.MatchString(line):
			return offset, 0, ""
		}
		rest = next
	}
	return -1, opener, fence
}

func splitReviewAppendix(text string) (string, string) {
	heading, _, _ := scanReviewMarkdown(text)
	if heading < 0 {
		return strings.TrimSpace(text), ""
	}
	_, appendix, _ := strings.Cut(text[heading:], "\n")
	return strings.TrimSpace(text[:heading]), strings.TrimSpace(appendix)
}

// boundReviewMarkdown leaves room for a closing fence, so the next section
// remains visible to both Markdown renderers and the bridge's heading scan.
func boundReviewMarkdown(text string, limit int) string {
	text = clampMarkdownText(text, limit)
	_, opener, fence := scanReviewMarkdown(text)
	if fence == "" {
		return text
	}
	closing := "\n" + fence
	room := limit - len(closing)
	openingLine, _, _ := strings.Cut(text[opener:], "\n")
	if room <= utf8.RuneCountInString(text[:opener])+utf8.RuneCountInString(openingLine) {
		return strings.TrimSpace(text[:opener]) + "…"
	}
	return clampMarkdownText(text, room) + closing
}

func reviewAttentionEvidence(brief, summary string) string {
	switch {
	case strings.Contains(brief, summary):
		return boundReviewMarkdown(brief, reviewAppendixLimit)
	case strings.Contains(summary, brief):
		return boundReviewMarkdown(summary, reviewAppendixLimit)
	default:
		budget := reviewAppendixLimit - 2 // blank line between distinct sources
		briefLimit := min(utf8.RuneCountInString(brief), max(budget/2, budget-utf8.RuneCountInString(summary)))
		return boundReviewMarkdown(brief, briefLimit) + "\n\n" + boundReviewMarkdown(summary, budget-briefLimit)
	}
}

// findingEntry is one sanitized Markdown list line with the stable priority
// grouping: brief references take precedence, blockers first within a group.
type findingEntry struct {
	text     string
	priority int
}

var (
	reviewFindingReference = regexp.MustCompile(`\bF[0-9]+\b`)
	reviewFindingLabel     = regexp.MustCompile(`^F[0-9]+\b`)
)

// A leading label identifies the entry. An ID mentioned later in its prose
// may refer to a different finding.
func reviewFindingID(text string) string {
	return reviewFindingLabel.FindString(strings.TrimLeft(text, " \t#*-+_[`("))
}

func reviewFindingsSection(verdict *review.Verdict, task *store.Task, brief string) string {
	refs := make(map[string]bool)
	for _, id := range reviewFindingReference.FindAllString(brief, -1) {
		refs[id] = true
	}

	var entries []findingEntry
	seen := make(map[string]bool)
	usable := func(text string) bool {
		return text != "" && !reviewPauseCommand.MatchString(text) &&
			(verdict.Decision != review.Wait || !malformedReviewProse(text))
	}
	add := func(text, id string, blocking bool) {
		// References take precedence, with blockers first within each group.
		priority := 0
		if refs[id] {
			priority += reviewCitedPriority
		}
		if blocking {
			priority++
		}
		entries = append(entries, findingEntry{text: "- " + clampMarkdownText(text, reviewFindingLimit), priority: priority})
		seen[id] = true
	}

	for _, finding := range verdict.StructuredFindings {
		if text := sanitizeAttentionComponent(finding.Summary, task); usable(text) {
			blocking := finding.Blocking || strings.EqualFold(strings.TrimSpace(finding.Severity), "CRITICAL")
			add(text, reviewFindingID(text), blocking)
		}
	}
	// Keep the full legacy list when structured text is unavailable. Otherwise
	// only supplement referenced IDs that have no usable structured entry.
	hasStructured := len(entries) > 0
	for _, finding := range verdict.Findings {
		text := sanitizeAttentionComponent(finding, task)
		if !usable(text) {
			continue
		}
		id := reviewFindingID(text)
		if !hasStructured || (refs[id] && !seen[id]) {
			add(text, id, false)
		}
	}

	slices.SortStableFunc(entries, func(a, b findingEntry) int {
		return b.priority - a.priority
	})
	return boundFindingsList(entries, reviewFindingsLimit)
}

// boundFindingsList reserves space for every cited finding before dividing
// the remaining runes among them. Stable priority puts cited blockers first
// if there is too little room for the minimum reservations.
func boundFindingsList(entries []findingEntry, limit int) string {
	var lengths, sizes []int
	// Charge one separator per line and give the first one back.
	available := limit + 1
	for _, entry := range entries {
		if entry.priority < reviewCitedPriority {
			break
		}
		full := utf8.RuneCountInString(entry.text)
		size := min(full, reviewCitedFindingMin)
		lengths, sizes = append(lengths, full), append(sizes, size)
		available -= size + 1
	}

	cited := len(sizes)
	kept, omission := cited, ""
	if available < 0 {
		for kept > 0 {
			kept--
			available += sizes[kept] + 1
			omission = fmt.Sprintf("…（另有 %d 条引用发现因篇幅省略）", cited-kept)
			if cost := utf8.RuneCountInString(omission) + 1; cost <= available {
				available -= cost
				break
			}
		}
		if kept == 0 {
			return clampMarkdownText(omission, limit)
		}
	}

	// Give each truncated citation one rune at a time. Short entries stay
	// complete and their unused share is available to the longer entries.
	for available > 0 {
		before := available
		for i := range kept {
			if sizes[i] < lengths[i] {
				sizes[i]++
				available--
				if available == 0 {
					break
				}
			}
		}
		if before == available {
			break
		}
	}

	lines := make([]string, 0, len(entries))
	for i := range kept {
		lines = append(lines, boundReviewMarkdown(entries[i].text, sizes[i]))
	}
	if omission != "" {
		return strings.Join(append(lines, omission), "\n")
	}

	// Fill any remaining space in the existing order for uncited findings.
	for _, entry := range entries[cited:] {
		full := utf8.RuneCountInString(entry.text)
		size := min(full, available-1)
		if size < full && size < reviewFindingPartialMin {
			if available >= 2 {
				lines = append(lines, "…")
			}
			break
		}
		lines = append(lines, boundReviewMarkdown(entry.text, size))
		available -= size + 1
		if size < full {
			break
		}
	}
	return strings.Join(lines, "\n")
}

// reviewAttentionContent builds a bounded core for both review pauses, then
// appends permitted evidence under the bridge's collapsible appendix heading.
func reviewAttentionContent(verdict *review.Verdict, task *store.Task) string {
	brief := sanitizeAttentionComponent(verdict.DecisionBrief, task)
	var mainBrief, briefEvidence, reason string
	var briefCommandFiltered bool
	if verdict.Decision == review.Wait {
		mainBrief, briefEvidence, reason, briefCommandFiltered = reviewWaitBrief(verdict.DecisionBrief, brief)
	} else {
		mainBrief, briefEvidence = splitReviewAppendix(brief)
		if reviewPauseCommand.MatchString(mainBrief) {
			mainBrief = ""
		}
	}
	summary := sanitizeAttentionComponent(verdict.Summary, task)
	mainSummary, summaryEvidence := splitReviewAppendix(summary)
	if verdict.Decision == review.Wait {
		if malformedReviewProse(mainSummary) {
			mainSummary = ""
		} else {
			mainSummary, _ = reviewwait.FilterUnsafeActions(mainSummary)
			if malformedReviewProse(mainSummary) {
				mainSummary = ""
			}
		}
	} else if reviewPauseCommand.MatchString(mainSummary) {
		mainSummary = ""
	}
	unsafeEvidence := reviewPauseCommand.MatchString
	if verdict.Decision == review.Wait {
		unsafeEvidence = reviewwait.HasUnsafeAction
	}
	if unsafeEvidence(briefEvidence) || (verdict.Decision == review.Wait && embeddedReviewVerdict.MatchString(briefEvidence)) {
		briefEvidence = ""
	}
	if unsafeEvidence(summaryEvidence) || (verdict.Decision == review.Wait && embeddedReviewVerdict.MatchString(summaryEvidence)) {
		summaryEvidence = ""
	}

	findings := reviewFindingsSection(verdict, task, mainBrief)
	var sections []string
	var summaryUsed bool
	if verdict.Decision == review.Wait {
		limit := reviewBriefLimit
		if mainBrief == "" && findings == "" {
			limit = reviewSummaryLimit
		}
		visible := func(text string) string { return boundReviewMarkdown(text, limit) }
		var main string
		main, summaryUsed = reviewwait.Compose(mainBrief, mainSummary, briefCommandFiltered, boundReviewMarkdown, visible)
		if main != "" {
			sections = append(sections, visible(main))
		}
	} else if mainBrief != "" {
		sections = append(sections, boundReviewMarkdown(mainBrief, reviewBriefLimit))
	} else if mainSummary != "" && findings == "" {
		sections = append(sections, boundReviewMarkdown(mainSummary, reviewSummaryLimit))
	}
	if findings != "" {
		sections = append(sections, findings)
	}
	if len(sections) == 0 && reason == "" {
		sections = append(sections, reviewAttentionFallback)
	}
	if reason != "" {
		sections = append(sections, reason+" "+reviewWaitReplyGuide)
	}
	core := strings.Join(sections, "\n\n")
	if verdict.Decision == review.Wait && mainBrief != "" && !briefCommandFiltered && !summaryUsed &&
		briefEvidence == "" && summaryEvidence == "" &&
		mainSummary == summary && !strings.Contains(mainBrief, summary) && !strings.Contains(core, summary) {
		summaryEvidence = summary
	}
	if evidence := reviewAttentionEvidence(briefEvidence, summaryEvidence); evidence != "" {
		return core + "\n\n## B. 技术证据附录\n\n" + evidence
	}
	return core
}

func designTripDigest(verdict *review.Verdict, task *store.Task) string {
	if s := sanitizeVerdictComponent(verdict.DecisionBrief, task); s != "" {
		return s
	}
	entries := make([]string, 0, len(verdict.Findings)+len(verdict.StructuredFindings))
	entries = append(entries, verdict.Findings...)
	for _, finding := range verdict.StructuredFindings {
		entries = append(entries, finding.Summary)
	}
	lines := make([]string, 0, 3)
	for _, entry := range entries {
		if len(lines) == 3 {
			break
		}
		if s := sanitizeVerdictComponent(entry, task); s != "" {
			lines = append(lines, "- "+s)
		}
	}
	if len(lines) > 0 {
		return strings.Join(lines, "\n")
	}
	if s := sanitizeVerdictComponent(verdict.Summary, task); s != "" {
		return s
	}
	return "审查说明包含人工内容或敏感信息，已整体省略。"
}

func designTripPrompt(trips int, verdict *review.Verdict, task *store.Task) string {
	digest := designTripDigest(verdict, task)
	if runes := []rune(digest); len(runes) > designTripSummaryLimit {
		digest = string(runes[:designTripSummaryLimit]) + "…"
	}
	return fmt.Sprintf("连续 %d 轮独立审查判定设计熔断（CHANGES_REQUIRED + DESIGN_TRIPPED），"+
		"已按配置提前暂停，等待人工决定。\n\n审查结论：\n%s\n\n"+
		"请回复设计修复方向或范围调整决定；回复后任务将回到开发阶段按答复继续。",
		trips, safeAttentionReport(digest))
}

func (e *Engine) runReviewer(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	head string, record store.Run, prompt string) (verdict *review.Verdict, raw string, runID int64, err error) {
	scratch, err := e.Worktrees.PrepareReview(ctx, ws, head)
	if err != nil {
		return nil, "", 0, err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, e.Worktrees.CleanupReview(cleanupCtx, ws, scratch))
	}()
	if err := e.setupWorktree(ctx, task, repo, scratch); err != nil || task.State != store.Reviewing {
		return nil, "", 0, err
	}
	err = e.runAgent(ctx, task, record, AgentRequest{
		Role: repo.Roles.Reviewer, WorkDir: scratch.Dir, ReadOnly: false, Prompt: prompt,
		SessionDir:         reviewerSessionDir(e.LogRoot, task.ID),
		claudeOutputSchema: reviewerOutputSchema(repo.Roles.Reviewer.Backend),
	}, func(result Result, run *store.Run) error {
		parsed, err := review.Parse(result.Text)
		if err != nil {
			return err
		}
		local, err := e.Worktrees.Head(ctx, scratch)
		if err != nil {
			return err
		}
		if parsed.Baseline != head || local != head {
			return fmt.Errorf("review verdict does not match the frozen candidate HEAD")
		}
		verdict, raw = parsed, result.Text
		runID = run.ID
		run.Summary = safeAttentionReport(parsed.Summary)
		return nil
	})
	return verdict, raw, runID, err
}

func (e *Engine) afterReview(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace) error {
	// A pending natural lead reply routes the task back to Running before the
	// final approval transition (#350); the refreshed pointer reflects it.
	routed, err := e.routeLeadReplyBeforeReview(ctx, task)
	if err != nil {
		return err
	}
	if routed {
		return nil
	}
	if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, task.ReviewedBaseSHA); err != nil {
		if errors.Is(err, baseDriftHandled) {
			return nil
		}
		return err
	}
	if repo.MergePolicy == "manual" {
		// The detached resume already proved this exact approved outcome.
		// Persisting that verdict required green CI for its frozen candidate.
		// Re-check the issue contract gate (#350) before releasing the merge
		// attention: the live issue may have drifted while approval waited.
		proceed, err := e.validateReviewBeforeMergeApproval(ctx, task, repo, nil)
		if err != nil || !proceed {
			return err
		}
		if task.ReviewedIssueDigest != "" {
			// Bound approval can read both the live Issue and PR evidence.
			if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, task.ReviewedBaseSHA); err != nil {
				if errors.Is(err, baseDriftHandled) {
					return nil
				}
				return err
			}
		}
		return e.readyForApproval(ctx, task, func(t *store.Task) { t.CIRepairRounds = 0 }, nil)
	}
	pr, err := e.readReviewPR(ctx, task, repo, task.ReviewedSHA)
	if err != nil {
		return err
	}
	return e.finishApprovedReview(ctx, task, repo, ws, pr)
}

// finishApprovedReview runs the remaining approval gates after the verdict
// is durable. The approved verdict (ReviewedSHA/ReviewReport) allows a stage
// drain to yield here without re-running the reviewer.
func (e *Engine) finishApprovedReview(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, pr merge.PullRequest,
) error {
	// A pending natural lead reply routes the task back to Running before the
	// final approval transition (#350); the refreshed pointer reflects it.
	routed, err := e.routeLeadReplyBeforeReview(ctx, task)
	if err != nil {
		return err
	}
	if routed {
		return nil
	}
	if repo.GitMergeQueue != nil {
		// The queue's combined CheckCommand replaces the hosted-CI baseline
		// gate: never withhold the approved candidate on a hosted PR still
		// waiting for a latest-base revision.
		if repo.MergePolicy == "manual" {
			// The repair count stays until the queue lands: an approval wait
			// never resets accumulated repair budget.
			return e.readyForApproval(ctx, task, nil, nil)
		}
		return e.commitTaskTx(ctx, task, store.Merging, "", "", nil, nil, nil, nil, holdReviewForLead)
	}
	if _, err := e.waitForCheckSnapshotWith(ctx, task, repo, ws, pr, task.ReviewedSHA, task.ReviewedBaseSHA, true,
		func(readCtx context.Context) error {
			return e.gateFrozenBase(ctx, ctx, task, repo, ws, task.ReviewedBaseSHA)
		}, ciWaitOptions{
			stage: store.Reviewing, head: task.ReviewedSHA, baseBranch: repo.BaseBranch,
			prDigest: prDigest(pr.Title, pr.Body), issueDigest: task.ReviewedIssueDigest,
		}); err != nil {
		switch {
		case errors.Is(err, baseDriftHandled), errors.Is(err, errReviewSuperseded),
			errors.Is(err, errCIWaitParked), errors.Is(err, errCIWaitEscalated),
			errors.Is(err, errCIWaitSuperseded):
			return nil
		case errors.Is(err, errDrainYield):
			return e.parkAndStop(ctx, task)
		}
		return err
	}
	if err := e.resetCIRepair(ctx, task); err != nil {
		return err
	}
	if repo.MergePolicy == "manual" {
		return e.readyForApproval(ctx, task, nil, nil)
	}
	return e.commitTaskTx(ctx, task, store.Merging, "", "", nil, nil, nil, nil, holdReviewForLead)
}

// waitForChecks waits for green and resets the CI repair budget.
func (e *Engine) waitForChecks(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	pr merge.PullRequest, head, base string, yieldOnDrain bool) (merge.PullRequest, error) {
	return e.waitForChecksWithGreenGate(ctx, task, repo, ws, pr, head, base, yieldOnDrain, nil)
}

func (e *Engine) waitForChecksWithGreenGate(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	pr merge.PullRequest, head, base string, yieldOnDrain bool,
	greenGate func(context.Context) error) (merge.PullRequest, error) {
	checked, err := e.waitForCheckSnapshot(ctx, task, repo, ws, pr, head, base, yieldOnDrain, greenGate)
	if err != nil {
		return merge.PullRequest{}, err
	}
	if err := e.resetCIRepair(ctx, task); err != nil {
		return merge.PullRequest{}, err
	}
	return checked, nil
}

// ciWaitOptions carries the frozen binding and optional validated-but-
// unapplied reviewer verdict into one hosted-CI wait.
type ciWaitOptions struct {
	stage       string
	head        string
	baseBranch  string
	prDigest    string
	issueDigest string
	deferred    *store.DeferredReview
}

// waitForCheckSnapshot gates the converged snapshot before returning green.
// Callers own the budget reset and can include it in the verdict transaction.
func (e *Engine) waitForCheckSnapshot(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	pr merge.PullRequest, head, base string, yieldOnDrain bool,
	greenGate func(context.Context) error,
) (merge.PullRequest, error) {
	return e.waitForCheckSnapshotWith(ctx, task, repo, ws, pr, head, base, yieldOnDrain, greenGate, ciWaitOptions{})
}

func (e *Engine) waitForCheckSnapshotWith(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	pr merge.PullRequest, head, base string, yieldOnDrain bool,
	greenGate func(context.Context) error, opts ciWaitOptions,
) (merge.PullRequest, error) {
	interval, limit := e.CIPollInterval, e.CIWaitLimit
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if limit <= 0 {
		limit = 15 * time.Minute
	}
	stage := opts.stage
	if stage == "" {
		stage = task.State
	}
	baseBranch := opts.baseBranch
	if baseBranch == "" {
		baseBranch = repo.BaseBranch
	}
	allowPark := e.Store != nil && task.ID != "" && repo.GitMergeQueue == nil &&
		task.PendingEffect == "" && (stage == store.Reviewing || stage == store.Merging) && task.State == stage
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	initiallyPending := !pr.ChecksGreen && pr.ChecksPending
	started := e.ciNow()
	observed := task.Revision
	var prior *store.CIWait
	var tracker *ciWaitTracker
	if allowPark && initiallyPending {
		prior = e.ciWaitPriorForBase(task, stage, head, base, baseBranch, opts.prDigest, opts.issueDigest)
		tracker = e.newCIWaitTracker(ctx, prior, started, pr)
	}
	parkOnWindowExpiry := func() error {
		if tracker == nil {
			// No confirmed pending observation this episode: a window expiry
			// here is an ordinary read failure, not a hosted-CI wait.
			return fmt.Errorf("required GitHub checks still pending: %w", waitCtx.Err())
		}
		// Local expiry parks WITHOUT escalating: bounds are evaluated only
		// on a fresh, matching, confirmed pending read. parkCIWait bounds
		// the next due poll by the earliest active deadline, so a reached
		// bound rechecks (green/failure/drift first) and escalates then.
		now := e.ciNow()
		return e.parkCIWait(ctx, task, stage, tracker, head, baseBranch, opts.prDigest, opts.issueDigest, opts.deferred, now)
	}
	// A pending wait can outlive the reviewing admission or a Lead reply.
	// The durable local reads are bounded by the task context, never the CI
	// poll window: a window expiry mid-read must park, not read-fault.
	checkTask := func() error {
		if !initiallyPending || e.Store == nil {
			return nil
		}
		current, err := e.Store.Task(ctx, task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) {
			*task = current
			return errReviewSuperseded
		}
		if current.Revision != observed {
			observed = current.Revision
			routed, err := e.routeLeadReplyBeforeReview(ctx, task)
			if err != nil {
				return err
			}
			if routed {
				return errReviewSuperseded
			}
		}
		return nil
	}
	polled := false
	for {
		if waitCtx.Err() != nil && ctx.Err() == nil && polled {
			return merge.PullRequest{}, parkOnWindowExpiry()
		}
		if err := checkTask(); err != nil {
			return merge.PullRequest{}, err
		}
		// Evaluate eligibility signals from the recorded open PR before
		// converging its head so a stale head cannot hide drift or Draft.
		if matchesTaskPRBranches(task, repo, pr) && pr.State == "open" {
			if err := e.gateReviewCIState(waitCtx, ctx, task, repo, ws, pr, base,
				greenGate == nil && polled && pr.HeadSHA == head); err != nil {
				return merge.PullRequest{}, err
			}
		}
		observedHead := pr.HeadSHA
		var err error
		pr, err = e.convergeOpenPR(waitCtx, task, repo, pr, head, false, e.GitHub.GetPR)
		if err != nil {
			if ctx.Err() != nil {
				return merge.PullRequest{}, ctx.Err()
			}
			// The window may expire before the first poll completes under
			// load: its deadline on a pending read is a window expiry, not a
			// read fault (parent live, deadline ours, no process exit).
			if pollWindowExpired(waitCtx, ctx, err) {
				return merge.PullRequest{}, parkOnWindowExpiry()
			}
			return merge.PullRequest{}, err
		}
		if observedHead != pr.HeadSHA {
			if err := checkTask(); err != nil {
				return merge.PullRequest{}, err
			}
			if err := e.gateReviewCIState(waitCtx, ctx, task, repo, ws, pr, base, greenGate == nil); err != nil {
				return merge.PullRequest{}, err
			}
		}
		if pr.ChecksGreen {
			if initiallyPending {
				logPhaseTiming(task, "ci_wait_green", started,
					"candidate", head, "base", base, "ci_head_matched", pr.HeadSHA == head)
			}
			if greenGate != nil {
				if err := greenGate(waitCtx); err != nil {
					if ctx.Err() != nil {
						return merge.PullRequest{}, ctx.Err()
					}
					if pollWindowExpired(waitCtx, ctx, err) {
						return merge.PullRequest{}, parkOnWindowExpiry()
					}
					return merge.PullRequest{}, err
				}
			}
			// The wait record itself is consumed by the verdict transaction
			// (or cleared with the failure handoff); clearing it here would
			// destroy a deferred validated approval before it is applied.
			return pr, nil
		}
		if !pr.ChecksPending {
			return merge.PullRequest{}, &ciFailure{workspace: ws, prNumber: pr.Number,
				head: github.SummarizeDiagnostic(pr.HeadSHA), summary: failingCheckSummary(pr)}
		}
		if tracker != nil {
			now := e.ciNow()
			tracker.observe(pr, now)
			// A bound is checked only after the fresh pending snapshot
			// passed the existing green/failure/identity gates above.
			if err := e.checkCIWaitBound(ctx, task, stage, tracker, head, baseBranch, opts.prDigest,
				opts.issueDigest, opts.deferred, now); err != nil {
				return merge.PullRequest{}, err
			}
		}
		// Only an opt-in boundary may yield to a stage drain; the caller
		// enables it where the review state is durable, preserving it so the
		// next dispatch continues from the same frozen baseline.
		if yieldOnDrain && e.drainStage(ctx) {
			return merge.PullRequest{}, errDrainYield
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return merge.PullRequest{}, ctx.Err()
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return merge.PullRequest{}, ctx.Err()
			}
			return merge.PullRequest{}, parkOnWindowExpiry()
		case <-timer.C:
		}
		polled = true
		pr, err = e.GitHub.GetPR(waitCtx, repo, task.PRNumber)
		if err != nil {
			if ctx.Err() != nil {
				return merge.PullRequest{}, ctx.Err()
			}
			if pollWindowExpired(waitCtx, ctx, err) {
				return merge.PullRequest{}, parkOnWindowExpiry()
			}
			return merge.PullRequest{}, boundedPhaseCause(fmt.Errorf("poll required checks for PR #%d: %w", task.PRNumber, err))
		}
	}
}

func (e *Engine) gateReviewCIState(readCtx, ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, pr merge.PullRequest, base string, verifyGreen bool,
) error {
	if !pr.IsDraft && base != "" &&
		(pr.BaseSHA != base || pr.Conflicting || pr.MergeStatus == "BEHIND" || (verifyGreen && pr.ChecksGreen)) {
		// The frozen-base fetch is real Git I/O: bound by the task context,
		// never the hosted-CI poll window, like the other green gates.
		if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, base); err != nil {
			return err
		}
		if pr.BaseSHA != base && !pr.Conflicting {
			return reviewBaseMismatch(pr, base)
		}
	}
	if pr.IsDraft || pr.Conflicting {
		return fmt.Errorf("the PR is no longer eligible for review or merge")
	}
	return nil
}

// reviewBaseMismatchError carries the base-only wording for a stale review
// base: the wrapped merge.ErrStaleReview text claims a HEAD mismatch, so the
// classification stays errors.Is-compatible while the message names the
// expected and actual base SHAs.
type reviewBaseMismatchError struct {
	number        int
	expected, got string
}

func (e reviewBaseMismatchError) Error() string {
	return fmt.Sprintf("review base moved: PR #%d base SHA expected %s, got %s", e.number, e.expected, e.got)
}

func (e reviewBaseMismatchError) Unwrap() error { return merge.ErrStaleReview }

func reviewBaseMismatch(pr merge.PullRequest, expected string) error {
	return reviewBaseMismatchError{number: pr.Number,
		expected: snapshotSHA(expected), got: snapshotSHA(pr.BaseSHA)}
}
