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
// trusted terminal error (issue #516). When the driver's structural typed
// limit is present on the terminal error chain — read through errors.As
// past the typed terminalTurnError wrapper, regardless of whether the
// provider supplied a schedule — the engine does not create the ordinary
// human takeover immediately: it atomically finishes the old run, parks
// the task in queued with resume_state=reviewing on the same durable
// external-wait substrate as every other parked failure (issue #454), and
// lets the due admission re-enter the ordinary review entry. Exhaustion
// upgrades once to the ordinary review_takeover attention with a bounded
// reason naming the attempted retries. Fresh and reattached failures share
// this one owner-guarded settle path.
//
// The retry budget is the wait episode's dedicated model bookkeeping
// (store.WaitEpisode.ModelRetryAttempts/ModelFirstFailedAt), separate from
// review rounds, CI repair rounds and the generic park attempt counter: a
// generic park — including an unrelated GitHub wait between two model
// failures — preserves it, so the model budget survives restarts,
// admissions and intervening waits. A zero ReviewerRetryNotBefore means
// the provider supplied no schedule; the bounded backoff alone applies.

// reviewerRateLimitCauseKey is the wait-episode cause key of a park taken
// by this settle path. The budget itself lives in the Model bookkeeping,
// which survives cause-key changes from intervening generic parks.
const reviewerRateLimitCauseKey = "reviewer_rate_limit"

// reviewTaskBaseBranch names the branch a review takeover binding must
// pin: the task's effective target, or its declared fallback — the same
// resolution the ordinary takeover path applies.
func reviewTaskBaseBranch(task store.Task) string {
	if task.EffectiveBaseBranch != "" {
		return task.EffectiveBaseBranch
	}
	return task.BaseBranch
}

// reviewerRetryTypedLimit reads the trusted typed presence of the
// temporary-model-failure classification through the typed terminal
// wrapper. The structural method lives on the error chain, not on the
// wrapper itself; ok is true whenever the driver classified the terminal
// turn as a retryable model limit, whether or not it carried a schedule.
func reviewerRetryTypedLimit(cause error) (interface{ ReviewerRetryNotBefore() time.Time }, bool) {
	var terminal terminalTurnError
	if !errors.As(cause, &terminal) {
		return nil, false
	}
	var hint interface{ ReviewerRetryNotBefore() time.Time }
	if !errors.As(cause, &hint) {
		return nil, false
	}
	return hint, true
}

// settleOrTakeover is the single shared settle point for a terminal
// reviewer turn. handled=false keeps the caller's existing handling
// unchanged: the cause carried no typed model limit, the context was
// cancelled mid-settle, or a guard found the task already moved.
func (e *Engine) settleOrTakeover(ctx context.Context, task *store.Task,
	run store.Run, binding reviewContinuation, ws, scratch Workspace,
	session *reviewerSession, writer *runlog.Writer, cause error,
) (bool, error) {
	if _, ok := reviewerRetryTypedLimit(cause); !ok {
		return false, nil
	}
	return e.settleReviewerRetry(ctx, task, run, binding, ws, scratch, session, writer, cause)
}

