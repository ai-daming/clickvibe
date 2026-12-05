package runner

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// errDrainYield marks a stage-drain yield taken at a safe CI polling
// iteration boundary: no durable state was written, so the caller parks the
// task with its review state preserved.
var errDrainYield = errors.New("stage drain: yielding at CI iteration boundary")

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
		if repo.MergePolicy == "manual" {
			return e.finishApprovedReview(ctx, task, repo, ws, pr)
		}
		return e.afterReview(ctx, task, repo, ws)
	}
	// The reviewer protocol requires live green gates at the frozen baseline.
	// Wait for CI here so its pending status does not trigger Lead rework.
	// Stage drain may yield only here: the verdict is not yet recorded.
	pr, err = e.waitForChecks(ctx, task, repo, ws, pr, head, frozen, true)
	if err != nil {
		switch {
		case errors.Is(err, baseDriftHandled):
			return nil
		case errors.Is(err, errDrainYield):
			return e.parkAndStop(ctx, task)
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
	if e.Detached != nil {
		// The detached path owns the scratch checkout until the post-review
		// gates completed and the outcome is durable.
		return e.reviewDetached(ctx, task, repo, ws, head, frozen, prDigest(pr.Title, pr.Body),
			record, reviewerPrompt(skill, issue, pr, execution, *task, diff))
	}
	verdict, reviewText, runID, err := e.runReviewer(ctx, task, repo, ws, head, record,
		reviewerPrompt(skill, issue, pr, execution, *task, diff))
	if err != nil || task.State != store.Reviewing {
		return err
	}
	// The PR title/body digest binds the verdict to the exact snapshot the
	// reviewer saw, so a resume validates against the same frozen text.
	return e.completeReview(ctx, task, repo, ws, head, frozen, prDigest(pr.Title, pr.Body), verdict, reviewText, runID)
}

// completeReview is the shared post-review path for fresh direct turns and
// resumed detached turns. It restores the original gate ordering: the
// candidate is revalidated against the exact frozen digest, the true latest
// Git base is confirmed for every approval, and green CI is awaited BEFORE
// any verdict or ReadyToMerge state is written, so a detached resume applies
// the same gates as a fresh direct turn.
func (e *Engine) completeReview(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	head, frozen, digest string, verdict *review.Verdict, reviewText string, runID ...int64,
) error {
	latest, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return err
	}
	local, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	if local != head || !matchesTaskPR(task, repo, latest, head) || latest.State != "open" ||
		prDigest(latest.Title, latest.Body) != digest {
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
	if verdict.Decision == review.Approve {
		// APPROVE Gate: pass the latest PR snapshot, not the pre-review pr,
		// so CI pending/failure observed after the reviewer turn is honored.
		// The verdict is not durable yet, so this wait never yields to a
		// stage drain; finishing it records the verdict or fails loudly.
		checked, err := e.waitForChecks(ctx, task, repo, ws, latest, head, frozen, false)
		if err != nil {
			if errors.Is(err, baseDriftHandled) {
				return nil
			}
			return err
		}
		if prDigest(checked.Title, checked.Body) != digest {
			return fmt.Errorf("PR title or body changed while verifying required checks")
		}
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
	round := task.ReviewRounds + 1
	var state, kind, prompt, resume string
	switch {
	case verdict.Decision == review.Wait:
		state, kind, prompt, resume = store.NeedsInput, "needs_input",
			"审查遇到需要人工处理的阻断。处理后回复即可重新审查。\n\n"+reviewAttentionContent(verdict, task), store.Reviewing
	case verdict.Decision == review.Approve && repo.MergePolicy == "manual":
		state, kind, prompt = store.ReadyToMerge, "ready_to_merge", readyToMergePrompt(task)
	case verdict.Decision == review.Approve:
		state = task.State
	case round >= repo.MaxReviewRounds:
		state, kind, prompt, resume = store.NeedsInput, "needs_input",
			"达到配置的审查轮次上限。请确认如何处理以下审查发现。\n\n"+reviewAttentionContent(verdict, task), store.Running
	// A zero limit disables early escalation.
	case repo.MaxConsecutiveDesignTrips > 0 && designTrip &&
		task.ConsecutiveDesignTrips+1 >= repo.MaxConsecutiveDesignTrips:
		state, kind, prompt, resume = store.NeedsInput, "needs_input",
			designTripPrompt(task.ConsecutiveDesignTrips+1, verdict, task), store.Running
	default:
		state = store.Running
	}
	// The accepted verdict and its review milestone commit in ONE transaction
	// (issue #224), so a hard interruption can no longer lose the audit; an
	// isolated enqueue failure keeps the verdict and settles postcommit.
	milestone := func(ctx context.Context, tx *store.Tx, current *store.Task) error {
		if len(runID) == 0 {
			return nil
		}
		return audit.EnqueueReviewTx(ctx, tx, *current, runID[0], round, current.PRNumber, head, *verdict)
	}
	err = e.commitTaskTx(ctx, task, state, kind, prompt, nil, func(t *store.Task) {
		applyVerdict(t)
		if resume != "" {
			t.ResumeState = resume
		}
	}, milestone)
	if err != nil {
		return err
	}
	if verdict.Decision == review.Approve && repo.MergePolicy != "manual" {
		return e.afterReview(ctx, task, repo, ws)
	}
	return nil
}

// enqueueReview is the best-effort legacy replay entry repairing milestones
// for verdicts committed before the verdict transaction existed or whose
// isolated enqueue failed; the store skips queued or claimed markers.
func (e *Engine) enqueueReview(ctx context.Context, task store.Task, runID int64, round int, head string, verdict review.Verdict) {
	if e.Publisher == nil {
		return
	}
	e.enqueueAudit(ctx, task, "review", func(ctx context.Context) error {
		return e.Publisher.EnqueueReview(ctx, task, runID, round, task.PRNumber, head, verdict)
	})
}

const designTripSummaryLimit = 600

// suppressPrivateComponent reports whether normalized text quotes the
// current task reply or steering verbatim; whole-component suppression keeps
// overlapping quotations from leaving fragments exposed.
func suppressPrivateComponent(normalized string, task *store.Task) bool {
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
			return true
		}
	}
	return false
}

