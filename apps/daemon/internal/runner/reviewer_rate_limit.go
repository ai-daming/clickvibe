package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// A settled provider turn for the detached independent Reviewer carries a
// trusted terminal error (issue #516). When the driver's structural retry
// hint names a recoverable temporary model failure, the engine does not
// create the ordinary human takeover immediately: it atomically finishes the
// old run, parks the task in queued with resume_state=reviewing on the same
// durable external-wait substrate as every other parked failure (issue
// #454), and lets the due admission re-enter the ordinary review entry.
// Exhaustion upgrades once to a review-retry takeover attention that names
// the attempted retries. Fresh and reattached failures share this one
// owner-guarded settle path.
//
// The retry budget lives on the task's wait episode, separate from review
// rounds and CI repair rounds: it survives restarts and admissions exactly
// like the episode itself. The structural interface is read through
// errors.As past the typed terminalTurnError wrapper, so provider error
// chains embed the method on the error, not the wrapper; a zero hint
// carries no provider schedule.

// reviewerRateLimitCauseKey is the wait-episode cause key that identifies
// the review model-wait episode and carries its durable budget.
const reviewerRateLimitCauseKey = "reviewer_rate_limit"

// reviewTaskBaseBranch names the branch a review takeover binding must
// pin: the task's effective target, or its declared fallback.
func reviewTaskBaseBranch(task store.Task) string {
	if task.EffectiveBaseBranch != "" {
		return task.EffectiveBaseBranch
	}
	return task.BaseBranch
}

// settleOrTakeover is the single shared settle point for a terminal
// reviewer turn. handled=false keeps the caller's existing handling
// unchanged: the cause carried no trusted retry hint, the context was
// cancelled mid-settle, or a guard found the task already moved.
func (e *Engine) settleOrTakeover(ctx context.Context, task *store.Task,
	run store.Run, binding reviewContinuation, ws, scratch Workspace,
	session *reviewerSession, writer *runlog.Writer, cause error,
) (bool, error) {
	if retryNotBefore(cause).IsZero() {
		return false, nil
	}
	return e.settleReviewerRetry(ctx, task, run, binding, ws, scratch, session, writer, cause)
}

// settleReviewerRetry closes the verified session, atomically finishes the
// old run and parks the reviewing task on the external-wait substrate. The
// final store write is owner-guarded (revision and execution generation on
// the fresh row), so a concurrent claim, cancel or human takeover makes
// the park a benign conflict that leaves the durable state the owner wrote.
func (e *Engine) settleReviewerRetry(ctx context.Context, task *store.Task,
	run store.Run, binding reviewContinuation, ws, scratch Workspace,
	session *reviewerSession, writer *runlog.Writer, cause error,
) (bool, error) {
	if hotDetach(ctx, nil) || ctx.Err() != nil {
		return false, nil
	}
	if writer == nil || task.State != store.Reviewing || task.PendingEffect != "" {
		return false, nil
	}
	now := time.Now().UTC()
	// The authoritative budget: the wait episode on the live row. A fresh
	// failure starts a new episode; a repeat failure continues it.
	current, err := e.Store.Task(ctx, task.ID)
	if err != nil {
		return true, err
	}
	attempts, firstFailed := 0, now
	if episode := current.WaitEpisode; episode != nil && episode.CauseKey == reviewerRateLimitCauseKey {
		attempts, firstFailed = episode.Attempts, episode.FirstFailedAt
	}
	schedule := hitl.ReviewerWaitSchedule()
	waitUntil, exhausted := hitl.ReviewWaitUntil(now, retryNotBefore(cause), firstFailed, attempts, schedule)
	if exhausted {
		return true, e.upgradeReviewerRetry(ctx, task, current, run, binding, ws, scratch, session, writer, cause)
	}
	// A settled provider turn can leave an idle driver behind. Closing the
	// verified session must succeed before any state write publishes the
	// park: a failed close keeps the old handling (takeover) unchanged.
	if err := closeVerifiedReviewer(ctx, session); err != nil {
		return false, fmt.Errorf("reviewing: confirm Reviewer close before the model wait: %s", summarizeExecutionError(err.Error()))
	}
	reason := hitl.ReviewWaitReason(cause, waitUntil, attempts+1)
	park := store.ExternalWaitParkReview{
		ReviewBinding: store.ReviewBinding{PRNumber: binding.PRNumber, CandidateSHA: binding.CandidateHEAD,
			BaseSHA: binding.FrozenBase, BaseBranch: reviewTaskBaseBranch(current), IssueDigest: binding.IssueDigest},
		RunID: run.ID, Reason: reason,
		FailedAt: firstFailed, NextAttempt: waitUntil,
	}
	if err := writer.Trace(ctx, runlog.Entry{TS: now, Type: "reviewer_retry_wait",
		Detail: fmt.Sprintf("temporary model limit; attempt %d resumes at %s; total retry deadline %s",
			attempts+1, waitUntil.UTC().Format(time.RFC3339),
			firstFailed.Add(schedule.Total).UTC().Format(time.RFC3339))}); err != nil {
		return true, err
	}
	if err := writer.Close(); err != nil {
		return true, err
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	run.Status, run.Summary = "failed", safeAttentionReport(summarizeExecutionError(cause.Error()))
	err = e.Store.Change(fctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Reviewing || current.PendingEffect != "" ||
			current.PRNumber != binding.PRNumber || current.Branch != task.Branch ||
			current.ReviewRounds != task.ReviewRounds ||
			current.ExecutionGeneration != task.ExecutionGeneration {
			return store.ErrConflict
		}
		if err := tx.FinishRun(run); err != nil {
			return err
		}
		if runs, err := tx.ActiveRuns(task.ID); err != nil || len(runs) != 0 {
			return errors.Join(store.ErrConflict, err)
		}
		episodeAttempts, episodeFirst := 0, park.FailedAt
		if episode := current.WaitEpisode; episode != nil && episode.CauseKey == reviewerRateLimitCauseKey {
			episodeAttempts, episodeFirst = episode.Attempts, episode.FirstFailedAt
		}
		if episodeAttempts != attempts || !episodeFirst.Equal(firstFailed) {
			return store.ErrConflict
		}
		parked, err := tx.ParkExternalWaitReview(current, park, attempts)
		if err != nil {
			return err
		}
		current = parked
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			// The row moved — cancelled, taken over or re-claimed while the
			// settled turn wound down. The durable state the owner wrote
			// wins; the typed conflict breaks the caller's phase loop the
			// same way the ordinary takeover conflict does.
			return true, fmt.Errorf("%s: %w", park.Reason, store.ErrConflict)
		}
		return true, err
	}
	*task = current
	if err := e.cleanupDetachedReview(fctx, ws, scratch); err != nil {
		slog.Warn("reviewing: model wait scratch cleanup", "cause", summarizeExecutionError(err.Error()))
	} else if err := os.Remove(continuationPath(run)); err != nil && !os.IsNotExist(err) {
		slog.Warn("reviewing: model wait continuation cleanup", "cause", summarizeExecutionError(err.Error()))
	}
	return true, nil
}

