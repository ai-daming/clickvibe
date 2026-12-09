package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// issueReviewDigestSalt versions the fingerprint so a canonicalization
// change can never collide with a digest frozen under an older scheme.
const issueReviewDigestSalt = "clickvibe/issue-review-digest/v1\x00"

// issueACHeadingRe recognizes a valid atx heading (one to six "#" markers
// followed by whitespace) whose text mentions Acceptance Criteria in either
// language, at any Markdown heading level.
var issueACHeadingRe = regexp.MustCompile(`(?im)^#{1,6}[ \t][^\n]*(?:acceptance\s+criteria|验收标准)`)

// issueAtxHeadingRe recognizes any valid atx heading line that can close an
// Acceptance Criteria section.
var issueAtxHeadingRe = regexp.MustCompile(`^#{1,6}[ \t]`)

// issueCheckboxRe matches a task-list checkbox marker, keeping the list
// punctuation and brackets so only the status character is rewritten.
var issueCheckboxRe = regexp.MustCompile(`(?im)^(\s*(?:[-*+]|\d+[.)])\s+\[)[xX ](\])`)

// issueReviewDigest binds a reviewer verdict to the exact Issue contract
// snapshot. Line endings are canonicalized to LF and the edges are trimmed;
// when a recognizable Acceptance Criteria heading exists, checkbox statuses
// inside that section are normalized ([x]/[X]/[ ] all collapse to [ ]) so a
// pure status tick does not invalidate an otherwise unchanged contract.
// Bodies without a recognizable heading are hashed exactly (post
// canonicalization) — the conservative default. A version salt prefixes the
// hashed input so the fingerprint is deterministic and scheme-versioned.
func issueReviewDigest(body string) string {
	canonical := strings.ReplaceAll(body, "\r\n", "\n")
	canonical = strings.ReplaceAll(canonical, "\r", "\n")
	canonical = strings.TrimSpace(canonical)
	sum := sha256.Sum256([]byte(issueReviewDigestSalt + normalizeACCheckboxes(canonical)))
	return hex.EncodeToString(sum[:])
}

// normalizeACCheckboxes collapses checkbox statuses to "[ ]" inside the
// section introduced by a recognizable Acceptance Criteria heading, bounded
// by the next valid atx heading of the same or higher level. Only the status
// character inside a matched checkbox is rewritten; substantive text is
// preserved. Without such a heading the body is returned unchanged.
func normalizeACCheckboxes(body string) string {
	loc := issueACHeadingRe.FindStringIndex(body)
	if loc == nil {
		return body
	}
	level := headingLevel(body[loc[0]:loc[1]])
	lines := strings.SplitAfter(body, "\n")
	start := strings.Count(body[:loc[1]], "\n") + 1
	for i := start; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\n")
		trimmed := strings.TrimLeft(line, " \t")
		if issueAtxHeadingRe.MatchString(trimmed) && headingLevel(trimmed) <= level {
			break
		}
		lines[i] = issueCheckboxRe.ReplaceAllString(lines[i], "${1} ${2}")
	}
	return strings.Join(lines, "")
}

// headingLevel counts the leading Markdown heading markers.
func headingLevel(line string) int {
	i := 0
	for i < len(line) && line[i] == '#' {
		i++
	}
	return i
}

// validateReviewIssue confirms the freshly read issue is the same open,
// non-PR issue this task was admitted for, before its digest is compared.
func validateReviewIssue(live issue.Issue, task *store.Task, repo config.Repo) error {
	switch {
	case !strings.EqualFold(live.Repo, repo.Repo):
		return fmt.Errorf("issue read returned repository %q, want %q", live.Repo, repo.Repo)
	case live.Number != task.IssueNumber:
		return fmt.Errorf("issue read returned #%d, want #%d", live.Number, task.IssueNumber)
	case live.IsPullRequest:
		return fmt.Errorf("issue #%d is a pull request, not an issue", live.Number)
	case live.State != "open":
		return fmt.Errorf("issue #%d is %s, not open", live.Number, live.State)
	}
	return nil
}

