package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
)

type PRReviewRequest struct {
	Head, Event, Body, Marker string
	Findings                  []PRReviewFinding
}

type PRReviewFinding struct {
	Path string
	Line int
	Body string
}

type PRReviewResult struct {
	ID   int64
	Note error
}

const (
	prReviewHistorical = "The pull request head has changed. This review is a comment on the reviewed commit."
	prReviewRestricted = "GitHub did not allow the requested review action. The original verdict is recorded in this comment."
	prReviewReadTime   = 15 * time.Second
	prReviewWriteTime  = 15 * time.Second
	prReviewPageSize   = 100
	prReviewMaxPages   = 10
)

type prReviewRef struct {
	SHA string `json:"sha"`
}

type prReviewSnapshot struct {
	Head prReviewRef `json:"head"`
	Base prReviewRef `json:"base"`
}

type prReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

type prReviewPayload struct {
	Commit   string            `json:"commit_id"`
	Event    string            `json:"event"`
	Body     string            `json:"body"`
	Comments []prReviewComment `json:"comments,omitempty"`
}

type prReviewResponse struct {
	ID     int64  `json:"id"`
	Commit string `json:"commit_id"`
	State  string `json:"state"`
	Body   string `json:"body"`
}

// PublishPRReview publishes a review tied to the explicitly reviewed commit.
// An uncertain write is reconciled by reading reviews and is never replayed.
func (c *Client) PublishPRReview(ctx context.Context, repo config.Repo, pr int, request PRReviewRequest) (PRReviewResult, error) {
	if !validRepo(repo.Repo) || pr <= 0 || !merge.ValidCommitOID(request.Head) {
		return PRReviewResult{}, errors.New("prepare PR review: a configured repository, positive PR number and full reviewed commit SHA are required")
	}
	switch request.Event {
	case "APPROVE", "REQUEST_CHANGES", "COMMENT":
	default:
		return PRReviewResult{}, errors.New("prepare PR review: invalid review event")
	}
	if request.Marker == "" || strings.TrimSpace(request.Marker) != request.Marker ||
		strings.ContainsAny(request.Marker, "\u2028\u2029") ||
		strings.ContainsFunc(request.Marker, unicode.IsControl) || !utf8.ValidString(request.Marker) {
		return PRReviewResult{}, errors.New("prepare PR review: a single-line audit marker is required")
	}

	prPath := fmt.Sprintf("repos/%s/pulls/%d", repoSlug(repo), pr)
	snapshot, err := c.readPRReviewSnapshot(ctx, repo, prPath)
	if err != nil {
		return PRReviewResult{}, err
	}
	var anchors map[string]map[int]bool
	var note error
	if snapshot.Head.SHA == request.Head && hasPRReviewAnchor(request.Findings) {
		anchors, note = c.readPRReviewAnchors(ctx, repo, prPath, request.Findings)
		rechecked, err := c.readPRReviewSnapshot(ctx, repo, prPath)
		if err != nil {
			return PRReviewResult{}, fmt.Errorf("recheck PR revision before submission: %w", err)
		}
		if rechecked != snapshot || !merge.ValidCommitOID(snapshot.Base.SHA) {
			anchors = nil
		}
		snapshot = rechecked
	}

	event, reason := request.Event, ""
	if snapshot.Head.SHA != request.Head {
		event, reason = "COMMENT", prReviewHistorical
	}
	reviewsPath := prPath + "/reviews"
	payload := buildPRReviewPayload(request, event, reason, anchors)
	result, restricted, err := c.createPRReview(ctx, repo, reviewsPath, payload, request.Marker)
	if restricted {
		note = combinePRReviewCauses(err, note)
		var fallbackAnchors map[string]map[int]bool
		if len(payload.Comments) > 0 {
			var recheckErr error
			fallbackAnchors, recheckErr = c.recheckPRReviewAnchors(ctx, repo, prPath, snapshot, request.Findings, anchors)
			note = combinePRReviewCauses(note, recheckErr)
		}
		payload = buildPRReviewPayload(request, "COMMENT", prReviewRestricted, fallbackAnchors)
		result, _, err = c.createPRReview(ctx, repo, reviewsPath, payload, request.Marker)
	}
	if err != nil {
		return PRReviewResult{}, combinePRReviewCauses(err, note)
	}
	result.Note = combinePRReviewCauses(result.Note, note)
	return result, err
}

