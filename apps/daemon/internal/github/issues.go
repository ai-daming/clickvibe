package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type issuePayload struct {
	Number        int             `json:"number"`
	Title         string          `json:"title"`
	Body          string          `json:"body"`
	State         string          `json:"state"`
	RepositoryURL string          `json:"repository_url"`
	URL           string          `json:"url"`
	Labels        []labelPayload  `json:"labels"`
	CreatedAt     time.Time       `json:"created_at"`
	PullRequest   json.RawMessage `json:"pull_request"`
}

type actorPayload struct {
	Login string `json:"login"`
}

type labelPayload struct {
	Name string `json:"name"`
}

// CreatedIssue contains the issue fields confirmed by GitHub after creation.
type CreatedIssue struct {
	Number int
	URL    string
	Title  string
	Labels []string
}

func (c *Client) ListIssues(ctx context.Context, repo config.Repo, since time.Time) ([]discovery.Issue, error) {
	endpoint := "repos/" + repoSlug(repo) + "/issues"
	rows, err := fetchPages[issuePayload](ctx, c, repo, endpoint, "state=open", "sort=created",
		"direction=asc", "since="+since.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("list open issues: %w", err)
	}
	result := make([]discovery.Issue, 0, len(rows))
	for _, row := range rows {
		if row.isPR() || row.CreatedAt.Before(since) {
			continue
		}
		item, err := c.withDependencies(ctx, repo, row)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, nil
}

func (p issuePayload) isPR() bool {
	return len(p.PullRequest) > 0 && string(p.PullRequest) != "null"
}

func (p issuePayload) toIssue(repo string) discovery.Issue {
	labels := make([]string, 0, len(p.Labels))
	for _, label := range p.Labels {
		labels = append(labels, label.Name)
	}
	return discovery.Issue{
		Repo: repo, Number: p.Number, Title: p.Title, Body: p.Body, State: p.State,
		Labels: labels, CreatedAt: p.CreatedAt, IsPullRequest: p.isPR(),
	}
}

// issueRef resolves a possibly cross-repo issue reference ("owner/repo#N"
// or "#N") against repo and fetches the base issue payload. For cross-repo
// references it returns the resolved repository config so callers keep
// routing credentials and policy by the resolved identity, and it fails
// closed when GitHub returns a different issue than requested.
func (c *Client) issueRef(ctx context.Context, repo config.Repo, key string) (config.Repo, issuePayload, error) {
	ref, rawNumber, hasRepo := strings.Cut(strings.TrimSpace(key), "#")
	if !hasRepo {
		rawNumber, ref = ref, ""
	}
	number, err := strconv.Atoi(rawNumber)
	if err != nil || number < 1 || (ref != "" && !validRepo(ref)) {
		return config.Repo{}, issuePayload{}, fmt.Errorf("invalid issue reference")
	}
	if ref != "" && !strings.EqualFold(ref, repo.Repo) {
		if c.resolve != nil {
			resolved, err := c.resolve(ctx, ref)
			if err == nil {
				if !strings.EqualFold(resolved.Repo, ref) {
					return config.Repo{}, issuePayload{}, fmt.Errorf("repository resolver returned a different target")
				}
				repo = resolved
			} else if !errors.Is(err, store.ErrNotFound) {
				return config.Repo{}, issuePayload{}, fmt.Errorf("resolve dependency repository: %w", err)
			}
		}
		repo.Repo = ref
	}

	var p issuePayload
	if err := c.fetchAPI(ctx, repo, issueEndpoint(repo, number), &p); err != nil {
		return config.Repo{}, issuePayload{}, err
	}
	if p.Number != number {
		return config.Repo{}, issuePayload{}, fmt.Errorf("GitHub returned a different issue")
	}
	return repo, p, nil
}

// GetIssue fetches only the base fields of a single issue. It never queries
// the GitHub-native dependencies so read paths that do not need them (lead,
// review, upstream closed-state checks) stay decoupled from
// /dependencies/blocked_by.
func (c *Client) GetIssue(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	repo, p, err := c.issueRef(ctx, repo, key)
	if err != nil {
		return discovery.Issue{}, err
	}
	return p.toIssue(repo.Repo), nil
}

// CreateIssue sends one request to create an issue, including the configured
// admission label when present. The caller owns reconciliation.
func (c *Client) CreateIssue(ctx context.Context, repo config.Repo, title, body string) (CreatedIssue, error) {
	if !validRepo(repo.Repo) {
		return CreatedIssue{}, fmt.Errorf("create issue: invalid GitHub repository identity")
	}
	args := []string{"repos/" + repoSlug(repo) + "/issues", "--method", "POST",
		"-f", "title=" + title, "-f", "body=" + body}
	if repo.RequiredLabel != "" {
		args = append(args, "-f", "labels[]="+repo.RequiredLabel)
	}
	out, err := c.api(ctx, repo, args...)
	if err != nil {
		return CreatedIssue{}, fmt.Errorf("create issue: outcome uncertain: %w", err)
	}

	var p struct {
		issuePayload
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(out, &p); err != nil {
		return CreatedIssue{}, fmt.Errorf("create issue: outcome uncertain: invalid GitHub response JSON")
	}
	if p.Number <= 0 || p.isPR() || !matchesCreatedIssueURL(p.HTMLURL, repo, p.Number) {
		return CreatedIssue{}, fmt.Errorf("create issue: outcome uncertain: GitHub did not confirm the new issue identity")
	}
	if strings.TrimSpace(p.Title) == "" || p.Labels == nil {
		return CreatedIssue{}, fmt.Errorf("create issue: outcome uncertain: GitHub omitted the issue title or labels")
	}
	labels := labelNames(p.Labels)
	for _, name := range labels {
		if strings.TrimSpace(name) == "" {
			return CreatedIssue{}, fmt.Errorf("create issue: outcome uncertain: GitHub returned an invalid issue label")
		}
	}
	return CreatedIssue{Number: p.Number, URL: p.HTMLURL, Title: p.Title, Labels: labels}, nil
}

func matchesCreatedIssueURL(rawURL string, repo config.Repo, number int) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") ||
		u.User != nil || strings.ContainsAny(rawURL, "?#") {
		return false
	}
	repoPath, ok := strings.CutSuffix(u.EscapedPath(), "/issues/"+strconv.Itoa(number))
	return ok && strings.EqualFold(repoPath, "/"+repoSlug(repo))
}

// CloseIssue sends a single request to close the issue as completed.
// The caller owns reconciliation and read-back.
func (c *Client) CloseIssue(ctx context.Context, repo config.Repo, number int) error {
	if !validRepo(repo.Repo) {
		return fmt.Errorf("close issue: invalid GitHub repository identity")
	}
	if number <= 0 {
		return fmt.Errorf("close issue requires a positive issue number")
	}
	_, err := c.api(ctx, repo, issueEndpoint(repo, number), "--method", "PATCH",
		"-f", "state=closed", "-f", "state_reason=completed")
	if err != nil {
		return fmt.Errorf("close issue %s#%d: %w", repo.Repo, number, err)
	}
	return nil
}

// GetIssueWithDependencies additionally resolves the GitHub-native
// blocked_by dependencies of an open, non-PR issue, reusing the resolved
// cross-repo repository config (and its credentials) for the dependency
// query. Deferred-issue re-admission relies on it to keep native
// dependencies and fail-closed semantics.
func (c *Client) GetIssueWithDependencies(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	repo, p, err := c.issueRef(ctx, repo, key)
	if err != nil {
		return discovery.Issue{}, err
	}
	if p.isPR() || p.State != "open" {
		return p.toIssue(repo.Repo), nil
	}
	return c.withDependencies(ctx, repo, p)
}

func issueEndpoint(repo config.Repo, number int) string {
	return "repos/" + repoSlug(repo) + "/issues/" + strconv.Itoa(number)
}

func (c *Client) withDependencies(ctx context.Context, repo config.Repo, p issuePayload) (discovery.Issue, error) {
	item := p.toIssue(repo.Repo)
	if p.Number <= 0 || p.CreatedAt.IsZero() || p.State != "open" {
		return discovery.Issue{}, fmt.Errorf("GitHub returned an invalid open issue")
	}
	rows, err := fetchPages[issuePayload](ctx, c, repo, issueEndpoint(repo, p.Number)+"/dependencies/blocked_by")
	if err != nil {
		return discovery.Issue{}, fmt.Errorf("list dependencies of %s#%d: %w", repo.Repo, p.Number, err)
	}
	for _, dep := range rows {
		if dep.isPR() {
			return discovery.Issue{}, fmt.Errorf("GitHub returned a pull request as an issue dependency")
		}
		ownerRepo, err := dependencyRepo(dep)
		if err != nil || dep.Number <= 0 {
			return discovery.Issue{}, fmt.Errorf("GitHub returned an unidentifiable native issue dependency")
		}
		item.Dependencies = append(item.Dependencies, strings.ToLower(ownerRepo)+"#"+strconv.Itoa(dep.Number))
	}
	return item, nil
}

func dependencyRepo(p issuePayload) (string, error) {
	for _, rawURL := range []string{p.RepositoryURL, p.URL} {
		u, err := url.Parse(rawURL)
		if err != nil || u.Scheme != "https" || u.Host != "api.github.com" {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
		if len(parts) >= 3 && parts[0] == "repos" {
			slug := parts[1] + "/" + parts[2]
			if validRepo(slug) {
				return slug, nil
			}
		}
	}
	return "", fmt.Errorf("no GitHub repository identifier")
}

func (c *Client) fetchAPI(ctx context.Context, repo config.Repo, path string, v any) error {
	out, err := c.apiGET(ctx, repo, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out, v); err != nil {
		return fmt.Errorf("invalid GitHub response: %w", err)
	}
	return nil
}

func fetchPages[T any](ctx context.Context, c *Client, repo config.Repo, path string, fields ...string) ([]T, error) {
	args := []string{"--paginate", "--slurp", "-f", "per_page=100"}
	for _, field := range fields {
		args = append(args, "-f", field)
	}
	out, err := c.apiGET(ctx, repo, path, args...)
	if err != nil {
		return nil, err
	}
	var pages [][]T
	if err := json.Unmarshal(out, &pages); err != nil || pages == nil {
		return nil, fmt.Errorf("invalid paginated GitHub response")
	}
	var result []T
	for _, page := range pages {
		result = append(result, page...)
	}
	return result, nil
}