// validateMergeReviewContract re-checks the frozen Issue contract digest
// before a merge acts on the reviewed candidate (#350). An empty digest
// means the task was admitted before contract binding existed: it passes
// with no remote reads. A matching digest passes. A stale digest redirects
// the task back to Reviewing — clearing the verdict SHAs and the digest but
// keeping the reviewed base — and reports false so the caller reruns the
// review against the new contract. It never writes remotely; failures
// return wrapped bounded adapter or store errors.
func (e *Engine) validateMergeReviewContract(ctx context.Context, task *store.Task, repo config.Repo) (bool, error) {
	return e.checkReviewContract(ctx, task, repo, nil, "", false, false)
}

func (e *Engine) validateLandingReview(ctx context.Context, task *store.Task, repo config.Repo,
	snapshot *merge.PullRequest, queueBase string, queueReplay bool,
) (bool, error) {
	return e.checkReviewContract(ctx, task, repo, snapshot, queueBase, true, queueReplay)
}

// validateReviewBeforeMergeApproval rechecks bound evidence before offering
// manual merge approval. The landing gate also checks unbound legacy verdicts.
func (e *Engine) validateReviewBeforeMergeApproval(ctx context.Context, task *store.Task, repo config.Repo, snapshot *merge.PullRequest) (bool, error) {
	if task.ReviewedIssueDigest == "" {
		return true, nil
	}
	return e.validateLandingReview(ctx, task, repo, snapshot, "", false)
}

func (e *Engine) checkReviewContract(ctx context.Context, task *store.Task, repo config.Repo,
	snapshot *merge.PullRequest, queueBase string, landing, queueReplay bool,
) (bool, error) {
	if task.ReviewedIssueDigest == "" && !landing {
		return true, nil
	}
	live, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return false, fmt.Errorf("merge review contract check: %w", err)
	}
	if task.ReviewedIssueDigest == "" {
		// Legacy approvals cannot prove that newly declared requirements
		// belonged to the review. Preserve the old path for Issues with
		// no machine-verifiable requirements.
		requirements := redactReviewRequirements(review.Requirements(live.Body))
		if len(requirements) == 0 {
			return true, nil
		}
		if err := validateReviewIssue(live, task, repo); err != nil {
			return false, err
		}
		return e.pauseLandingVerification(ctx, task, store.ReviewVerification{
			ReviewBinding: store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: task.ReviewedSHA,
				BaseSHA: task.ReviewedBaseSHA, BaseBranch: repo.BaseBranch, IssueDigest: issueReviewDigest(live.Body)},
			Requirements: review.EvaluateRequirements(requirements, task.ReviewedSHA, "", nil, nil),
		}, "Merge review evidence: the legacy verdict has no frozen Issue contract. Reply to the Lead to arrange a fresh review.", queueReplay)
	}

	if err := validateReviewIssue(live, task, repo); err != nil {
		return false, err
	}
	if issueReviewDigest(live.Body) == task.ReviewedIssueDigest {
		if !landing {
			return true, nil
		}
		requirements := review.Requirements(live.Body)
		if len(requirements) == 0 && task.ReviewReport != "" {
			return true, nil
		}
		if snapshot == nil {
			pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
			if err != nil {
				return false, fmt.Errorf("merge review evidence: read candidate PR: %w", err)
			}
			snapshot = &pr
		}
		return e.verifyLandingEvidence(ctx, task, repo, *snapshot, requirements, queueBase, queueReplay)
	}
	if queueReplay || task.PendingEffect != "" {
		return false, fmt.Errorf("merge review contract check: Issue changed since the recorded merge intent")
	}
	// Stale contract: the caller already verifies or gates the PR, so the
	// compare-and-set needs only the local reviewed identity, keeping the
	// stale gate independent of PR check read budgets.
	current, err := e.Store.UpdateTask(ctx, task.ID, task.State, func(t *store.Task) error {
		if t.ReviewedIssueDigest != task.ReviewedIssueDigest ||
			t.ReviewedSHA != task.ReviewedSHA ||
			t.ReviewedBaseSHA != task.ReviewedBaseSHA ||
			t.PRNumber != task.PRNumber ||
			t.Branch != task.Branch ||
			t.PendingEffect != "" {
			return store.ErrConflict
		}
		t.ReviewedSHA, t.ApprovedSHA = "", ""
		t.ReviewedIssueDigest = ""
		if t.State == store.Queued {
			t.ResumeState = store.Reviewing
		} else {
			t.State, t.ResumeState = store.Reviewing, ""
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("redirect to review after stale issue contract: %w", err)
	}
	*task = current
	return false, nil
}