// settleReviewerRetry closes the verified session, atomically finishes the
// old run and parks the reviewing task on the external-wait substrate. The
// final store write is owner-guarded (revision and execution generation on
// the fresh row), so a concurrent claim, cancel or human takeover turns
// the park into a typed conflict that breaks the caller's phase loop the
// same way the ordinary takeover conflict does. Admission stays held from
// the committed park until the old scratch and sidecar cleanup verified,
// so an immediately due or manually advanced wait cannot start a fresh
// review while the old resources are being removed.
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
	hint, _ := reviewerRetryTypedLimit(cause)
	now := time.Now().UTC()
	// The authoritative budget: the episode's dedicated model bookkeeping
	// on the live row, preserved across intervening generic parks. A fresh
	// failure starts it; a repeat failure continues it.
	current, err := e.Store.Task(ctx, task.ID)
	if err != nil {
		return true, err
	}
	attempts, firstFailed := 0, now
	if episode := current.WaitEpisode; episode != nil && episode.ModelRetryAttempts > 0 {
		attempts, firstFailed = episode.ModelRetryAttempts, episode.ModelFirstFailedAt
	}
	schedule := hitl.ReviewerWaitSchedule()
	waitUntil, exhausted := hitl.ReviewWaitUntil(now, hint.ReviewerRetryNotBefore(), firstFailed, attempts, schedule)
	if exhausted {
		return true, e.upgradeReviewerRetry(ctx, task, current, run, binding, ws, scratch, session, writer, cause, attempts)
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
		ProviderNotBefore: hint.ReviewerRetryNotBefore(),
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
	// The hold precedes the state transaction exactly like the ordinary
	// takeover path: the commit wakes the scheduler, so a manual retry-now
	// or an already-due wait must observe the hold at the commit itself,
	// not only from the cleanup on. The deferred release covers every
	// outcome, including the owner-conflict branch.
	e.Store.HoldTask(task.ID, park.Reason)
	defer e.Store.ReleaseTaskHold(task.ID)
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
		if episode := current.WaitEpisode; episode != nil && episode.ModelRetryAttempts > 0 {
			episodeAttempts, episodeFirst = episode.ModelRetryAttempts, episode.ModelFirstFailedAt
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
	// The hold from before the transaction stays through the old scratch
	// and frozen sidecar cleanup: an already-due or manually advanced wait
	// must not start a fresh review until the cleanup verified. A crash
	// during cleanup leaves the process-local hold behind, and startup
	// recovery owns the leftovers.
	if err := e.cleanupDetachedReview(fctx, ws, scratch); err != nil {
		slog.Warn("reviewing: model wait scratch cleanup", "cause", summarizeExecutionError(err.Error()))
	} else if err := os.Remove(continuationPath(run)); err != nil && !os.IsNotExist(err) {
		slog.Warn("reviewing: model wait continuation cleanup", "cause", summarizeExecutionError(err.Error()))
	}
	return true, nil
}

// upgradeReviewerRetry parks the task for the ordinary review_takeover
// human takeover once, after the bounded wait budget is exhausted. It
// reuses NewReviewTakeover exactly like the ordinary path — same
// review_takeover_v1 ref, same submission and HITL handling, effective
// target branch — with a bounded reason naming the attempted retries and
// the redacted last cause; the wait episode's model budget completes in
// the same transaction so it can never restart.
func (e *Engine) upgradeReviewerRetry(ctx context.Context, task *store.Task,
	current store.Task, run store.Run, binding reviewContinuation, ws, scratch Workspace,
	session *reviewerSession, writer *runlog.Writer, cause error, attempts int,
) error {
	if err := closeVerifiedReviewer(ctx, session); err != nil {
		return fmt.Errorf("reviewing: confirm Reviewer close: %s", summarizeExecutionError(err.Error()))
	}
	detail := store.ReviewTakeover{
		ReviewBinding: store.ReviewBinding{PRNumber: binding.PRNumber, CandidateSHA: binding.CandidateHEAD,
			BaseSHA: binding.FrozenBase, BaseBranch: reviewTaskBaseBranch(current), IssueDigest: binding.IssueDigest},
		RunID:        run.ID,
		Reason:       store.ReviewRetryExhaustedReason(github.SummarizeDiagnostic(cause.Error()), attempts),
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
	run.Status, run.Summary = "failed", safeAttentionReport(detail.Reason)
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
		if err := tx.CompleteReviewRetryEpisode(current, attempts); err != nil {
			return err
		}
		// The episode completion's own save bumped the revision; the
		// attention must carry the committed one.
		if current, err = tx.Task(task.ID); err != nil {
			return err
		}
		return tx.NewReviewTakeover(current, detail)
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
