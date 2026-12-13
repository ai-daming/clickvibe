package runner

import (
	"context"
	"fmt"
	"slices"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type prChangedPathsReader interface {
	GetPRChangedPaths(context.Context, config.Repo, int) ([]string, error)
}

// mergeApproval is a pre-write policy decision. The merge guard
// returns it without a journal or PUT, and the caller opens approval outside
// the lock.
type mergeApproval struct {
	reason string
	paths  []string
	branch string
}

func (e *mergeApproval) Error() string { return e.reason }

type mergedDuringFilesRead struct{ pr merge.PullRequest }

func (*mergedDuringFilesRead) Error() string {
	return "the reviewed PR merged during the changed-files check"
}

func changedFilesUnavailable(err error) error {
	return &mergeApproval{reason: "无法核实 PR 变更文件，请在 GitHub 检查完整差异。 " + github.SummarizeDiagnostic(err.Error())}
}

func (e *Engine) checkProtectedPaths(ctx context.Context, task *store.Task, repo config.Repo, fetchBase func(context.Context) (string, error)) error {
	reader, ok := e.GitHub.(prChangedPathsReader)
	if !ok {
		return changedFilesUnavailable(fmt.Errorf("GitHub changed-files reader is unavailable"))
	}
	paths, err := reader.GetPRChangedPaths(ctx, repo, task.PRNumber)
	if err != nil {
		return changedFilesUnavailable(err)
	}
	// The files endpoint is addressed by PR number, not commit. Require a
	// fresh identity snapshot before treating its response as evidence about
	// this reviewed candidate. This read excludes CI and mergeability.
	pr, err := e.GitHub.GetPRLifecycle(ctx, repo, task.PRNumber)
	if err != nil {
		return changedFilesUnavailable(fmt.Errorf("recheck reviewed PR identity after listing changed files: %w", err))
	}
	if pr.Number != task.PRNumber || pr.HeadBranch != task.Branch {
		return fmt.Errorf("PR identity changed during the protected paths check")
	}
	if pr.BaseBranch != repo.BaseBranch {
		return merge.ErrWrongBase
	}
	if pr.State == "merged" && pr.HeadSHA == task.ReviewedSHA {
		return &mergedDuringFilesRead{pr: pr}
	}
	if pr.State != "open" {
		return fmt.Errorf("PR is no longer open after checking protected paths")
	}
	// Recheck the authoritative base after the extra GitHub reads so the
	// pre-write proof stays fresh even if GitHub cached its base ref.
	base, err := fetchBase(ctx)
	if err != nil {
		return fmt.Errorf("%w after checking protected paths: %w", merge.ErrFetchBase, err)
	}
	if base == "" {
		return fmt.Errorf("%w after checking protected paths: missing fetched SHA", merge.ErrFetchBase)
	}
	if base != task.ReviewedBaseSHA {
		return &merge.BaseBranchStaleError{CurrentSHA: base, ReviewedSHA: task.ReviewedBaseSHA}
	}
	if pr.HeadSHA != task.ReviewedSHA {
		return merge.ErrStaleReview
	}
	if pr.BaseSHA != base || paths == nil {
		return changedFilesUnavailable(fmt.Errorf("changed-file evidence does not establish the reviewed PR and base"))
	}

	return protectedPathsDecision(repo.ProtectedPaths, paths)
}

// checkQueueProtectedPaths uses the independent review's immutable diff.
// Movement of the destination branch does not change the reviewed paths.
func (e *Engine) checkQueueProtectedPaths(ctx context.Context, task *store.Task, repo config.Repo) error {
	reader, ok := e.Worktrees.(interface {
		ReviewedPaths(context.Context, config.Repo, int, int, string, string) ([]string, error)
	})
	if !ok {
		return changedFilesUnavailable(fmt.Errorf("reviewed Git paths reader is unavailable"))
	}
	paths, err := reader.ReviewedPaths(ctx, repo, task.IssueNumber, taskDeliveryRound(task), task.ReviewedBaseSHA, task.ReviewedSHA)
	if err != nil {
		return changedFilesUnavailable(err)
	}
	return protectedPathsDecision(repo.ProtectedPaths, paths)
}

func protectedPathsDecision(patterns, paths []string) error {

	var matches []string
	seen := make(map[string]bool)
	for _, name := range paths {
		for _, pattern := range patterns {
			if config.MatchProtectedPath(pattern, name) {
				if !seen[name] {
					matches = append(matches, name)
					seen[name] = true
				}
				break
			}
		}
	}
	if len(matches) == 0 {
		return nil
	}
	slices.Sort(matches)
	for i, name := range matches {
		matches[i] = github.RedactDiagnostic(name)
	}
	return &mergeApproval{reason: "命中受保护路径", paths: matches}
}

// protectedBranchApproval returns the policy evidence for this task's resolved target.
func protectedBranchApproval(repo config.Repo) *mergeApproval {
	if repo.MergePolicy != "auto-if-green" {
		return nil
	}
	for _, pattern := range repo.ProtectedBranches {
		if config.MatchProtectedBranch(pattern, repo.BaseBranch) {
			branch := github.SummarizeDiagnostic(repo.BaseBranch)
			return &mergeApproval{branch: branch, reason: fmt.Sprintf("目标分支 %q 受保护，需要人工批准合并。", branch)}
		}
	}
	return nil
}

// lockHotSettings takes the service hot-config read guard for final
// admission. A nil wiring (tests, standalone engines) degrades to a no-op
// release so the gate stays admission-only by construction.
func (e *Engine) lockHotSettings() func() {
	if e.LockHotSettings == nil {
		return func() {}
	}
	release := e.LockHotSettings()
	if release == nil {
		return func() {}
	}
	return release
}