func (c *Client) recheckPRReviewAnchors(ctx context.Context, repo config.Repo, prPath string,
	submitted prReviewSnapshot, findings []PRReviewFinding, previous map[string]map[int]bool,
) (map[string]map[int]bool, error) {
	before, err := c.readPRReviewSnapshot(ctx, repo, prPath)
	if err != nil || before != submitted {
		return nil, err
	}
	anchors, err := c.readPRReviewAnchors(ctx, repo, prPath, findings)
	if err != nil {
		return nil, err
	}
	after, err := c.readPRReviewSnapshot(ctx, repo, prPath)
	if err != nil || after != before {
		return nil, err
	}
	for path, lines := range anchors {
		for line := range lines {
			if !previous[path][line] {
				delete(lines, line)
			}
		}
	}
	return anchors, nil
}

func (c *Client) readPRReviewSnapshot(ctx context.Context, repo config.Repo, prPath string) (prReviewSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, prReviewReadTime)
	defer cancel()
	out, err := c.apiGET(ctx, repo, prPath, "--jq", "{head: {sha: .head.sha}, base: {sha: .base.sha}}")
	if err != nil {
		return prReviewSnapshot{}, fmt.Errorf("read PR revision for review: %w", err)
	}
	var snapshot prReviewSnapshot
	if json.Unmarshal(out, &snapshot) != nil || !merge.ValidCommitOID(snapshot.Head.SHA) {
		return prReviewSnapshot{}, errors.New("read PR revision for review: invalid HEAD response")
	}
	return snapshot, nil
}

func buildPRReviewPayload(request PRReviewRequest, event, reason string, anchors map[string]map[int]bool) prReviewPayload {
	payload := prReviewPayload{Commit: request.Head, Event: event}
	sections := []string{request.Body}
	if reason != "" {
		sections = append(sections, reason)
	}
	for _, finding := range request.Findings {
		if finding.Body != "" && anchors[finding.Path][finding.Line] {
			payload.Comments = append(payload.Comments, prReviewComment{
				Path: finding.Path, Line: finding.Line, Side: "RIGHT", Body: finding.Body,
			})
			continue
		}
		sections = append(sections, finding.Body)
	}
	payload.Body = strings.TrimRight(strings.Join(sections, "\n\n"), "\r\n")
	if payload.Body != "" {
		payload.Body += "\n\n"
	}
	payload.Body += request.Marker
	return payload
}

