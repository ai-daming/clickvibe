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
	// Review entry baseline gate: compare the fresh Git base with the frozen
	// Done Gate baseline before any reviewer work, so a base that advanced
	// past the candidate is authoritative drift rather than a generic
	// reviewer failure.
	frozen, drifted, err := e.reviewBaseline(ctx, task, repo, ws)
	if err != nil {
		return err
	}
	if drifted {
		return e.handleBaseDrift(ctx, task, repo, ws, task.ReviewedBaseSHA, frozen)
	}
	if pr.BaseSHA != frozen {
		return fmt.Errorf("PR base %s does not match the frozen review baseline %s", pr.BaseSHA, frozen)
	}
	if task.ReviewedSHA == head && task.ReviewReport != "" {
		return e.afterReview(ctx, task, repo, ws)
	}
	// The reviewer protocol requires live green gates at the frozen baseline.
	// Wait for CI here so its pending status does not trigger Lead rework.
	pr, err = e.waitForChecks(ctx, task, repo, ws, pr, head, frozen)
	if err != nil {
		if errors.Is(err, baseDriftHandled) {
			return nil
		}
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
	// The human-facing round is captured before the verdict is applied:
	// applying it advances ReviewRounds for every non-WAIT decision.
	round := task.ReviewRounds + 1
	record := store.Run{Role: roleReview, Label: "independent review", Attempt: round}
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
	verdict, reviewText, reviewerRunID, err := e.runReviewer(ctx, task, repo, ws, head, record,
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
		latest.Title != pr.Title || latest.Body != pr.Body {
		return fmt.Errorf("candidate baseline changed while reviewing")
	}
	if verdict.Decision == review.Approve || latest.BaseSHA != frozen {
		// GitHub's PR snapshot can lag origin. Every approval needs a fresh
		// Git check even when the PR still reports the frozen base SHA.
		latestBase, drifted, err := e.confirmBaseDrift(ctx, repo, ws, frozen)
		if err != nil {
			return err
		}
		if drifted {
			return e.handleBaseDrift(ctx, task, repo, ws, frozen, latestBase)
		}
		if latest.BaseSHA != frozen {
			return fmt.Errorf("PR base %s does not match the frozen review baseline %s", latest.BaseSHA, frozen)
		}
	}
	// The verified PR snapshot after the reviewer result, baseline and CI
	// gates: approvals re-check live gates below, every other accepted
	// verdict reports the guarded post-review snapshot.
	snapshot := latest
	if verdict.Decision == review.Approve {
		// APPROVE Gate: pass the latest PR snapshot, not the pre-review pr,
		// so CI pending/failure observed after the reviewer turn is honored.
		checked, err := e.waitForChecks(ctx, task, repo, ws, latest, head, frozen)
		if err != nil {
			if errors.Is(err, baseDriftHandled) {
				return nil
			}
			return err
		}
		if checked.Title != pr.Title || checked.Body != pr.Body {
			return fmt.Errorf("PR title or body changed while verifying required checks")
		}
		snapshot = checked
	}

	// Count only persisted verdicts. Baseline drift returns before this point.
	designTrip := isDesignTrip(verdict)
	applyVerdict := func(t *store.Task) {
		t.ReviewReport = reviewText
		t.ReviewedBaseSHA = frozen
		t.ReviewedSHA, t.ApprovedSHA = "", ""
		if verdict.Decision != review.Wait {
			t.ReviewRounds++
		}
		if verdict.Decision == review.Approve {
			t.ReviewedSHA = head
		}
		if designTrip {
			t.ConsecutiveDesignTrips++
		} else {
			t.ConsecutiveDesignTrips = 0
		}
	}
	// auditVerdict publishes the accepted reviewer result exactly once, after
	// its main-state persistence committed. The publisher dedupes on the
	// durable reviewer run ID, so an afterReview replay never re-emits it, and
	// it fires before afterReview because a failed pre-merge check never
	// withdraws an already persisted verdict.
	auditVerdict := func() {
		e.auditSink().Review(ctx, repo, *task, round, reviewerRunID, snapshot, verdict)
	}
	switch verdict.Decision {
	case review.Wait:
		brief := strings.TrimSpace(verdict.DecisionBrief)
		if brief == "" {
			brief = verdict.Summary
		}
		prompt := "审查遇到需要人工处理的阻断。处理后回复即可重新审查。\n\n" + safeAttentionReport(brief)
		if err := e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
			applyVerdict(t)
			t.ResumeState = store.Reviewing
		}); err != nil {
			return err
		}
		auditVerdict()
		return nil
	case review.Approve:
		if repo.MergePolicy == "manual" {
			if err := e.readyForApproval(ctx, task, applyVerdict); err != nil {
				return err
			}
			auditVerdict()
			return nil
		}
		if err := e.update(ctx, task, applyVerdict); err != nil {
			return err
		}
		auditVerdict()
		return e.afterReview(ctx, task, repo, ws)
	}
	if task.ReviewRounds+1 >= repo.MaxReviewRounds {
		prompt := "达到配置的审查轮次上限。请确认如何处理以下审查发现。\n\n" + safeAttentionReport(verdict.Summary)
		if err := e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
			applyVerdict(t)
			t.ResumeState = store.Running
		}); err != nil {
			return err
		}
		auditVerdict()
		return nil
	}
	// A zero limit disables early escalation. The design-trip pause is a
	// persisted review decision like the other attention branches: the
	// attention commits first, then the audit publisher fires on the same
	// durable reviewer run ID — deduped and replay-safe — without gating
	// the already persisted state transition.
	if limit := repo.MaxConsecutiveDesignTrips; limit > 0 && designTrip && task.ConsecutiveDesignTrips+1 >= limit {
		prompt := designTripPrompt(task.ConsecutiveDesignTrips+1, verdict, task)
		if err := e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
			applyVerdict(t)
			t.ResumeState = store.Running
		}); err != nil {
			return err
		}
		auditVerdict()
		return nil
	}
	if err := e.update(ctx, task, func(t *store.Task) {
		applyVerdict(t)
		t.State = store.Running
	}); err != nil {
		return err
	}
	auditVerdict()
	return nil
}