// upgradeReviewerRetry parks the task for the ordinary human takeover once,
// after the bounded wait budget is exhausted. The attention records the
// attempted retry count and the redacted last cause, the wait episode is
// completed so the budget never restarts, and the ordinary takeover
// teardown applies.
func (e *Engine) upgradeReviewerRetry(ctx context.Context, task *store.Task,
	current store.Task, run store.Run, binding reviewContinuation, ws, scratch Workspace,
	session *reviewerSession, writer *runlog.Writer, cause error,
) error {
	if err := closeVerifiedReviewer(ctx, session); err != nil {
		return fmt.Errorf("reviewing: confirm Reviewer close: %s", summarizeExecutionError(err.Error()))
	}
	detail := store.ReviewRetryTakeover{
		ReviewBinding: store.ReviewBinding{PRNumber: binding.PRNumber, CandidateSHA: binding.CandidateHEAD,
			BaseSHA: binding.FrozenBase, BaseBranch: reviewTaskBaseBranch(current), IssueDigest: binding.IssueDigest},
		RunID: run.ID, Attempts: current.WaitEpisode.RetryAttempts(),
		Reason:       store.ReviewRetryExhaustedReason(github.SummarizeDiagnostic(cause.Error()), current.WaitEpisode.RetryAttempts()),
		Requirements: binding.Requirements,
	}
	if err := writer.Trace(ctx, runlog.Entry{TS: time.Now(), Type: "reviewer_retry_exhausted",
		Detail: detail.Reason}); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	run.Status, run.Summary = "failed", detail.Reason
	e.Store.HoldTask(task.ID, detail.Reason)
	defer e.Store.ReleaseTaskHold(task.ID)
	err := e.Store.Change(fctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Reviewing || current.PendingEffect != "" ||
			current.PRNumber != binding.PRNumber || current.Branch != task.Branch ||
			current.ReviewRounds != task.ReviewRounds ||
			current.ExecutionGeneration != task.ExecutionGeneration {
			return store.ErrConflict
		}
		if err := tx.FinishRun(run); err != nil {
			return err
		}
		if runs, err := tx.ActiveRuns(task.ID); err != nil || len(runs) != 0 {
			return errors.Join(store.ErrConflict, err)
		}
		current.State, current.ResumeState = store.NeedsInput, store.Reviewing
		current.ReviewedSHA, current.ApprovedSHA, current.ReviewedIssueDigest = "", "", ""
		current.ReviewedBaseSHA = binding.FrozenBase
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if err := tx.CompleteReviewRetryEpisode(current, detail.Attempts); err != nil {
			return err
		}
		return tx.NewReviewRetryTakeover(current, detail)
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%s: %w", detail.Reason, store.ErrConflict)
		}
		return err
	}
	*task = current
	if err := e.cleanupDetachedReview(fctx, ws, scratch); err != nil {
		slog.Warn("reviewing: retry exhaustion scratch cleanup", "cause", summarizeExecutionError(err.Error()))
	} else if err := os.Remove(continuationPath(run)); err != nil && !os.IsNotExist(err) {
		slog.Warn("reviewing: retry exhaustion continuation cleanup", "cause", summarizeExecutionError(err.Error()))
	}
	return nil
}

// retryNotBefore reads the trusted provider retry hint through the typed
// terminal wrapper: the structural method lives on the error chain, not on
// the wrapper itself, so errors.As is the only read path and a missing
// method yields the zero time.
func retryNotBefore(cause error) time.Time {
	var terminal terminalTurnError
	if !errors.As(cause, &terminal) {
		return time.Time{}
	}
	var hint interface{ ReviewerRetryNotBefore() time.Time }
	if !errors.As(cause, &hint) {
		return time.Time{}
	}
	return hint.ReviewerRetryNotBefore()
}
