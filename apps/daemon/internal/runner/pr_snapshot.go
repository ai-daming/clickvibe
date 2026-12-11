package runner

import (
	"context"
	"errors"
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

// candidateIdentityError reports a confirmed change to the recorded candidate.
type candidateIdentityError struct {
	detail string
}

func (e candidateIdentityError) Error() string { return e.detail }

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
		actualSHA := snapshotSHA(pr.HeadSHA)
		discrepancy := fmt.Sprintf("PR #%d head expected %s, got %s", number, snapshotSHA(head), actualSHA)
		if err := ctx.Err(); err != nil {
			return merge.PullRequest{}, fmt.Errorf("%s: waiting for PR snapshot: %w", discrepancy, err)
		}
		var mismatch []string
		confirmed := false
		observe := func(settled bool, reason string) {
			mismatch = append(mismatch, reason)
			confirmed = confirmed || settled
		}
		if number <= 0 || pr.Number != number {
			observe(number > 0 && pr.Number > 0, fmt.Sprintf("number expected #%d, got #%d", number, pr.Number))
		}
		if pr.URL == "" {
			observe(false, "missing URL")
		}
		if pr.HeadBranch != task.Branch {
			observe(pr.HeadBranch != "" && task.Branch != "", "head branch")
		}
		if pr.BaseBranch != repo.BaseBranch {
			observe(pr.BaseBranch != "" && repo.BaseBranch != "", "base branch")
		}
		if pr.State != "open" {
			observe(pr.State == "closed" || pr.State == "merged", "open state changed to "+snapshotState(pr.State))
		}
		// Production readers reject cross-repository PRs before returning
		// evidence. A convergence read additionally requires positive
		// same-repository evidence, including on the final snapshot.
		if !pr.SameRepositoryHead && (!headMatches || attempt > 1) {
			observe(false, "same repository head unconfirmed")
		}
		if head == "" || pr.HeadSHA == "" {
			observe(false, "missing HEAD")
		}
		if !headMatches && actualSHA == "<invalid>" {
			observe(false, "head moved off the recorded candidate (invalid SHA)")
		}
		if len(mismatch) != 0 {
			detail := fmt.Sprintf("PR identity does not match (%s): %s", strings.Join(mismatch, ", "), discrepancy)
			if confirmed {
				return merge.PullRequest{}, candidateIdentityError{detail}
			}
			return merge.PullRequest{}, errors.New(detail)
		}
		if headMatches {
			return pr, nil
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
