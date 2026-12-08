package runner

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type prSnapshotReader func(context.Context, config.Repo, int) (merge.PullRequest, error)

const prSnapshotAttempts = 3

// boundedPhaseError keeps the original error available to errors.Is/As
// while restricting the text that can reach logs or a recovery prompt.
type boundedPhaseError struct {
	detail string
	cause  error
}

func (e boundedPhaseError) Error() string { return e.detail }
func (e boundedPhaseError) Unwrap() error { return e.cause }

func boundedPhaseCause(err error) error {
	return boundedPhaseError{detail: github.SummarizeDiagnostic(err.Error()), cause: err}
}

func snapshotSHA(sha string) string {
	if sha == "" {
		return "<missing>"
	}
	if len(sha) > 64 || strings.IndexFunc(sha, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
	}) >= 0 {
		return "<invalid>"
	}
	return shortSHA(sha)
}

func snapshotState(state string) string {
	switch state {
	case "open", "closed", "merged":
		return state
	default:
		return "<invalid>"
	}
}

// convergeOpenPR pins every re-read to the same numbered PR. A mismatching
// head may be a lagging projection only when every other identity field
// matches and an authoritative branch read proves the expected candidate.
func (e *Engine) convergeOpenPR(ctx context.Context, task *store.Task, repo config.Repo,
	pr merge.PullRequest, head string, branchConfirmed bool, read prSnapshotReader,
) (merge.PullRequest, error) {
	number := task.PRNumber
	if number == 0 {
		number = pr.Number
	}
	for attempt := 1; ; attempt++ {
		headMatches := pr.HeadSHA == head && head != ""
		var mismatch []string
		if number <= 0 || pr.Number != number {
			mismatch = append(mismatch, fmt.Sprintf("number expected #%d, got #%d", number, pr.Number))
		}
		if pr.URL == "" {
			mismatch = append(mismatch, "missing URL")
		}
		if pr.HeadBranch != task.Branch {
			mismatch = append(mismatch, "head branch")
		}
		if pr.BaseBranch != repo.BaseBranch {
			mismatch = append(mismatch, "base branch")
		}
		if pr.State != "open" {
			mismatch = append(mismatch, "open state changed to "+snapshotState(pr.State))
		}
		// Production readers reject cross-repository PRs before returning
		// evidence. A convergence read additionally requires positive
		// same-repository evidence, including on the final snapshot.
		if !pr.SameRepositoryHead && (!headMatches || attempt > 1) {
			mismatch = append(mismatch, "same repository head unconfirmed")
		}
		if head == "" || pr.HeadSHA == "" {
			mismatch = append(mismatch, "missing HEAD")
		}
		actualSHA := snapshotSHA(pr.HeadSHA)
		if !headMatches && actualSHA == "<invalid>" {
			mismatch = append(mismatch, "head moved off the recorded candidate (invalid SHA)")
		}
		discrepancy := fmt.Sprintf("PR #%d head expected %s, got %s", number, snapshotSHA(head), actualSHA)
		if len(mismatch) != 0 {
			return merge.PullRequest{}, fmt.Errorf("PR identity does not match (%s): %s", strings.Join(mismatch, ", "), discrepancy)
		}
		if headMatches {
			return pr, nil
		}
		if err := ctx.Err(); err != nil {
			return merge.PullRequest{}, fmt.Errorf("%s: waiting for PR snapshot: %w", discrepancy, err)
		}
		if !branchConfirmed {
			if err := e.confirmPushedBranch(ctx, task, repo, head); err != nil {
				return merge.PullRequest{}, boundedPhaseCause(fmt.Errorf("%s: %w", discrepancy, err))
			}
			branchConfirmed = true
		}
		if attempt == prSnapshotAttempts {
			return merge.PullRequest{}, fmt.Errorf("PR snapshot did not converge after %d reads: %s", attempt, discrepancy)
		}

		timer := time.NewTimer(time.Duration(attempt) * 75 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return merge.PullRequest{}, fmt.Errorf("%s: waiting for PR snapshot: %w", discrepancy, ctx.Err())
		case <-timer.C:
		}
		if err := ctx.Err(); err != nil {
			return merge.PullRequest{}, fmt.Errorf("%s: waiting for PR snapshot: %w", discrepancy, err)
		}
		var err error
		pr, err = read(ctx, repo, number)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return merge.PullRequest{}, boundedPhaseCause(fmt.Errorf("%s: refresh PR snapshot: %w: %w", discrepancy, ctxErr, err))
			}
			return merge.PullRequest{}, boundedPhaseCause(fmt.Errorf("%s: refresh PR snapshot: %w", discrepancy, err))
		}
		if err := ctx.Err(); err != nil {
			return merge.PullRequest{}, fmt.Errorf("%s: waiting for PR snapshot: %w", discrepancy, err)
		}
	}
}

func (e *Engine) readReviewPR(ctx context.Context, task *store.Task, repo config.Repo, head string) (merge.PullRequest, error) {
	pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return merge.PullRequest{}, boundedPhaseCause(fmt.Errorf("read review PR #%d: %w", task.PRNumber, err))
	}
	return e.convergeOpenPR(ctx, task, repo, pr, head, false, e.GitHub.GetPR)
}
