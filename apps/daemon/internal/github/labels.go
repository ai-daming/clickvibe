package github

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// labelValidationPayload mirrors the structured JSON gh prints on stdout
// (with --include) even when the CLI itself exits non-zero.
type labelValidationPayload struct {
	Errors []labelValidationError `json:"errors"`
}

// labelValidationError is one entry of GitHub's structured errors array.
type labelValidationError struct {
	Resource string `json:"resource"`
	Field    string `json:"field"`
	Code     string `json:"code"`
}

// readFailureResponse parses the --include stdout of a failed gh api call
// into its response: headers alone verify the status. Callers decide what
// to read from the body and close it.
func readFailureResponse(out []byte) (*http.Response, error) {
	return http.ReadResponse(bufio.NewReader(bytes.NewReader(out)), nil)
}

// labelNameAlreadyExists confirms that the response reports only a duplicate
// label name.
func labelNameAlreadyExists(body []byte) bool {
	var payload labelValidationPayload
	if err := json.Unmarshal(body, &payload); err != nil || len(payload.Errors) == 0 {
		return false
	}
	for _, item := range payload.Errors {
		if item.Resource != "Label" || item.Field != "name" || item.Code != "already_exists" {
			return false
		}
	}
	return true
}

// labelNames flattens paginated label payloads into their names.
func labelNames(rows []labelPayload) []string {
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}
	return names
}

// issueLabelsEndpoint addresses the label collection of issue number.
func issueLabelsEndpoint(repo config.Repo, number int) string {
	return issueEndpoint(repo, number) + "/labels"
}

// labelSegment escapes an exact name for the removal path. Escape colons
// because gh expands :owner, :repo, and :branch in endpoint paths.
func labelSegment(name string) string {
	segment := strings.ReplaceAll(url.PathEscape(name), ":", "%3A")
	switch segment {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	return segment
}

// ListRepositoryLabels returns the label names from every repository label page.
func (c *Client) ListRepositoryLabels(ctx context.Context, repo config.Repo) ([]string, error) {
	rows, err := fetchPages[labelPayload](ctx, c, repo, "repos/"+repoSlug(repo)+"/labels")
	if err != nil {
		return nil, fmt.Errorf("list labels of %s: %w", repoSlug(repo), err)
	}
	return labelNames(rows), nil
}

// EnsureLabel attempts to create a repository label once. A 422 reporting
// only a structured duplicate-name error also satisfies the request.
func (c *Client) EnsureLabel(ctx context.Context, repo config.Repo, name, color, description string) error {
	if !validRepo(repo.Repo) {
		return fmt.Errorf("ensure label: invalid GitHub repository identity")
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("ensure label: a label name is required")
	}
	args := []string{"repos/" + repoSlug(repo) + "/labels", "--method", "POST", "--include", "-f", "name=" + name}
	if color != "" {
		args = append(args, "-f", "color="+color)
	}
	if description != "" {
		args = append(args, "-f", "description="+description)
	}
	out, err := c.api(ctx, repo, args...)
	if err == nil {
		return nil
	}
	resp, parseErr := readFailureResponse(out)
	if parseErr == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnprocessableEntity {
			body, readErr := io.ReadAll(resp.Body)
			if readErr == nil && labelNameAlreadyExists(body) {
				return nil
			}
		}
	}
	return fmt.Errorf("ensure label %q in %s: %w", name, repoSlug(repo), err)
}

// ListIssueLabels returns the label names from every issue label page.
func (c *Client) ListIssueLabels(ctx context.Context, repo config.Repo, number int) ([]string, error) {
	if !validRepo(repo.Repo) {
		return nil, fmt.Errorf("list issue labels: invalid GitHub repository identity")
	}
	if number <= 0 {
		return nil, fmt.Errorf("list issue labels requires a positive issue number")
	}
	rows, err := fetchPages[labelPayload](ctx, c, repo, issueLabelsEndpoint(repo, number))
	if err != nil {
		return nil, fmt.Errorf("list labels of %s#%d: %w", repoSlug(repo), number, err)
	}
	return labelNames(rows), nil
}

// AddIssueLabel adds one label and keeps the issue's existing labels.
func (c *Client) AddIssueLabel(ctx context.Context, repo config.Repo, number int, label string) error {
	if !validRepo(repo.Repo) {
		return fmt.Errorf("add issue label: invalid GitHub repository identity")
	}
	if number <= 0 {
		return fmt.Errorf("add issue label requires a positive issue number")
	}
	if strings.TrimSpace(label) == "" {
		return fmt.Errorf("add issue label requires a label name")
	}
	if _, err := c.api(ctx, repo, issueLabelsEndpoint(repo, number),
		"--method", "POST", "-f", "labels[]="+label); err != nil {
		return fmt.Errorf("add label %q to %s#%d: %w", label, repoSlug(repo), number, err)
	}
	return nil
}

// RemoveIssueLabel removes the exact label name from the issue. A confirmed
// HTTP 404 also satisfies the request.
func (c *Client) RemoveIssueLabel(ctx context.Context, repo config.Repo, number int, label string) error {
	if !validRepo(repo.Repo) {
		return fmt.Errorf("remove issue label: invalid GitHub repository identity")
	}
	if number <= 0 {
		return fmt.Errorf("remove issue label requires a positive issue number")
	}
	if strings.TrimSpace(label) == "" {
		return fmt.Errorf("remove issue label requires a label name")
	}
	out, err := c.api(ctx, repo, issueLabelsEndpoint(repo, number)+"/"+labelSegment(label),
		"--method", "DELETE", "--include")
	if err == nil {
		return nil
	}
	resp, parseErr := readFailureResponse(out)
	if parseErr == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil
		}
	}
	return fmt.Errorf("remove label %q from %s#%d: %w", label, repoSlug(repo), number, err)
}
