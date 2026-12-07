package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// resolveTaskTarget returns a repository configuration for this task only.
// Discovery already parsed the Issue declaration through issue.ParseBaseBranch.
// Validate the stored short name as a Git branch before using it in a refspec.
func (e *Engine) resolveTaskTarget(ctx context.Context, task *store.Task, repo config.Repo, verifyRemote bool) (config.Repo, error) {
	if task.EffectiveBaseBranch != "" {
		repo.BaseBranch = task.EffectiveBaseBranch
		return repo, nil
	}
	if task.BaseBranchError != "" {
		return repo, audit.FreshCause{Detail: "invalid target branch metadata: " + summarizeExecutionError(task.BaseBranchError)}
	}
	if task.BaseBranch != "" {
		repo.BaseBranch = task.BaseBranch
	}
	if repo.BaseBranch == "" {
		repo.BaseBranch = "main"
	}
	branch := repo.BaseBranch
	if branch == task.Branch || branch == fmt.Sprintf("clickvibe/issue-%d", task.IssueNumber) {
		return repo, audit.FreshCause{Detail: "invalid target branch: the task source and target must differ"}
	}
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "refs/") ||
		strings.ContainsFunc(branch, unicode.IsSpace) {
		return repo, audit.FreshCause{Detail: "invalid target branch: use a short Git branch name"}
	}
	if err := exec.CommandContext(ctx, "git", "check-ref-format", "refs/heads/"+branch).Run(); err != nil {
		if ctx.Err() != nil {
			return repo, ctx.Err()
		}
		var invalid *exec.ExitError
		if errors.As(err, &invalid) {
			return repo, audit.FreshCause{Detail: "invalid target branch: use a short Git branch name"}
		}
		return repo, fmt.Errorf("validate target branch: git check-ref-format: %w", err)
	}

	// An older task may already have a queue record. Preserve its ability
	// to reconcile on the original lane if the default or remote changed.
	if repo.GitMergeQueue != nil && task.State == store.Merging && task.ReviewedSHA != "" {
		lane, err := e.Store.ManagedMergeQueueLane(ctx, task.ID, task.ReviewedSHA)
		if err != nil {
			return repo, fmt.Errorf("read recorded merge queue target: %w", err)
		}
		if lane != "" {
			if lane != mergequeue.Lane(repo.Repo, branch, repo.GitMergeQueue.Remote) {
				return repo, audit.FreshCause{Detail: "Git merge queue target changed. Restore the original Git remote and target branch before resuming."}
			}
			// The existing queue lane owns the write readback.
			verifyRemote = false
		}
	}
	// Pending effects can be settled by authoritative readback alone. In
	// particular a deleted target must not hide proof of a previous write.
	if worktrees, ok := e.Worktrees.(*Worktrees); ok && verifyRemote {
		if _, err := worktrees.fetchTarget(ctx, repo); err != nil {
			return repo, err
		}
	}
	bound, err := e.Store.BindBaseBranch(ctx, task.ID, branch)
	if err != nil {
		return repo, fmt.Errorf("bind target branch: %w", err)
	}
	current, err := e.Store.Task(ctx, task.ID)
	if err != nil {
		return repo, err
	}
	if current.State != task.State || current.PendingEffect != task.PendingEffect ||
		current.ReconcileAction != task.ReconcileAction || current.EffectiveBaseBranch != bound {
		return repo, store.ErrConflict
	}
	*task, repo.BaseBranch = current, bound
	return repo, nil
}
