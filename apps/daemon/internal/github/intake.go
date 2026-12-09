package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
