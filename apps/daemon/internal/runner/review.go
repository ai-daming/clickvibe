package runner

import (
	"context"
	"fmt"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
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
	result, err := e.runAgent(ctx, task.ID, store.Run{Stage: "review"}, AgentRequest{
		Role: repo.Roles.Reviewer, WorkDir: ws.Dir, ReadOnly: true,
		Prompt: reviewerPrompt(skill, issue, pr.BaseSHA, head, diff, task.ReviewReport),
	})
	if err != nil {
		return err
	}
	verdict, err := review.Parse(result.Text)
	if err != nil {
		return err
	}
	if verdict.Baseline != head {
		return fmt.Errorf("review verdict does not match the frozen candidate HEAD")
	}
	local, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	latest, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return err
	}
	if local != head || !matchesTaskPR(task, repo, latest, head) || latest.State != "open" {
		return fmt.Errorf("candidate HEAD changed while reviewing")
	}

	record := func(t *store.Task) {
		t.ReviewRounds++
		t.ReviewReport = result.Text
		t.ReviewedBaseSHA = pr.BaseSHA
		t.ApprovedSHA = ""
		if *verdict.Passed {
			t.ReviewedSHA = head
		}
	}
	if *verdict.Passed {
		if repo.MergePolicy == "manual" {
			return e.readyForApproval(ctx, task, record)
		}
		if err := e.update(ctx, task, record); err != nil {
			return err
		}
		return e.afterReview(ctx, task, repo)
	}
	if task.ReviewRounds+1 >= repo.MaxReviewRounds {
		prompt := "达到配置的审查轮次上限。请确认如何处理以下审查发现。\n\n" + safeAttentionReport(verdict.Summary)
		return e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
			record(t)
			t.ResumeState = store.Executing
		})
	}
	return e.update(ctx, task, func(t *store.Task) {
		record(t)
		t.ReviewedSHA = ""
		t.State = store.Executing
	})
}

func (e *Engine) afterReview(ctx context.Context, task *store.Task, repo config.Repo) error {
	if repo.MergePolicy == "manual" {
		return e.readyForApproval(ctx, task, nil)
	}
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
		pr, err := e.GitHub.GetPR(waitCtx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		if !matchesTaskPR(task, repo, pr, task.ReviewedSHA) {
			return merge.ErrStaleReview
		}
		if pr.State != "open" || pr.Conflicting {
			return fmt.Errorf("the PR is no longer eligible for auto merge")
		}
		if pr.ChecksGreen {
			return e.update(ctx, task, func(t *store.Task) { t.State = store.Merging })
		}
		if !pr.ChecksPending {
			return merge.ErrChecksFailed
		}
		timer := time.NewTimer(interval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return fmt.Errorf("required GitHub checks still pending: %w", waitCtx.Err())
		case <-timer.C:
		}
	}
}
