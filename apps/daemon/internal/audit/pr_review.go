package audit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	// The adapter budgets individual revision, patch, submission and
	// reconciliation operations. Issue status has its own timeout.
	reviewTimeout = 2 * time.Minute

	// Folded text and unchanged paths have at most 2x JSON escaping.
	// Together these limits leave room within maxEvidence for metadata,
	// JSON structure and the truncation suffixes added by bound.
	maxSummary          = 140
	maxFindings         = 5
	maxDetail           = 450
	maxAnchorPathBytes  = 144
	maxAnchorLine       = 1_000_000_000
	maxVerification     = 3
	maxVerificationLine = 100
)

type prReviewPublisher interface {
	PublishPRReview(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error)
}

var _ prReviewPublisher = (*github.Client)(nil)

// reviewEvidence preserves the previous schema, with optional anchors
// aligned with Findings. Round is the logical round presented to readers.
// AuditEvent.Round is the actual reviewer run ID.
type reviewEvidence struct {
	Round        int             `json:"round"`
	PR           int             `json:"pr"`
	Head         string          `json:"head"`
	Summary      string          `json:"summary,omitempty"`
	Findings     []string        `json:"findings,omitempty"`
	Details      []string        `json:"details,omitempty"`
	Anchors      []*reviewAnchor `json:"anchors,omitempty"`
	Verification []string        `json:"verification,omitempty"`
}

type reviewAnchor struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// buildReviewMilestone is shared by both enqueue paths. Both build privacy
// from the latest persisted task and reply history before serializing prose.
func buildReviewMilestone(privacy *Privacy, task store.Task, runID int64, round, pr int,
	head string, verdict review.Verdict) (store.AuditEvent, error) {
	if err := validateTarget(task); err != nil {
		return store.AuditEvent{}, err
	}
	if runID <= 0 || round <= 0 || pr <= 0 || !headPattern.MatchString(head) || decisionLabel(verdict.Decision) == "" {
		return store.AuditEvent{}, errors.New("invalid audit review metadata")
	}
	event := store.AuditEvent{
		TaskID: task.ID, Kind: store.AuditReview, Key: fmt.Sprintf("review/run=%d", runID),
		Round: runID, Decision: verdict.Decision,
	}
	safeLine := func(text string) string {
		return foldLine(privacy.Text(text).String())
	}
	summary, brief := safeLine(verdict.Summary), safeLine(verdict.DecisionBrief)
	if brief == "" {
		brief = summary
	}
	evidence := reviewEvidence{Round: round, PR: pr, Head: strings.ToLower(head), Summary: bound(brief, maxSummary)}
	if summary != "" && summary != evidence.Summary {
		evidence.Details = []string{bound(summary, maxDetail)}
	} else if brief != evidence.Summary {
		evidence.Details = []string{bound(brief, maxDetail)}
	}

	// Prefer findings from the native protocol, which can carry a location.
	// A corresponding structured entry contributes no second copy.
	native := make(map[string]bool)
	for i, finding := range verdict.Findings {
		if len(evidence.Findings) == maxFindings {
			break
		}
		safe := privacy.Text(finding)
		prose := foldLine(safe.String())
		if prose == "" {
			continue
		}
		var anchor *reviewAnchor
		if safe.Reason() == "" && len(verdict.FindingLocations) == len(verdict.Findings) {
			location := verdict.FindingLocations[i]
			if safeReviewPath(privacy, location.Path) && location.Line > 0 && location.Line <= maxAnchorLine {
				anchor = &reviewAnchor{Path: location.Path, Line: location.Line}
			}
		}
		evidence.Findings = append(evidence.Findings, bound(prose, maxDetail))
		evidence.Anchors = append(evidence.Anchors, anchor)
		native[foldLine(finding)] = true
	}
	for _, finding := range verdict.StructuredFindings {
		if len(evidence.Findings) == maxFindings {
			break
		}
		if native[foldLine(finding.Summary)] {
			continue
		}
		if prose := safeLine(finding.Summary); prose != "" {
			evidence.Findings = append(evidence.Findings, bound(prose, maxDetail))
		}
	}
	// A trailing unanchored finding needs no corresponding JSON entry.
	for len(evidence.Anchors) > 0 && evidence.Anchors[len(evidence.Anchors)-1] == nil {
		evidence.Anchors = evidence.Anchors[:len(evidence.Anchors)-1]
	}
	for _, entry := range verdict.Verification {
		if len(evidence.Verification) == maxVerification {
			break
		}
		if prose := safeLine(entry); prose != "" {
			evidence.Verification = append(evidence.Verification, bound(prose, maxVerificationLine))
		}
	}
	return encodeEvidence(event, evidence)
}

func safeReviewPath(privacy *Privacy, path string) bool {
	if len(path) > maxAnchorPathBytes || path == "." || !fs.ValidPath(path) || foldLine(path) != path {
		return false
	}
	safe := privacy.Text(path)
	return safe.Reason() == "" && safe.String() == path
}

func readReviewEvidence(event store.AuditEvent) (reviewEvidence, bool) {
	var evidence reviewEvidence
	if !decodeEvidence(event, &evidence) {
		return reviewEvidence{}, false
	}
	return evidence, evidence.Round > 0 && evidence.PR > 0 && headPattern.MatchString(evidence.Head) &&
		len(evidence.Findings) <= maxFindings && len(evidence.Details) <= maxFindings+1 &&
		len(evidence.Anchors) <= len(evidence.Findings) && len(evidence.Verification) <= maxVerification
}

