package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type ciFailure struct {
	workspace Workspace
	prNumber  int
	head      string
	summary   string
}

func (f *ciFailure) Error() string {
	return fmt.Sprintf("%v (PR #%d, HEAD %s): %s", merge.ErrChecksFailed, f.prNumber, f.head, f.summary)
}

func (f *ciFailure) Unwrap() error { return merge.ErrChecksFailed }

func failingCheckSummary(pr merge.PullRequest) string {
	if summary := summarizeFailedChecks(pr.RequiredFailedChecks, true); summary != "" {
		return summary
	}
	if summary := summarizeFailedChecks(pr.Checks, false); summary != "" {
		return summary
	}
	status := github.SummarizeDiagnostic(pr.MergeStatus)
	if status == "" {
		return "required checks failed the GitHub merge gate"
	}
	return fmt.Sprintf("required checks failed the GitHub merge gate (merge status: %s)", status)
}

func summarizeFailedChecks(evidence []merge.CheckEvidence, required bool) string {
	const maxChecks = 4
	var checks []string
	for _, check := range evidence {
		name, result := check.Name, check.Conclusion
		if name == "" {
			name, result = check.Context, check.State
		}
		result = strings.ToUpper(strings.TrimSpace(result))
		switch result {
		case "FAILURE", "ERROR", "CANCELLED", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "STALE":
		default:
			if !required {
				continue
			}
			result = "FAILURE"
		}
		name = github.SummarizeDiagnostic(name)
		if name == "" {
			continue
		}
		if len(checks) == maxChecks {
			checks = append(checks, "additional failed checks omitted")
			break
		}
		checks = append(checks, fmt.Sprintf("%s (%s)", name, result))
	}
	return strings.Join(checks, "; ")
}

type ciRepairEvent struct {
	PRNumber        int    `json:"pr_number"`
	Head            string `json:"head_sha"`
	Round           int    `json:"round"`
	Limit           int    `json:"limit"`
	Summary         string `json:"summary"`
	ReviewerHandoff string `json:"reviewer_handoff,omitempty"`
}

// sameCIReview protects candidate evidence while allowing unrelated steering
// updates to the task. The PR snapshot has already been matched to the local HEAD.
func sameCIReview(current, observed *store.Task) bool {
	return current.State == store.Reviewing && current.PendingEffect == "" &&
		observed.State == store.Reviewing && observed.PendingEffect == "" &&
		current.PRNumber == observed.PRNumber && current.Branch == observed.Branch &&
		current.ReviewedBaseSHA == observed.ReviewedBaseSHA && current.ReviewedSHA == observed.ReviewedSHA &&
		current.ApprovedSHA == observed.ApprovedSHA && current.ReviewReport == observed.ReviewReport
}

// Green settles the hosted rerun journal on both delivery paths. Queue
// integration shares the repair budget and can still fail on this head.
func (e *Engine) settleHostedCI(ctx context.Context, task *store.Task, repo config.Repo) error {
	resetBudget := repo.GitMergeQueue == nil && task.CIRepairRounds != 0
	if task.State != store.Reviewing || (!resetBudget && task.CIRerunJSON == "") {
		return nil
	}
	current, err := e.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(latest *store.Task) error {
		if !sameCIReview(latest, task) {
			return store.ErrConflict
		}
		if repo.GitMergeQueue == nil {
			latest.CIRepairRounds = 0
		}
		// Fresh green also settles an open rerun episode (#517): the journal
		// is only meaningful while the episode is unresolved.
		latest.CIRerunJSON = ""
		return nil
	})
	if err == nil {
		*task = current
	}
	return err
}

func (e *Engine) routeReviewCIError(ctx context.Context, task *store.Task, repo config.Repo, cause error) error {
	// Issue #517: an eligible infrastructure failure may be repaired by a
	// bounded rerun before the repair counter/handoff. Ineligible failures,
	// true code failures and a nil gateway preserve the original flow.
	handled, err := e.rerunReviewCI(ctx, task, repo, cause)
	if handled || err != nil {
		return err
	}
	return e.commitReviewCIHandoff(ctx, task, repo, cause, "")
}

// commitReviewCIHandoff records the frozen Reviewer correlation in the same
// transaction as the task transition and its attention or Lead mailbox message.
func (e *Engine) commitReviewCIHandoff(ctx context.Context, task *store.Task, repo config.Repo,
	cause error, handoff string,
) error {
	var failure *ciFailure
	if task.State != store.Reviewing || task.PendingEffect != "" || !errors.As(cause, &failure) {
		return cause
	}
	if errors.Is(cause, ErrHotDetach) || hotDetach(ctx, nil) {
		return ErrHotDetach
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var updated store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) || current.PRNumber != failure.prNumber ||
			handoff != "" && (current.ReviewRounds != task.ReviewRounds ||
				current.CIRepairRounds != task.CIRepairRounds || current.BaseDriftRounds != task.BaseDriftRounds) {
			return store.ErrConflict
		}
		// Keep the last report for Lead, Reviewer, and the Design Reset guard.
		current.ReviewedSHA, current.ApprovedSHA, current.ReviewedBaseSHA = "", "", ""
		current.ReconcileReason, current.ReconcileAction = "", ""
		limit := repo.MaxCIRepairRounds
		automatic := current.CIRepairRounds < limit
		if automatic {
			current.CIRepairRounds++
			current.State, current.ResumeState = store.Running, ""
		} else {
			current.State, current.ResumeState = store.NeedsInput, store.Running
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if automatic {
			event := ciRepairEvent{PRNumber: failure.prNumber, Head: failure.head,
				Round: current.CIRepairRounds, Limit: limit, Summary: failure.summary, ReviewerHandoff: handoff}
			payload, err := json.Marshal(event)
			if err != nil {
				return err
			}
			if err := enqueueLeadReviewEvent(tx, current, repo, failure.workspace, store.MailboxCIChecksFailed, payload); err != nil {
				return err
			}
		} else {
			reason := fmt.Sprintf("已用完 %d 轮自动修复额度", limit)
			if limit == 0 {
				reason = "此仓库已禁用自动修复"
			}
			prompt := fmt.Sprintf("代码审查阶段的 GitHub CI 未通过。PR #%d，HEAD %s。%s。%s。请处理外部阻断或回复修复指示，Lead 将继续开发。",
				failure.prNumber, failure.head, failure.summary, reason)
			if handoff != "" {
				if err := tx.NewReviewerCIAttention(current, prompt, handoff); err != nil {
					return err
				}
			} else if err := tx.NewAttention(current, store.NeedsInput, prompt); err != nil {
				return err
			}
		}
		updated = current
		return nil
	})
	if err != nil {
		return errors.Join(cause, fmt.Errorf("route CI failure to Lead: %w", err))
	}
	*task = updated
	return nil
}
