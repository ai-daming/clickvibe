package audit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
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
	PublishPRReview(context.Context, config.Repo, int, codehost.ChangeReviewRequest) (codehost.ChangeReviewResult, error)
}

var _ prReviewPublisher = (*github.Client)(nil)

// prReviewRejection is the narrow structural surface of the adapter's typed
// submission refusal (the agreed *github.PRReviewRejectionError): Rejection
// returns the proven HTTP status and the complete structured API diagnostic
// detail fields, never raw response or CLI stderr; an empty detail means the
// structured reason was unavailable.
type prReviewRejection interface {
	error
	Rejection() (status int, detail string)
}

// reviewRejectionOf resolves one write error to a proven submission refusal,
// reading the typed evidence with errors.As. An uncertain acknowledgement
// always takes precedence: whatever deterministic CLI evidence its chain
// carries, an uncertain outcome is unknown, never a proven POST rejection.
// A status without a proven positive value does not denote a refusal.
func reviewRejectionOf(err error) (status int, detail string, ok bool) {
	var uncertain *github.PRReviewUncertainError
	if errors.As(err, &uncertain) {
		return 0, "", false
	}
	var rejection prReviewRejection
	if !errors.As(err, &rejection) {
		return 0, "", false
	}
	status, detail = rejection.Rejection()
	if status <= 0 {
		return 0, "", false
	}
	return status, detail, true
}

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