const designTripSummaryLimit = 600

// Omit a component that quotes private input, so overlapping quotations
// cannot leave fragments exposed through sequential replacement.
func sanitizeVerdictComponent(text string, task *store.Task) string {
	normalized := safeAttentionReport(text)
	if normalized == "" {
		return ""
	}
	private := make([]string, 0, len(task.Steering)+1)
	if reply := safeAttentionReport(task.ReplyText); reply != "" {
		private = append(private, reply)
	}
	for _, entry := range task.Steering {
		if trimmed := safeAttentionReport(entry); trimmed != "" {
			private = append(private, trimmed)
		}
	}
	for _, entry := range private {
		if strings.Contains(normalized, entry) {
			return ""
		}
	}
	return summarizeExecutionError(normalized)
}

func designTripDigest(verdict *review.Verdict, task *store.Task) string {
	if s := sanitizeVerdictComponent(verdict.DecisionBrief, task); s != "" {
		return s
	}
	entries := make([]string, 0, len(verdict.Findings)+len(verdict.StructuredFindings))
	entries = append(entries, verdict.Findings...)
	for _, finding := range verdict.StructuredFindings {
		entries = append(entries, finding.Summary)
	}
	lines := make([]string, 0, 3)
	for _, entry := range entries {
		if len(lines) == 3 {
			break
		}
		if s := sanitizeVerdictComponent(entry, task); s != "" {
			lines = append(lines, "- "+s)
		}
	}
	if len(lines) > 0 {
		return strings.Join(lines, "\n")
	}
	if s := sanitizeVerdictComponent(verdict.Summary, task); s != "" {
		return s
	}
	return "审查说明包含人工内容或敏感信息，已整体省略。"
}

func designTripPrompt(trips int, verdict *review.Verdict, task *store.Task) string {
	digest := designTripDigest(verdict, task)
	if runes := []rune(digest); len(runes) > designTripSummaryLimit {
		digest = string(runes[:designTripSummaryLimit]) + "…"
	}
	return fmt.Sprintf("连续 %d 轮独立审查判定设计熔断（CHANGES_REQUIRED + DESIGN_TRIPPED），"+
		"已按配置提前暂停，等待人工决定。\n\n审查结论：\n%s\n\n"+
		"请回复设计修复方向或范围调整决定；回复后任务将回到开发阶段按答复继续。",
		trips, safeAttentionReport(digest))
}

func (e *Engine) runReviewer(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	head string, record store.Run, prompt string) (verdict *review.Verdict, raw string, runID int64, err error) {
	scratch, err := e.Worktrees.PrepareReview(ctx, ws, head)
	if err != nil {
		return nil, "", 0, err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, e.Worktrees.CleanupReview(cleanupCtx, ws, scratch))
	}()
	if err := e.setupWorktree(ctx, task, repo, scratch); err != nil || task.State != store.Reviewing {
		return nil, "", 0, err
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
		verdict, raw, runID = parsed, result.Text, run.ID
		run.Summary = safeAttentionReport(parsed.Summary)
		return nil
	})
	return verdict, raw, runID, err
}

func (e *Engine) afterReview(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace) error {
	if repo.MergePolicy == "manual" {
		return e.readyForApproval(ctx, task, nil)
	}
	pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return err
	}
	if _, err := e.waitForChecks(ctx, task, repo, ws, pr, task.ReviewedSHA, task.ReviewedBaseSHA); err != nil {
		if errors.Is(err, baseDriftHandled) {
			return nil
		}
		return err
	}
	return e.update(ctx, task, func(t *store.Task) { t.State = store.Merging })
}

func (e *Engine) waitForChecks(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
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
		if !matchesTaskPR(task, repo, pr, head) {
			return merge.PullRequest{}, merge.ErrStaleReview
		}
		if pr.State != "open" {
			return merge.PullRequest{}, fmt.Errorf("the PR is no longer open")
		}
		if base != "" && pr.BaseSHA != base {
			// The PR snapshot's base tip moved off the frozen baseline, e.g.
			// while polling CI. Classify authoritatively with Git before
			// rejecting an otherwise eligible PR: a confirmed advance is
			// drift; an ambiguous fetch stays a generic failure.
			latest, drifted, err := e.confirmBaseDrift(ctx, repo, ws, base)
			if err != nil {
				return merge.PullRequest{}, err
			}
			if drifted {
				if err := e.handleBaseDrift(ctx, task, repo, ws, base, latest); err != nil {
					return merge.PullRequest{}, err
				}
				return merge.PullRequest{}, baseDriftHandled
			}
			return merge.PullRequest{}, merge.ErrStaleReview
		}
		if pr.Conflicting {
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