func (c *Client) createPRReview(ctx context.Context, repo config.Repo, endpoint string, payload prReviewPayload, marker string) (PRReviewResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return PRReviewResult{}, false, fmt.Errorf("submit PR review: %w", err)
	}
	file, err := os.CreateTemp("", "clickvibe-pr-review-*.json")
	if err != nil {
		return PRReviewResult{}, false, fmt.Errorf("prepare PR review payload: %s", SummarizeDiagnostic(err.Error()))
	}
	defer os.Remove(file.Name())
	encodeErr := json.NewEncoder(file).Encode(payload)
	if closeErr := file.Close(); encodeErr == nil {
		encodeErr = closeErr
	}
	if encodeErr != nil {
		return PRReviewResult{}, false, fmt.Errorf("prepare PR review payload: %s", SummarizeDiagnostic(encodeErr.Error()))
	}

	// Preserve time for the reconciliation read under a caller deadline.
	budget := prReviewWriteTime
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	writeCtx, cancel := context.WithTimeout(ctx, budget)
	out, err := c.api(writeCtx, repo, endpoint, "--method", "POST", "--include",
		"--header", "Content-Type: application/json", "--input", file.Name())
	cancel()

	status, response := includedAPIResponse(out)
	if err == nil && status >= 200 && status < 300 {
		var review prReviewResponse
		if json.Unmarshal(response, &review) == nil && review.ID > 0 &&
			review.Commit == payload.Commit && review.State == prReviewEventState(payload.Event) &&
			hasPRReviewMarker(review.Body, marker) {
			return PRReviewResult{ID: review.ID}, false, nil
		}
	}
	if deniedPRReviewStatus(status) {
		cause := prReviewDenial(status, response, err)
		return PRReviewResult{}, isPRReviewRestriction(status, response, payload.Event), cause
	}

	cause := errors.New("submit PR review: GitHub returned an invalid response")
	if status != 0 {
		cause = fmt.Errorf("submit PR review (HTTP %d): GitHub returned an invalid response", status)
	}
	if err != nil {
		cause = fmt.Errorf("submit PR review: %w", err)
	}
	id, reconcileErr := c.reconcilePRReview(ctx, repo, endpoint, payload.Commit, marker)
	if reconcileErr != nil {
		return PRReviewResult{}, false, &PRReviewUncertainError{write: cause, reconciliation: reconcileErr}
	}
	return PRReviewResult{ID: id, Note: cause}, false, nil
}

func deniedPRReviewStatus(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != 499
}

func prReviewDenial(status int, response []byte, cliErr error) error {
	phase := fmt.Sprintf("submit PR review (HTTP %d)", status)
	var failure prReviewAPIError
	if json.Unmarshal(response, &failure) == nil && failure.Message != "" {
		detail := failure.Message
		if len(failure.Errors) == 1 && failure.Errors[0].Message != "" {
			detail += ". " + failure.Errors[0].Message
		}
		phase += ": " + SummarizeDiagnostic(detail)
	}
	if cliErr != nil {
		return combinePRReviewCauses(errors.New(phase), cliErr)
	}
	return errors.New(phase)
}

