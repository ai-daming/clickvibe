package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (e *Engine) review(ctx context.Context, task *store.Task, repo config.Repo) error {
	pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return err
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		return err
	}
	head, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	if !matchesTaskPR(task, repo, pr, head) || pr.State != "open" || pr.BaseSHA == "" {
		return fmt.Errorf("candidate PR changed since the last confirmed push")
	}
	if task.ReviewedSHA == head && task.ReviewReport != "" {
		return e.afterReview(ctx, task, repo)
	}
	// The reviewer protocol requires live green gates at the frozen baseline.
	// Wait for CI here so its pending status does not trigger Lead rework.
	pr, err = e.waitForChecks(ctx, task, repo, pr, head, pr.BaseSHA)
	if err != nil {
		return err
	}
	issue, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return err
	}
	ws.BaseSHA = pr.BaseSHA
	diff, err := e.Worktrees.Diff(ctx, ws)
	if err != nil {
		return err
	}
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
	verdict, reviewText, err := e.runReviewer(ctx, task, repo, ws, head, record,
		reviewerPrompt(skill, issue, pr, execution, *task, diff))
	if err != nil || task.State != store.Reviewing {
		return err
	}
	local, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	latest, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return err
	}
	if local != head || !matchesTaskPR(task, repo, latest, head) || latest.State != "open" ||
		latest.BaseSHA != pr.BaseSHA || latest.Title != pr.Title || latest.Body != pr.Body {
		return fmt.Errorf("candidate baseline changed while reviewing")
	}
	if verdict.Decision == review.Approve {
		checked, err := e.waitForChecks(ctx, task, repo, latest, head, pr.BaseSHA)
		if err != nil {
			return err
		}
		if checked.Title != pr.Title || checked.Body != pr.Body {
			return fmt.Errorf("PR title or body changed while verifying required checks")
		}
	}

	applyVerdict := func(t *store.Task) {
		t.ReviewReport = reviewText
		t.ReviewedBaseSHA = pr.BaseSHA
		t.ReviewedSHA, t.ApprovedSHA = "", ""
		if verdict.Decision != review.Wait {
			t.ReviewRounds++
		}
		if verdict.Decision == review.Approve {
			t.ReviewedSHA = head
		}
	}
	switch verdict.Decision {
	case review.Wait:
		brief := strings.TrimSpace(verdict.DecisionBrief)
		if brief == "" {
			brief = verdict.Summary
		}
		prompt := "审查遇到需要人工处理的阻断。处理后回复即可重新审查。\n\n" + safeAttentionReport(brief)
		return e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
			applyVerdict(t)
			t.ResumeState = store.Reviewing
		})
	case review.Approve:
		if repo.MergePolicy == "manual" {
			return e.readyForApproval(ctx, task, applyVerdict)
		}
		if err := e.update(ctx, task, applyVerdict); err != nil {
			return err
		}
		return e.afterReview(ctx, task, repo)
	}
	if task.ReviewRounds+1 >= repo.MaxReviewRounds {
		prompt := "达到配置的审查轮次上限。请确认如何处理以下审查发现。\n\n" + safeAttentionReport(verdict.Summary)
		return e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
			applyVerdict(t)
			t.ResumeState = store.Running
		})
	}
	return e.update(ctx, task, func(t *store.Task) {
		applyVerdict(t)
		t.State = store.Running
	})
}

func (e *Engine) runReviewer(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	head string, record store.Run, prompt string) (verdict *review.Verdict, raw string, err error) {
	scratch, err := e.Worktrees.PrepareReview(ctx, ws, head)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, e.Worktrees.CleanupReview(cleanupCtx, ws, scratch))
	}()
	if err := e.setupWorktree(ctx, task, repo, scratch); err != nil || task.State != store.Reviewing {
		return nil, "", err
	}
	err = e.runAgent(ctx, task, record, AgentRequest{
		Role: repo.Roles.Reviewer, WorkDir: scratch.Dir, ReadOnly: false, Prompt: prompt,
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
		run.Summary = safeAttentionReport(parsed.Summary)
		return nil
	})
	return verdict, raw, err
}

func (e *Engine) afterReview(ctx context.Context, task *store.Task, repo config.Repo) error {
	if repo.MergePolicy == "manual" {
		return e.readyForApproval(ctx, task, nil)
	}
	pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return err
	}
	if _, err := e.waitForChecks(ctx, task, repo, pr, task.ReviewedSHA, task.ReviewedBaseSHA); err != nil {
		return err
	}
	return e.update(ctx, task, func(t *store.Task) { t.State = store.Merging })
}

func (e *Engine) waitForChecks(ctx context.Context, task *store.Task, repo config.Repo,
	pr merge.PullRequest, head, base string) (merge.PullRequest, error) {
	interval, limit := e.CIPollInterval, e.CIWaitLimit
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if limit <= 0 {
		limit = 15 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		if !matchesTaskPR(task, repo, pr, head) || base != "" && pr.BaseSHA != base {
			return merge.PullRequest{}, merge.ErrStaleReview
		}
		if pr.State != "open" || pr.Conflicting {
			return merge.PullRequest{}, fmt.Errorf("the PR is no longer eligible for review or merge")
		}
		if pr.ChecksGreen {
			return pr, nil
		}
		if !pr.ChecksPending {
			return merge.PullRequest{}, merge.ErrChecksFailed
		}
		timer := time.NewTimer(interval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return merge.PullRequest{}, fmt.Errorf("required GitHub checks still pending: %w", waitCtx.Err())
		case <-timer.C:
		}
		var err error
		pr, err = e.GitHub.GetPR(waitCtx, repo, task.PRNumber)
		if err != nil {
			return merge.PullRequest{}, err
		}
	}
}
