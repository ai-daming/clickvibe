package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (e *Engine) finishReviewerTakeover(ctx context.Context, task *store.Task, repo config.Repo,
	run store.Run, binding reviewContinuation, ws, scratch Workspace, session *reviewerSession,
	writer *runlog.Writer, cause error,
) (bool, error) {
	var terminal terminalTurnError
	if binding.Result != nil || binding.IssueDigest == "" || task.PendingEffect != "" ||
		writer == nil || !errors.As(cause, &terminal) || ctx.Err() != nil {
		return false, nil
	}
	// A settled provider turn can leave an idle driver behind. Closing the
	// verified session must succeed before the takeover can be published.
	if err := closeVerifiedReviewer(ctx, session); err != nil {
		return true, fmt.Errorf("reviewing: confirm Reviewer close: %s", summarizeExecutionError(err.Error()))
	}
	detail := store.ReviewTakeover{
		ReviewBinding: store.ReviewBinding{PRNumber: binding.PRNumber, CandidateSHA: binding.CandidateHEAD,
			BaseSHA: binding.FrozenBase, BaseBranch: repo.BaseBranch, IssueDigest: binding.IssueDigest},
		RunID: run.ID, Reason: "Reviewing: independent Reviewer ended without a verdict. " +
			summarizeExecutionError(github.RedactDiagnostic(cause.Error())),
		Requirements: binding.Requirements,
	}
	if err := writer.Trace(ctx, runlog.Entry{TS: time.Now(), Type: "reviewer_takeover", Detail: detail.Reason}); err != nil {
		return true, err
	}
	if err := writer.Close(); err != nil {
		return true, err
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	run.Status, run.Summary = "failed", detail.Reason
	var current store.Task
	e.Store.HoldTask(task.ID, detail.Reason)
	defer e.Store.ReleaseTaskHold(task.ID)
	err := e.Store.Change(fctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Reviewing || current.PendingEffect != "" || current.PRNumber != binding.PRNumber ||
			current.Branch != task.Branch || current.ReviewedBaseSHA != task.ReviewedBaseSHA ||
			current.ReviewRounds != task.ReviewRounds {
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
		return tx.NewReviewTakeover(current, detail)
	})
	if err != nil {
		return true, err
	}
	*task = current
	if err := e.cleanupDetachedReview(fctx, ws, scratch); err != nil {
		slog.Warn("reviewing: takeover scratch cleanup", "cause", summarizeExecutionError(err.Error()))
	} else if err := os.Remove(continuationPath(run)); err != nil && !os.IsNotExist(err) {
		slog.Warn("reviewing: takeover continuation cleanup", "cause", summarizeExecutionError(err.Error()))
	}
	return true, nil
}

// CheckReviewTakeover performs the phase-scoped reads before the API write
// transaction. The final landing gate repeats the checks before any write.
func (e *Engine) CheckReviewTakeover(ctx context.Context, task store.Task, b store.ReviewBinding) (store.ReviewObservation, error) {
	repo, err := e.ResolveRepo(ctx, task.Repo)
	if err != nil {
		return store.ReviewObservation{}, boundedPhaseCause(fmt.Errorf("review takeover: resolve repository: %w", err))
	}
	if task.EffectiveBaseBranch != "" {
		repo.BaseBranch = task.EffectiveBaseBranch
	}
	if repo.BaseBranch != b.BaseBranch || b.PRNumber != task.PRNumber || b.BaseSHA == "" {
		return store.ReviewObservation{}, store.ErrConflict
	}
	_, err = merge.CheckBase(ctx, b.BaseSHA, func(ctx context.Context) (string, error) {
		if worktrees, ok := e.Worktrees.(*Worktrees); ok {
			return worktrees.fetchTarget(ctx, repo)
		}
		ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
		if err != nil {
			return "", err
		}
		return e.Worktrees.FetchBase(ctx, repo, ws)
	})
	if err != nil {
		var drift *merge.BaseBranchStaleError
		if errors.As(err, &drift) && !errors.Is(err, merge.ErrFetchBase) {
			return store.ReviewObservation{}, store.ErrConflict
		}
		return store.ReviewObservation{}, boundedPhaseCause(fmt.Errorf("review takeover: read target base: %w", err))
	}
	pr, err := e.GitHub.GetPR(ctx, repo, b.PRNumber)
	if err != nil {
		return store.ReviewObservation{}, boundedPhaseCause(fmt.Errorf("review takeover: read PR: %w", err))
	}
	pr, err = e.convergeOpenPR(ctx, &task, repo, pr, b.CandidateSHA, false, e.GitHub.GetPR)
	if err != nil {
		var identity candidateIdentityError
		if errors.As(err, &identity) {
			return store.ReviewObservation{}, fmt.Errorf("%w: %w", store.ErrConflict, err)
		}
		return store.ReviewObservation{}, boundedPhaseCause(fmt.Errorf("review takeover: converge PR snapshot: %w", err))
	}
	if pr.BaseSHA != b.BaseSHA {
		return store.ReviewObservation{}, store.ErrConflict
	}
	live, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return store.ReviewObservation{}, boundedPhaseCause(fmt.Errorf("review takeover: read Issue contract: %w", err))
	}
	if validateReviewIssue(live, &task, repo) != nil || issueReviewDigest(live.Body) != b.IssueDigest {
		return store.ReviewObservation{}, store.ErrConflict
	}
	// #380: HITL rejects a takeover pass while the required hosted checks on
	// the live candidate are pending or failing; changes_requested stays
	// accepted so code feedback remains early. Queue repos never carry this
	// flag: their combined CheckCommand replaces the hosted-CI baseline gate.
	return store.ReviewObservation{TaskID: task.ID, Binding: b, Head: pr.HeadSHA, Jobs: pr.SuccessfulJobs(),
		Requirements:         redactReviewRequirements(review.Requirements(live.Body)),
		HostedChecksNotGreen: repo.GitMergeQueue == nil && (!pr.ChecksGreen || pr.ChecksPending)}, nil
}

func (e *Engine) restoreReviewerTakeover(ctx context.Context, task *store.Task, detail store.ReviewTakeover) error {
	var current store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Reviewing || current.PendingEffect != "" ||
			current.PRNumber != detail.PRNumber || current.ReviewedBaseSHA != detail.BaseSHA {
			return store.ErrConflict
		}
		routed, err := tx.RoutePendingLeadReply(&current)
		if err != nil {
			return err
		}
		if routed {
			return tx.SaveTask(&current)
		}
		current.State, current.ResumeState = store.NeedsInput, store.Reviewing
		current.ReviewedSHA, current.ApprovedSHA, current.ReviewedIssueDigest = "", "", ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		return tx.NewReviewTakeover(current, detail)
	})
	if err == nil {
		*task = current
	}
	return err
}