func (p *Publisher) prepareReview(ctx context.Context, event store.AuditEvent, repo config.Repo, issue int, privacy *Privacy) func() {
	marker := MarkerLine(event.TaskID, event.Kind, event.Key)
	if marker == "" || event.Round <= 0 || event.Key != fmt.Sprintf("review/run=%d", event.Round) {
		return nil
	}
	decision := decisionLabel(event.Decision)
	evidence, valid := readReviewEvidence(event)
	if decision == "" || !valid {
		var status strings.Builder
		status.WriteString("🤖 ClickVibe — independent review\n\n")
		if decision != "" {
			fmt.Fprintf(&status, "Decision: %s\n", decision)
		}
		fmt.Fprintf(&status, "Reviewer run: %d\n\n%s\n", event.Round, marker)
		return func() { p.postIssue(ctx, event.ID, repo, issue, status.String(), privacy, "post comment") }
	}
	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", repo.Repo, evidence.PR)
	request := evidence.request(event.Round, decision, marker)
	return func() {
		result := p.publishPRReview(ctx, event.ID, repo, evidence.PR, request, privacy)
		if ctx.Err() != nil {
			return
		}
		status := "Review publication could not be confirmed."
		if result.ID > 0 {
			status = fmt.Sprintf("Review: %s#pullrequestreview-%d", prURL, result.ID)
		}
		body := fmt.Sprintf("🤖 ClickVibe — independent review\n\nDecision: %s (round %d)\nPR: %s\n%s\n\n%s\n",
			decision, evidence.Round, prURL, status, marker)
		p.postIssue(ctx, event.ID, repo, issue, body, privacy, "post review status to issue")
	}
}

func (p *Publisher) publishPRReview(ctx context.Context, id int64, repo config.Repo, pr int, request github.PRReviewRequest, privacy *Privacy) github.PRReviewResult {
	const phase = "publish PR review"
	transport, ok := p.github.(prReviewPublisher)
	if !ok {
		p.warn(phase, id, privacy, FreshCause{Detail: "PR review transport is unavailable"})
		return github.PRReviewResult{}
	}
	reviewCtx, cancel := context.WithTimeout(ctx, reviewTimeout)
	defer cancel()
	result, err := transport.PublishPRReview(reviewCtx, repo, pr, request)
	if err != nil {
		p.warnPRReview(phase, id, privacy, err)
		return github.PRReviewResult{}
	}
	if result.ID <= 0 {
		p.warn(phase, id, privacy, FreshCause{Detail: "PR review response is missing a positive ID"})
		return github.PRReviewResult{}
	}
	if result.Note != nil {
		p.warn("publish PR review with fallback or reconciliation", id, privacy, result.Note)
	}
	return result
}

func (p *Publisher) warnPRReview(phase string, id int64, privacy *Privacy, err error) {
	var uncertain *github.PRReviewUncertainError
	if !errors.As(err, &uncertain) {
		p.warn(phase, id, privacy, err)
		return
	}
	cause := privacy.Diagnostic(uncertain.WriteCause())
	outcome, readErr := uncertain.Reconciliation()
	reconciliation := privacy.Diagnostic(FreshCause{Detail: outcome})
	detail, withheld := reconciliation.String(), reconciliation.Reason()
	if readErr != nil {
		read := privacy.Diagnostic(readErr)
		detail = bound(detail+": "+read.String(), maxCauseRunes)
		if withheld == "" {
			withheld = read.Reason()
		}
	}
	p.logger.Warn("audit delivery failed", "phase", phase, "event", id, "cause", cause.String(),
		"withheld", cause.Reason(), "reconciliation", detail, "reconciliation_withheld", withheld)
}

func (e reviewEvidence) request(runID int64, decision, marker string) github.PRReviewRequest {
	var body strings.Builder
	fmt.Fprintf(&body, "🤖 ClickVibe — independent review\n\nDecision: %s (round %d)\nReviewed HEAD: %s\nReviewer run: %d\n",
		decision, e.Round, e.Head, runID)
	prose := func(text string) string {
		// Neutralize tilde fences as well as HTML, mentions and backtick fences.
		return strings.ReplaceAll(escapeMarkdown(foldLine(text)), "~", "&#126;")
	}
	if e.Summary != "" {
		fmt.Fprintf(&body, "\n**Summary:** %s\n", prose(e.Summary))
	}
	if len(e.Details) != 0 {
		body.WriteString("\n**Engineering evidence**\n")
		for _, detail := range e.Details {
			fmt.Fprintf(&body, "- %s\n", prose(detail))
		}
	}
	if len(e.Verification) != 0 {
		body.WriteString("\n**Verification**\n")
		for _, entry := range e.Verification {
			fmt.Fprintf(&body, "- %s\n", prose(entry))
		}
	}
	action := decision
	if decision == "WAIT" {
		action = "COMMENT"
	}
	request := github.PRReviewRequest{
		Head: strings.ToLower(e.Head), Event: action, Body: body.String(), Marker: marker,
	}
	for i, finding := range e.Findings {
		rendered := prose(finding)
		if rendered == "" {
			continue
		}
		out := github.PRReviewFinding{Body: "**Finding:** " + rendered}
		if i < len(e.Anchors) && e.Anchors[i] != nil {
			out.Path, out.Line = e.Anchors[i].Path, e.Anchors[i].Line
		}
		request.Findings = append(request.Findings, out)
	}
	return request
}