// Omit a component that quotes private input, so overlapping quotations
// cannot leave fragments exposed through sequential replacement.
func sanitizeVerdictComponent(text string, task *store.Task) string {
	normalized := safeAttentionReport(text)
	if normalized == "" || suppressPrivateComponent(normalized, task) {
		return ""
	}
	return summarizeExecutionError(normalized)
}

// Bounds for the shared review needs_input content (#233), strict with the
// ellipsis included, so the full prompt fits Feishu's 2600-rune main block:
// separate space for the brief and findings keeps room for blocking details.
const (
	reviewBriefLimit    = 800
	reviewFindingLimit  = 400
	reviewFindingsLimit = 1600
	reviewSummaryLimit  = 1800
	// Shortest useful partial entry kept when the findings budget is full.
	reviewFindingPartialMin = 16
)

// reviewAttentionFallback keeps the needs_input prompt informative when the
// verdict carries no usable detail.
const reviewAttentionFallback = "审查结论未提供可用的明细内容，请回复本轮审查的处理决定。"

// clampMarkdownText bounds sanitized text on rune boundaries (ellipsis
// included in the limit) while keeping its Markdown structure intact.
func clampMarkdownText(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return text
}

// Check private quotations in normalized text and redact credentials in the
// original, where the redactor can still detect control-obscured credentials.
// The result stays untruncated so appendix boundaries and finding labels are
// derived from the full component; callers bound what they render.
func sanitizeAttentionComponent(text string, task *store.Task) string {
	normalized := strings.TrimSpace(safeAttentionReport(text))
	if normalized == "" || suppressPrivateComponent(normalized, task) {
		return ""
	}
	return strings.TrimSpace(safeAttentionReport(github.RedactDiagnostic(text)))
}