type prReviewAPIError struct {
	Message string `json:"message"`
	Errors  []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func isPRReviewRestriction(status int, response []byte, event string) bool {
	if status != http.StatusUnprocessableEntity && status != http.StatusForbidden {
		return false
	}
	var failure prReviewAPIError
	if json.Unmarshal(response, &failure) != nil {
		return false
	}
	var reason string
	switch event {
	case "APPROVE":
		reason = "Can not approve your own pull request"
	case "REQUEST_CHANGES":
		reason = "Can not request changes on your own pull request"
	default:
		return false
	}
	matches := func(message string) bool {
		message = strings.TrimSuffix(strings.TrimPrefix(message, "Review "), ".")
		return message == reason
	}
	// Additional validation errors can describe an unrelated rejection.
	if len(failure.Errors) == 0 {
		return matches(failure.Message)
	}
	return len(failure.Errors) == 1 && matches(failure.Errors[0].Message) &&
		(failure.Message == "Validation Failed" || matches(failure.Message))
}

func prReviewEventState(event string) string {
	switch event {
	case "APPROVE":
		return "APPROVED"
	case "REQUEST_CHANGES":
		return "CHANGES_REQUESTED"
	default:
		return "COMMENTED"
	}
}

func hasPRReviewMarker(body, marker string) bool {
	body = strings.TrimRight(body, "\r\n")
	last := strings.LastIndexByte(body, '\n')
	return body[last+1:] == marker
}

func (c *Client) reconcilePRReview(ctx context.Context, repo config.Repo, endpoint, commit, marker string) (int64, *prReviewReconciliationError) {
	ctx, cancel := context.WithTimeout(ctx, prReviewReadTime)
	defer cancel()
	var id int64
	for page := 1; page <= prReviewMaxPages; page++ {
		path := fmt.Sprintf("%s?per_page=%d&page=%d", endpoint, prReviewPageSize, page)
		out, err := c.apiGET(ctx, repo, path)
		if err != nil {
			return 0, &prReviewReconciliationError{outcome: "could not list reviews", read: err}
		}
		var reviews []prReviewResponse
		if !utf8.Valid(out) || json.Unmarshal(out, &reviews) != nil || reviews == nil || len(reviews) > prReviewPageSize {
			return 0, &prReviewReconciliationError{outcome: "invalid review page"}
		}
		for _, review := range reviews {
			if review.Commit != commit || !hasPRReviewMarker(review.Body, marker) {
				continue
			}
			switch review.State {
			case "PENDING":
				continue
			case "APPROVED", "CHANGES_REQUESTED", "COMMENTED", "DISMISSED":
			default:
				return 0, &prReviewReconciliationError{outcome: "matching review has an unknown state"}
			}
			if review.ID <= 0 {
				return 0, &prReviewReconciliationError{outcome: "matching review is missing an ID"}
			}
			if id != 0 {
				return 0, &prReviewReconciliationError{outcome: "audit marker matched multiple submitted reviews"}
			}
			id = review.ID
		}
		if len(reviews) < prReviewPageSize {
			if id == 0 {
				return 0, &prReviewReconciliationError{outcome: "no submitted review matched the audit marker and commit"}
			}
			return id, nil
		}
	}
	return 0, &prReviewReconciliationError{outcome: "review page limit reached"}
}

type prReviewReconciliationError struct {
	outcome string
	read    error
}

func (e *prReviewReconciliationError) Error() string {
	detail := "reconcile PR review: " + e.outcome
	if e.read != nil {
		detail += ": " + e.read.Error()
	}
	return detail
}

func (e *prReviewReconciliationError) Unwrap() error { return e.read }

// PRReviewUncertainError preserves diagnostic provenance when reconciliation
// cannot confirm an ambiguous submission.
type PRReviewUncertainError struct {
	write          error
	reconciliation *prReviewReconciliationError
}

func (e *PRReviewUncertainError) Error() string {
	return "PR review outcome is uncertain: " + combinePRReviewCauses(e.reconciliation, e.write).Error()
}

func (e *PRReviewUncertainError) Unwrap() []error { return []error{e.reconciliation, e.write} }

func (e *PRReviewUncertainError) WriteCause() error { return e.write }

// Reconciliation returns a fixed adapter outcome and any underlying read
// error. The caller can evaluate the two sources independently.
func (e *PRReviewUncertainError) Reconciliation() (string, error) {
	return "reconcile PR review: " + e.reconciliation.outcome, e.reconciliation.read
}

// Keep both error identities without rendering two unbounded diagnostics.
type prReviewCauses struct{ primary, secondary error }

func (e prReviewCauses) Error() string {
	return SummarizeDiagnostic(e.primary.Error() + ". " + e.secondary.Error())
}

func (e prReviewCauses) Unwrap() []error { return []error{e.primary, e.secondary} }

func combinePRReviewCauses(primary, secondary error) error {
	if primary == nil {
		return secondary
	}
	if secondary == nil {
		return primary
	}
	return prReviewCauses{primary, secondary}
}

func hasPRReviewAnchor(findings []PRReviewFinding) bool {
	for _, finding := range findings {
		if finding.Body != "" && finding.Line > 0 && validChangedPath(finding.Path) {
			return true
		}
	}
	return false
}

const (
	prReviewMaxPatchBytes = 1 << 20
	prReviewMaxFilesBytes = 8 << 20
	prReviewMaxLine       = 1_000_000_000
)

var prReviewHunk = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@(?: .*)?$`)

func (c *Client) readPRReviewAnchors(ctx context.Context, repo config.Repo, endpoint string, findings []PRReviewFinding) (map[string]map[int]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, prReviewReadTime)
	defer cancel()
	path := fmt.Sprintf("%s/files?per_page=%d", endpoint, prFilesPageSize)
	out, err := c.apiGET(ctx, repo, path)
	if err != nil {
		return nil, fmt.Errorf("read PR patch for review: %w", err)
	}
	var files []struct {
		Path      string `json:"filename"`
		Status    string `json:"status"`
		Patch     string `json:"patch"`
		Additions *int   `json:"additions"`
		Deletions *int   `json:"deletions"`
	}
	if len(out) > prReviewMaxFilesBytes || !utf8.Valid(out) || json.Unmarshal(out, &files) != nil ||
		files == nil || len(files) >= prFilesPageSize {
		return nil, errors.New("read PR patch for review: incomplete or invalid file list")
	}
	wanted := make(map[string]map[int]bool)
	for _, finding := range findings {
		if finding.Line > 0 && validChangedPath(finding.Path) {
			if wanted[finding.Path] == nil {
				wanted[finding.Path] = make(map[int]bool)
			}
			wanted[finding.Path][finding.Line] = true
		}
	}
	anchors := make(map[string]map[int]bool)
	seen := make(map[string]bool)
	for _, file := range files {
		if !validChangedPath(file.Path) || seen[file.Path] {
			return nil, errors.New("read PR patch for review: invalid or duplicate filename")
		}
		seen[file.Path] = true
		switch file.Status {
		case "added", "modified", "changed", "renamed", "copied":
		default:
			continue
		}
		if wanted[file.Path] != nil && file.Additions != nil && file.Deletions != nil {
			anchors[file.Path] = prReviewPatchLines(file.Patch, *file.Additions, *file.Deletions, wanted[file.Path])
		}
	}
	return anchors, nil
}

func prReviewPatchLines(patch string, additions, deletions int, wanted map[int]bool) map[int]bool {
	if patch == "" || len(patch) > prReviewMaxPatchBytes || additions < 0 || deletions < 0 {
		return nil
	}
	anchors := make(map[int]bool)
	var oldLine, newLine, oldLeft, newLeft, added, deleted int
	var inHunk, mayHaveNoNewline bool
	for _, line := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		if strings.HasPrefix(line, "@@") {
			if oldLeft != 0 || newLeft != 0 {
				return nil
			}
			oldStart, oldCount, newStart, newCount, ok := parsePRReviewHunk(line)
			if !ok || (inHunk && (oldStart < oldLine || newStart < newLine)) {
				return nil
			}
			oldLine, oldLeft, newLine, newLeft = oldStart, oldCount, newStart, newCount
			inHunk, mayHaveNoNewline = true, false
			continue
		}
		if !inHunk || line == "" {
			return nil
		}
		if line == `\ No newline at end of file` && mayHaveNoNewline {
			mayHaveNoNewline = false
			continue
		}
		switch line[0] {
		case ' ':
			if newLeft == 0 || oldLeft == 0 {
				return nil
			}
			oldLine++
			oldLeft--
		case '+':
			if newLeft == 0 {
				return nil
			}
			added++
		case '-':
			if oldLeft == 0 {
				return nil
			}
			oldLine++
			oldLeft--
			deleted++
			mayHaveNoNewline = true
			continue
		default:
			return nil
		}
		if wanted[newLine] {
			anchors[newLine] = true
		}
		newLine++
		newLeft--
		mayHaveNoNewline = true
	}
	if oldLeft != 0 || newLeft != 0 || added != additions || deleted != deletions {
		return nil
	}
	return anchors
}

func parsePRReviewHunk(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	parts := prReviewHunk.FindStringSubmatch(line)
	if parts == nil {
		return 0, 0, 0, 0, false
	}
	var values [4]int
	for i, part := range parts[1:] {
		if part == "" {
			values[i] = 1 // omitted count means exactly one line
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n > prReviewMaxLine {
			return 0, 0, 0, 0, false
		}
		values[i] = n
	}
	oldStart, oldCount, newStart, newCount = values[0], values[1], values[2], values[3]
	ok = oldCount+newCount > 0 && (oldStart > 0 || oldCount == 0) && (newStart > 0 || newCount == 0) &&
		oldStart+oldCount <= prReviewMaxLine && newStart+newCount <= prReviewMaxLine
	return
}