// buildReviewMilestone is shared by both enqueue paths. Prose is judged by
// the stateless privacy policy before serializing.
func buildReviewMilestone(task store.Task, runID int64, round, pr int,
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
		return foldLine((Privacy{}).Text(text).String())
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
		safe := (Privacy{}).Text(finding)
		prose := foldLine(safe.String())
		if prose == "" {
			continue
		}
		var anchor *reviewAnchor
		if safe.Reason() == "" && len(verdict.FindingLocations) == len(verdict.Findings) {
			location := verdict.FindingLocations[i]
			if safeReviewPath(location.Path) && location.Line > 0 && location.Line <= maxAnchorLine {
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

func safeReviewPath(path string) bool {
	if len(path) > maxAnchorPathBytes || path == "." || !fs.ValidPath(path) || foldLine(path) != path {
		return false
	}
	safe := (Privacy{}).Text(path)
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

// prepareReview plans the review milestone's durable write stages: the
// native PR review first, then the companion issue comment that reports its
// outcome. Each stage is independently durable — one successful write is
// never repeated, and each stage's read-back targets its own surface, so a
// companion comment never confuses a review lookup or the other way around.
// A milestone without trusted evidence, a valid review decision, or a
// review-capable transport collapses to the single metadata status comment
// the single-shot dispatch posted.
func (p *Publisher) prepareReview(ctx context.Context, event store.AuditEvent, repo config.Repo, issue int, reconcile bool) []auditStage {
	marker := MarkerLine(event.TaskID, event.Kind, event.Key)
	if marker == "" || event.Round <= 0 || event.Key != fmt.Sprintf("review/run=%d", event.Round) {
		return nil
	}
	decision := decisionLabel(event.Decision)
	evidence, valid := readReviewEvidence(event)
	commentRead := func(ctx context.Context) (bool, error) {
		return p.readBackComment(ctx, repo, issue, marker)
	}
	if decision == "" || !valid {
		var status strings.Builder
		status.WriteString("🤖 ClickVibe — independent review\n\n")
		if decision != "" {
			fmt.Fprintf(&status, "Decision: %s\n", decision)
		}
		fmt.Fprintf(&status, "Reviewer run: %d\n\n%s\n", event.Round, marker)
		body := status.String()
		return []auditStage{{
			stage: store.AuditStageComment, phase: "post comment", readPhase: "audit comment read-back",
			write: func(ctx context.Context) error {
				return p.postStageComment(ctx, repo, issue, body, "post comment")
			},
			read: commentRead,
		}}
	}
	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", repo.Repo, evidence.PR)
	request := evidence.request(event.Round, decision, marker)
	if _, hasReview := p.github.(prReviewPublisher); !hasReview {
		// Issue-only transport: the review write surface does not exist, so
		// the milestone collapses to the status comment reporting it
		// unconfirmed — the single-shot dispatch's behavior, including its
		// one-time degraded-transport warning.
		body := fmt.Sprintf("🤖 ClickVibe — independent review\n\nDecision: %s (round %d)\nPR: %s\nReview publication could not be confirmed.\n\n%s\n",
			decision, evidence.Round, prURL, marker)
		return []auditStage{{
			stage: store.AuditStageComment, phase: "post comment", readPhase: "audit comment read-back", warns: true,
			write: func(ctx context.Context) error {
				p.warn("publish PR review", event.ID, FreshCause{Detail: "PR review transport is unavailable"})
				return p.postStageComment(ctx, repo, issue, body, "post comment")
			},
			read: commentRead,
		}}
	}
	// The fresh dispatch carries the review write's result to the companion;
	// reconciliation leaves it zero and the companion resolves the confirmed
	// state through its own read-back (reads run only during reconciliation).
	// A proven submission refusal rides the same channel as its curated
	// single-line refusal status; the refusal is terminal, so the companion
	// never reads the review back for it.
	var freshResult codehost.ChangeReviewResult
	var freshRefusal Safe
	statusText := func(ctx context.Context) (string, error) {
		if freshResult.ID > 0 {
			return fmt.Sprintf("Review: %s#pullrequestreview-%d\n", prURL, freshResult.ID), nil
		}
		if freshRefusal.String() != "" {
			return freshRefusal.Markdown() + "\n", nil
		}
		if reconcile {
			// A local attempt lookup failure keeps the companion pending or
			// deferred: posting the generic fallback would turn a local
			// read error into a misleading published-outcome claim.
			refusal, err := p.persistedReviewRefusal(ctx, event)
			if err != nil {
				return "", err
			}
			if refusal != "" {
				return escapeMarkdown(refusal) + "\n", nil
			}
			if lookup, err := p.readBackReview(ctx, repo, evidence.PR, evidence.Head, marker); err == nil && lookup.Found {
				return fmt.Sprintf("Review: %s#pullrequestreview-%d\n", prURL, lookup.ID), nil
			}
		}
		return "Review publication could not be confirmed.\n", nil
	}
	reviewStage := auditStage{
		stage: store.AuditStageReview, phase: "publish PR review", readPhase: "audit review read-back", warns: true,
		write: func(ctx context.Context) error {
			result, err := p.submitPRReview(ctx, event.ID, repo, evidence.PR, request)
			freshResult = result
			if err != nil {
				if _, _, refused := reviewRejectionOf(err); refused {
					// The structured detail is judged in full by the audit
					// redaction policy before bounding and escaping, and the
					// same curated line is what the stage persists.
					freshRefusal = (Privacy{}).Diagnostic(err)
				}
				return err
			}
			if result.ID <= 0 {
				// An ambiguous successful-looking acknowledgement: never
				// trusted, the stage defers to its marker read-back.
				return FreshCause{Detail: "PR review response is missing a positive ID"}
			}
			return nil
		},
		read: func(ctx context.Context) (bool, error) {
			lookup, err := p.readBackReview(ctx, repo, evidence.PR, evidence.Head, marker)
			if err != nil {
				return false, err
			}
			return lookup.Found, nil
		},
	}
	commentStage := auditStage{
		stage: store.AuditStageComment, phase: "post review status to issue", readPhase: "audit comment read-back",
		write: func(ctx context.Context) error {
			status, err := statusText(ctx)
			if err != nil {
				return err
			}
			body := fmt.Sprintf("🤖 ClickVibe — independent review\n\nDecision: %s (round %d)\nPR: %s\n%s\n\n%s\n",
				decision, evidence.Round, prURL, status, marker)
			return p.postStageComment(ctx, repo, issue, body, "post review status to issue")
		},
		read: commentRead,
	}
	return []auditStage{reviewStage, commentStage}
}

func (p *Publisher) warnPRReview(phase string, id int64, err error) {
	if status, _, refused := reviewRejectionOf(err); refused {
		// A proven refusal names its phase and HTTP status; the structured
		// detail renders through the same redaction policy the stage
		// persists, so the log line never carries raw response evidence.
		cause := (Privacy{}).Diagnostic(err)
		p.logger.Warn("audit delivery failed", "phase", phase, "event", id,
			"cause", cause.String(), "withheld", cause.Reason(), "http_status", status)
		return
	}
	var uncertain *github.PRReviewUncertainError
	if !errors.As(err, &uncertain) {
		p.warn(phase, id, err)
		return
	}
	cause := (Privacy{}).Diagnostic(uncertain.WriteCause())
	outcome, readErr := uncertain.Reconciliation()
	reconciliation := (Privacy{}).Diagnostic(FreshCause{Detail: outcome})
	detail, withheld := reconciliation.String(), reconciliation.Reason()
	if readErr != nil {
		read := (Privacy{}).Diagnostic(readErr)
		detail = bound(detail+": "+read.String(), maxCauseRunes)
		if withheld == "" {
			withheld = read.Reason()
		}
	}
	p.logger.Warn("audit delivery failed", "phase", phase, "event", id, "cause", cause.String(),
		"withheld", cause.Reason(), "reconciliation", detail, "reconciliation_withheld", withheld)
}

// persistedReviewRefusal projects the curated refusal diagnostic a previous
// process persisted when it refused the review stage, so a restarted
// companion keeps the definite-refusal status instead of degrading to an
// unknown acknowledgement. Provenance requires the dedicated inherited
// refusal phase AND the exact curated envelope this publisher renders for a
// typed submission refusal: the fixed prefix, the proven 4xx HTTP status and
// one already redacted, bounded reason. A legacy refusal, a read-back
// failure, or a conflicting-evidence refusal never matches, so a restart
// cannot elevate any of them to a proven POST denial by guessing from a
// phase or an HTTP token; an empty result defers the outcome question to the
// review read-back, which only reconciliation runs. A local attempt lookup
// error is returned so the companion stage stays pending/deferred instead of
// posting a misleading fallback status.
func (p *Publisher) persistedReviewRefusal(ctx context.Context, event store.AuditEvent) (string, error) {
	rows, err := p.store.AuditAttemptsFor(ctx, event.TaskID, event.Key)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.Stage != store.AuditStageReview || row.State != store.AuditAttemptRefused {
			continue
		}
		if row.Phase != reviewRefusalPhase {
			return "", nil
		}
		cause := foldLine(row.Cause)
		if !exactReviewRefusalEnvelope(cause) {
			return "", nil
		}
		return bound(cause, maxCauseRunes), nil
	}
	return "", nil
}

// refusalPhase keeps the dedicated refusal provenance phase only for a
// review write stage terminated by a proven typed submission rejection; a
// deterministic read-back conflict or legacy failure keeps the generic
// stage/read phase.
func refusalPhase(st auditStage, cause error) string {
	if st.stage == store.AuditStageReview {
		if _, _, rejected := reviewRejectionOf(cause); rejected {
			return reviewRefusalPhase
		}
	}
	return st.phase
}

func (e reviewEvidence) request(runID int64, decision, marker string) codehost.ChangeReviewRequest {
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
	request := codehost.ChangeReviewRequest{
		Head: strings.ToLower(e.Head), Event: action, Body: body.String(), Marker: marker,
	}
	for i, finding := range e.Findings {
		rendered := prose(finding)
		if rendered == "" {
			continue
		}
		out := codehost.ChangeReviewFinding{Body: "**Finding:** " + rendered}
		if i < len(e.Anchors) && e.Anchors[i] != nil {
			out.Path, out.Line = e.Anchors[i].Path, e.Anchors[i].Line
		}
		request.Findings = append(request.Findings, out)
	}
	return request
}