// The Feishu bridge splits needs_input bodies at this exact headed appendix
// marker (optional B. part) outside code fences; the daemon strips the same
// boundary from the decision brief so references and rendering come from the
// main body only.
var (
	attentionAppendixHeading = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(?:B\.[ \t]*)?技术证据附录(?:[ \t]+#+)?[ \t]*$`)
	attentionCodeFence       = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
)

// stripAttentionAppendix returns the main body before a clearly headed
// 技术证据附录 appendix, ignoring markers inside fenced code examples.
func stripAttentionAppendix(text string) string {
	var fence string
	for rest := text; rest != ""; {
		line, next, _ := strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		marker := attentionCodeFence.FindStringSubmatch(line)
		switch {
		case fence != "":
			// A closing fence must use the opener's character, have at least
			// as many markers, and carry only trailing whitespace.
			if marker != nil && strings.HasPrefix(marker[1], fence) && strings.Trim(marker[2], " \t") == "" {
				fence = ""
			}
		case marker != nil:
			// Backtick info strings cannot contain backticks.
			if marker[1][0] == '~' || !strings.ContainsRune(marker[2], '`') {
				fence = marker[1]
			}
		case attentionAppendixHeading.MatchString(line):
			return strings.TrimSpace(text[:len(text)-len(rest)])
		}
		rest = next
	}
	return strings.TrimSpace(text)
}

var (
	reviewFindingReference = regexp.MustCompile(`\bF[0-9]+\b`)
	reviewFindingLabel     = regexp.MustCompile(`^F[0-9]+\b`)
)

// A leading label identifies the entry. An ID mentioned later in its prose
// may refer to a different finding.
func reviewFindingID(text string) string {
	return reviewFindingLabel.FindString(strings.TrimLeft(text, " \t#*-+_[`("))
}

func reviewFindingsSection(verdict *review.Verdict, task *store.Task, brief string) string {
	refs := make(map[string]bool)
	for _, id := range reviewFindingReference.FindAllString(brief, -1) {
		refs[id] = true
	}

	type findingEntry struct {
		text     string
		priority int
	}
	var entries []findingEntry
	seen := make(map[string]bool)
	add := func(text, id string, blocking bool) {
		// References take precedence, with blockers first within each group.
		priority := 0
		if refs[id] {
			priority += 2
		}
		if blocking {
			priority++
		}
		entries = append(entries, findingEntry{text: "- " + clampMarkdownText(text, reviewFindingLimit), priority: priority})
		seen[id] = true
	}

	for _, finding := range verdict.StructuredFindings {
		if text := sanitizeAttentionComponent(finding.Summary, task); text != "" {
			blocking := finding.Blocking || strings.EqualFold(strings.TrimSpace(finding.Severity), "CRITICAL")
			add(text, reviewFindingID(text), blocking)
		}
	}
	// Keep the full legacy list when structured text is unavailable. Otherwise
	// only supplement referenced IDs that have no usable structured entry.
	hasStructured := len(entries) > 0
	for _, finding := range verdict.Findings {
		text := sanitizeAttentionComponent(finding, task)
		if text == "" {
			continue
		}
		id := reviewFindingID(text)
		if !hasStructured || (refs[id] && !seen[id]) {
			add(text, id, false)
		}
	}

	slices.SortStableFunc(entries, func(a, b findingEntry) int {
		return b.priority - a.priority
	})
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, entry.text)
	}
	return boundFindingsList(lines, reviewFindingsLimit)
}

