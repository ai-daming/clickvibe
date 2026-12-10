package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// IntakeIssue is the bounded view needed to detect and confirm reuse.
type IntakeIssue struct {
	Number int
	Title  string
	URL    string
	Body   string
	State  string
}

// RetryableIntakeRead is for Intake lookups only. Never apply it to a write.
func RetryableIntakeRead(err error) bool {
	if err == nil {
		return false
	}
	var failure *commandError
	if errors.As(err, &failure) {
		return errors.Is(err, context.DeadlineExceeded) || failure.transient
	}
	return errors.Is(err, context.DeadlineExceeded) || isTransientCLIError(err.Error())
}

// intakeMarkerRe is the exact canonical shape of the persisted intake create
// marker line: one opaque standalone HTML comment carrying 32 lowercase hex
// characters. The daemon state generates, appends and persists the line; this
// adapter only ever matches it exactly.
var intakeMarkerRe = regexp.MustCompile(`^<!-- clickvibe-intake-create:([0-9a-f]{32}) -->$`)

// bodyHasIntakeMarkerLine reports whether body carries the marker as one
// exact standalone line. Matching is the whole trimmed line against the whole
// marker: no substring, prefix or tokenized search can ground a hit, and a
// marker embedded inside a longer line never matches.
func bodyHasIntakeMarkerLine(body, marker string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

// intakeMarkerWindowSkew widens the reconciliation window for clock drift:
// GitHub filters the authoritative listing by its own updated_at clock, and
// the daemon's persisted dispatch time comes from a different host. Two
// minutes is small next to any realistic dispatch delay but safely wider
// than realistic NTP drift; RFC3339 truncation of sub-second digits is
// likewise covered by the margin.
const intakeMarkerWindowSkew = 2 * time.Minute

// intakeMarkerPageCap is the authoritative single-page bound: at the cap the
// evidence may be truncated and the lookup fails closed instead of risking a
// unique-looking result from a knowingly partial window.
const intakeMarkerPageCap = 100

// issuePayloadIdentityMatches verifies a marker-matched row came back for the
// target repository, so a misrouted response can never be auto-bound to a
// task. Empty repository_url fails closed.
func issuePayloadIdentityMatches(row issuePayload, repoSlug string) bool {
	u, err := url.Parse(row.RepositoryURL)
	if err != nil || u.Scheme != "https" || u.Hostname() != "api.github.com" {
		return false
	}
	return strings.EqualFold(strings.Trim(u.Path, "/"), "repos/"+repoSlug)
}

// FindIntakeIssuesForReconciliation is the bounded pure read that finds every
// issue of the target repository whose body carries the exact full persisted
// marker line, whatever its open/closed state. Pull requests never match.
//
// Evidence comes from the authoritative target-repo Issues REST listing over
// one time-bounded window, not from the GitHub search index: search can lag
// a just-created issue and does not index hidden HTML comments reliably, so
// it may silently omit an exact match right when reconciliation needs it.
// The listing covers updated_at >= startedAt minus a small documented
// clock-skew margin (intakeMarkerWindowSkew) with state=all, and stays
// bounded to one authoritative page: at the page cap — any sign of more
// candidates than the evidence carries — the lookup fails closed instead of
// returning a possibly unique result from a knowingly partial window. Listed
// issues carry their full untruncated body, so the exact-line match never
// sees truncation, and every matched row is identity-verified against the
// target repository. Failure diagnostics stay bounded, redacted and free of
// the marker or body content. Only reconciliation calls this read; execution
// and scheduling discovery keep their own scoped queries.
func (c *Client) FindIntakeIssuesForReconciliation(ctx context.Context, repo config.Repo, marker string, startedAt time.Time) ([]IntakeIssue, error) {
	if !validRepo(repo.Repo) {
		return nil, fmt.Errorf("intake marker lookup: invalid repository identity")
	}
	canonical := strings.TrimSpace(marker)
	if intakeMarkerRe.FindStringSubmatch(canonical) == nil {
		return nil, fmt.Errorf("intake marker lookup: marker is not a canonical intake marker line")
	}
	if startedAt.IsZero() {
		return nil, fmt.Errorf("intake marker lookup: dispatch time is unknown")
	}
	data, err := c.apiGET(ctx, repo, "repos/"+repoSlug(repo)+"/issues",
		"-f", "state=all",
		"-f", "sort=updated",
		"-f", "direction=desc",
		"-f", "since="+startedAt.UTC().Add(-intakeMarkerWindowSkew).Format(time.RFC3339),
		"-f", "per_page="+fmt.Sprint(intakeMarkerPageCap))
	if err != nil {
		return nil, fmt.Errorf("intake marker lookup: %w", err)
	}
	var rows []issuePayload
	if err := json.Unmarshal(data, &rows); err != nil || rows == nil {
		return nil, fmt.Errorf("intake marker lookup: invalid GitHub issues response")
	}
	if len(rows) >= intakeMarkerPageCap {
		return nil, fmt.Errorf("intake marker lookup: window evidence reached the %d-item page cap and may not cover the full window", intakeMarkerPageCap)
	}
	results := make([]IntakeIssue, 0, len(rows))
	for _, row := range rows {
		if row.Number <= 0 {
			return nil, fmt.Errorf("intake marker lookup: GitHub returned an unidentifiable issue")
		}
		if row.isPR() || !bodyHasIntakeMarkerLine(row.Body, canonical) {
			continue
		}
		if !issuePayloadIdentityMatches(row, repo.Repo) {
			return nil, fmt.Errorf("intake marker lookup: GitHub returned a marker match outside the target repository")
		}
		results = append(results, IntakeIssue{
			Number: row.Number, Title: row.Title, State: row.State, Body: row.Body,
			URL: fmt.Sprintf("https://github.com/%s/issues/%d", repo.Repo, row.Number),
		})
	}
	return results, nil
}

func (c *Client) ListIntakeIssues(ctx context.Context, repo config.Repo) ([]IntakeIssue, error) {
	if !validRepo(repo.Repo) {
		return nil, fmt.Errorf("intake candidate lookup: invalid repository identity")
	}
	data, err := c.apiGET(ctx, repo, "repos/"+repoSlug(repo)+"/issues",
		"-f", "state=open", "-f", "per_page=50", "-f", "sort=created", "-f", "direction=desc",
		"--jq", `map(select(.pull_request == null) | .body = ((.body // "")[:600]))`)
	if err != nil {
		return nil, err
	}
	var rows []issuePayload
	if err := json.Unmarshal(data, &rows); err != nil || rows == nil {
		return nil, fmt.Errorf("intake candidate lookup: invalid GitHub response")
	}
	issues := make([]IntakeIssue, 0, len(rows))
	for _, row := range rows {
		if row.Number > 0 && !row.isPR() && strings.EqualFold(row.State, "open") {
			issues = append(issues, toIntakeIssue(repo, row))
		}
	}
	return issues, nil
}

func (c *Client) GetIntakeIssue(ctx context.Context, repo config.Repo, number int) (IntakeIssue, error) {
	issue, err := c.ReadIntakeIssueForReconciliation(ctx, repo, number)
	if err == nil && !strings.EqualFold(issue.State, "open") {
		return IntakeIssue{}, fmt.Errorf("intake issue lookup: issue is not open")
	}
	return issue, err
}

// ReadIntakeIssueForReconciliation reads the operator's known issue, even if
// it was subsequently closed. GitHub pull requests cannot settle an Intake.
func (c *Client) ReadIntakeIssueForReconciliation(ctx context.Context, repo config.Repo, number int) (IntakeIssue, error) {
	if number <= 0 {
		return IntakeIssue{}, fmt.Errorf("intake issue lookup: invalid issue number")
	}
	resolved, row, err := c.issueRef(ctx, repo, fmt.Sprintf("%s#%d", repo.Repo, number))
	if err != nil {
		return IntakeIssue{}, err
	}
	if row.isPR() {
		return IntakeIssue{}, fmt.Errorf("intake issue lookup: result is a pull request")
	}
	return toIntakeIssue(resolved, row), nil
}

func toIntakeIssue(repo config.Repo, row issuePayload) IntakeIssue {
	body := []rune(row.Body)
	if len(body) > 600 {
		body = body[:600]
	}
	return IntakeIssue{Number: row.Number, Title: row.Title, URL: fmt.Sprintf("https://github.com/%s/issues/%d", repo.Repo, row.Number),
		Body: string(body), State: row.State}
}
