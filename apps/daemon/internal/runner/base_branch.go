package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

const baseBranchCorrectionPrompt = "Edit Base Branch in the GitHub Issue (or remove the line to use the repository default), then send /resume."

type invalidIssueBaseBranch struct{ error }

func (e invalidIssueBaseBranch) Error() string {
	return summarizeExecutionError(github.RedactDiagnostic(e.error.Error()))
}

func (e invalidIssueBaseBranch) Unwrap() error { return e.error }

// resolveTaskTarget returns a repository configuration for this task only.
// Discovery already parsed the Issue declaration through issue.ParseBaseBranch.
// Validate the stored short name as a Git branch before using it in a refspec.
func (e *Engine) resolveTaskTarget(ctx context.Context, task *store.Task, repo config.Repo, verifyRemote bool) (config.Repo, error) {
	if task.EffectiveBaseBranch != "" {
		repo.BaseBranch = task.EffectiveBaseBranch
		return repo, nil
	}
	if task.State == store.Running && task.CanCorrectBaseBranch() && task.ReconcileAction == store.ResumeBaseBranchCorrection {
		if err := e.refreshIssueBaseBranch(ctx, task, repo); err != nil {
			return repo, err
		}
	}
	if task.BaseBranchError != "" {
		return repo, invalidIssueBaseBranch{audit.FreshCause{Detail: "invalid target branch metadata: " + summarizeExecutionError(task.BaseBranchError)}}
	}
	repo.BaseBranch = targetBranch(task.BaseBranch, repo.BaseBranch)
	branch := repo.BaseBranch
	if err := validateTargetBranch(ctx, *task, branch); err != nil {
		var invalid audit.FreshCause
		if task.BaseBranch != "" && errors.As(err, &invalid) {
			err = invalidIssueBaseBranch{err}
		}
		return repo, err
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
			var diagnostic *gitExitError
			if errors.As(err, &diagnostic) && diagnostic.command == "fetch" {
				if stderr, complete := diagnostic.Stderr(); complete &&
					strings.TrimSpace(stderr) == "fatal: couldn't find remote ref refs/heads/"+branch {
					return repo, audit.FreshCause{Detail: fmt.Sprintf(
						"couldn't find remote ref for target %.96q. Restore the same branch on origin, then send /resume.",
						summarizeExecutionError(github.RedactDiagnostic(branch)))}
				}
			}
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

func targetBranch(declared, fallback string) string {
	if declared != "" {
		return declared
	}
	if fallback != "" {
		return fallback
	}
	return "main"
}

func validateTargetBranch(ctx context.Context, task store.Task, branch string) error {
	if branch == task.Branch || branch == taskBranchName(task.IssueNumber, taskDeliveryRound(&task)) {
		return audit.FreshCause{Detail: "invalid target branch: the task source and target must differ"}
	}
	invalidName := audit.FreshCause{Detail: "invalid target branch: use a short Git branch name"}
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "refs/") ||
		strings.ContainsFunc(branch, unicode.IsSpace) {
		return invalidName
	}
	if err := gitexec.Command(ctx, "check-ref-format", "refs/heads/"+branch).Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var invalid *exec.ExitError
		if errors.As(err, &invalid) {
			return invalidName
		}
		return fmt.Errorf("validate target branch: git check-ref-format: %w", err)
	}
	return nil
}

func (e *Engine) refreshIssueBaseBranch(ctx context.Context, task *store.Task, repo config.Repo) error {
	if e.GitHub == nil {
		return invalidIssueBaseBranch{audit.FreshCause{Detail: "read GitHub Issue for target correction: Issue reader unavailable"}}
	}
	currentIssue, err := e.GitHub.GetIssue(ctx, repo, strconv.Itoa(task.IssueNumber))
	if err != nil {
		return invalidIssueBaseBranch{fmt.Errorf("read GitHub Issue #%d for target correction: %w", task.IssueNumber, err)}
	}
	branch, diagnostic := issue.ParseBaseBranch(currentIssue.Body)
	if diagnostic != "" {
		return invalidIssueBaseBranch{audit.FreshCause{Detail: "invalid target branch metadata: " + diagnostic}}
	}
	if err := validateTargetBranch(ctx, *task, targetBranch(branch, repo.BaseBranch)); err != nil {
		return invalidIssueBaseBranch{err}
	}
	corrected, err := e.Store.CorrectBaseBranch(ctx, *task, branch)
	if err != nil {
		return fmt.Errorf("persist corrected Issue target: %w", err)
	}
	*task = corrected
	return nil
}