// boundFindingsList joins one Markdown entry per line inside the strict
// budget: complete entries first in the given order, then one truncated
// tail entry while space for a useful partial remains.
func boundFindingsList(entries []string, limit int) string {
	var kept []string
	used := 0
	for _, entry := range entries {
		if used > 0 {
			used++ // line separator
		}
		remaining := limit - used
		if remaining <= 0 {
			break
		}
		if runes := len([]rune(entry)); runes <= remaining {
			kept = append(kept, entry)
			used += runes
			continue
		}
		if remaining >= reviewFindingPartialMin {
			kept = append(kept, clampMarkdownText(entry, remaining))
		}
		break
	}
	return strings.Join(kept, "\n")
}

// reviewAttentionContent is the shared human-facing body for both review
// needs_input outlets (verdict WAIT and max_review_rounds): the decision
// brief first, then the finding list, each independently sanitized and
// bounded. The Summary appendix is suppressed while the brief or findings
// carry useful content; with nothing usable left it falls back to the
// sanitized Summary and finally to a fixed informative line.
func reviewAttentionContent(verdict *review.Verdict, task *store.Task) string {
	brief := sanitizeAttentionComponent(verdict.DecisionBrief, task)
	mainBrief := stripAttentionAppendix(brief)
	if findings := reviewFindingsSection(verdict, task, mainBrief); findings != "" {
		if mainBrief == "" {
			return findings
		}
		return clampMarkdownText(mainBrief, reviewBriefLimit) + "\n\n" + findings
	}
	if brief != "" {
		return clampMarkdownText(brief, reviewBriefLimit)
	}
	if summary := sanitizeAttentionComponent(verdict.Summary, task); summary != "" {
		return clampMarkdownText(summary, reviewSummaryLimit)
	}
	return reviewAttentionFallback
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
		verdict, raw = parsed, result.Text
		runID = run.ID
		run.Summary = safeAttentionReport(parsed.Summary)
		return nil
	})
	return verdict, raw, runID, err
}

func (e *Engine) afterReview(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace) error {
	if repo.MergePolicy == "manual" {
		// The detached resume already proved this exact approved outcome.
		// Persisting that verdict required green CI for its frozen candidate.
		return e.readyForApproval(ctx, task, func(t *store.Task) { t.CIRepairRounds = 0 })
	}
	pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return err
	}
	return e.finishApprovedReview(ctx, task, repo, ws, pr)
}

// finishApprovedReview runs the remaining approval gates after the verdict
// is durable. The approved verdict (ReviewedSHA/ReviewReport) allows a stage
// drain to yield here without re-running the reviewer.
func (e *Engine) finishApprovedReview(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, pr merge.PullRequest,
) error {
	if _, err := e.waitForChecks(ctx, task, repo, ws, pr, task.ReviewedSHA, task.ReviewedBaseSHA, true); err != nil {
		switch {
		case errors.Is(err, baseDriftHandled):
			return nil
		case errors.Is(err, errDrainYield):
			return e.parkAndStop(ctx, task)
		}
		return err
	}
	if repo.MergePolicy == "manual" {
		return e.readyForApproval(ctx, task, nil)
	}
	return e.update(ctx, task, func(t *store.Task) { t.State = store.Merging })
}

func (e *Engine) waitForChecks(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	pr merge.PullRequest, head, base string, yieldOnDrain bool) (merge.PullRequest, error) {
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
			if err := e.resetCIRepair(ctx, task); err != nil {
				return merge.PullRequest{}, err
			}
			return pr, nil
		}
		if !pr.ChecksPending {
			return merge.PullRequest{}, &ciFailure{workspace: ws, prNumber: pr.Number,
				head: github.SummarizeDiagnostic(pr.HeadSHA), summary: failingCheckSummary(pr)}
		}
		// Only an opt-in boundary may yield to a stage drain; the caller
		// enables it where the review state is durable, preserving it so the
		// next dispatch continues from the same frozen baseline.
		if yieldOnDrain && e.drainStage(ctx) {
			return merge.PullRequest{}, errDrainYield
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
