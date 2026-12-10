package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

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

// FindIntakeIssuesForReconciliation is the bounded pure read that finds every
// issue of the target repository whose body carries the exact full persisted
// marker line, whatever its open/closed state. Pull requests never match.
//
// Evidence stays bounded and fail-closed: one single-page issue search for
// the marker's hex token enumerates the candidates, and the search evidence
// must be complete (no incomplete_results flag, no matches beyond the page)
// before any result is produced; each candidate is re-fetched at its exact
// issue endpoint so the full untruncated body grounds the exact-line match,
// and any candidate that cannot be verified fails the whole lookup instead of
// yielding a partial result. Bodies in the returned issues are never
// truncated. Only reconciliation calls this read; execution and scheduling
// discovery keep their own scoped queries.
func (c *Client) FindIntakeIssuesForReconciliation(ctx context.Context, repo config.Repo, marker string) ([]IntakeIssue, error) {
	if !validRepo(repo.Repo) {
		return nil, fmt.Errorf("intake marker lookup: invalid repository identity")
	}
	canonical := strings.TrimSpace(marker)
	match := intakeMarkerRe.FindStringSubmatch(canonical)
	if match == nil {
		return nil, fmt.Errorf("intake marker lookup: marker is not a canonical intake marker line")
	}
	data, err := c.apiGET(ctx, repo, "search/issues",
		"-f", "q=repo:"+repoSlug(repo)+" is:issue in:title,body "+match[1],
		"-f", "per_page=100")
	if err != nil {
		return nil, fmt.Errorf("intake marker lookup: %w", err)
	}
	var page struct {
		TotalCount        int            `json:"total_count"`
		IncompleteResults bool           `json:"incomplete_results"`
		Items             []issuePayload `json:"items"`
	}
	if err := json.Unmarshal(data, &page); err != nil || page.Items == nil {
		return nil, fmt.Errorf("intake marker lookup: invalid GitHub search response")
	}
	if page.IncompleteResults {
		return nil, fmt.Errorf("intake marker lookup: GitHub reported incomplete search evidence")
	}
	if page.TotalCount != len(page.Items) {
		return nil, fmt.Errorf("intake marker lookup: GitHub reported %d matches but the bounded evidence covers %d", page.TotalCount, len(page.Items))
	}
	numbers := make([]int, 0, len(page.Items))
	seen := make(map[int]bool, len(page.Items))
	for _, row := range page.Items {
		if row.Number <= 0 {
			return nil, fmt.Errorf("intake marker lookup: GitHub returned an unidentifiable search candidate")
		}
		if row.isPR() || seen[row.Number] {
			continue
		}
		seen[row.Number] = true
		numbers = append(numbers, row.Number)
	}
	slices.SortFunc(numbers, func(a, b int) int { return b - a })
	results := make([]IntakeIssue, 0, len(numbers))
	for _, number := range numbers {
		var p issuePayload
		if err := c.fetchAPI(ctx, repo, issueEndpoint(repo, number), &p); err != nil {
			return nil, fmt.Errorf("intake marker lookup: %w", err)
		}
		if p.Number != number {
			return nil, fmt.Errorf("intake marker lookup: GitHub returned a different issue")
		}
		if p.isPR() || !bodyHasIntakeMarkerLine(p.Body, canonical) {
			continue
		}
		results = append(results, IntakeIssue{
			Number: p.Number, Title: p.Title, State: p.State, Body: p.Body,
			URL: fmt.Sprintf("https://github.com/%s/issues/%d", repo.Repo, p.Number),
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
