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

func (c *Client) GetIssue(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	ref, rawNumber, hasRepo := strings.Cut(strings.TrimSpace(key), "#")
	if !hasRepo {
		rawNumber, ref = ref, ""
	}
	number, err := strconv.Atoi(rawNumber)
	if err != nil || number < 1 || (ref != "" && !validRepo(ref)) {
		return discovery.Issue{}, fmt.Errorf("invalid issue reference")
	}
	if ref != "" && !strings.EqualFold(ref, repo.Repo) {
		if c.resolve != nil {
			resolved, err := c.resolve(ctx, ref)
			if err == nil {
				if !strings.EqualFold(resolved.Repo, ref) {
					return discovery.Issue{}, fmt.Errorf("repository resolver returned a different target")
				}
				repo = resolved
			} else if !errors.Is(err, store.ErrNotFound) {
				return discovery.Issue{}, fmt.Errorf("resolve dependency repository: %w", err)
			}
		}
		repo.Repo = ref
	}

	var p issuePayload
	if err := c.fetchAPI(ctx, repo, issueEndpoint(repo, number), &p); err != nil {
		return discovery.Issue{}, err
	}
	if p.Number != number {
		return discovery.Issue{}, fmt.Errorf("GitHub returned a different issue")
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
	out, err := c.api(ctx, repo, path, "--method", "GET")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out, v); err != nil {
		return fmt.Errorf("invalid GitHub response: %w", err)
	}
	return nil
}

func fetchPages[T any](ctx context.Context, c *Client, repo config.Repo, path string, fields ...string) ([]T, error) {
	args := []string{path, "--method", "GET", "--paginate", "--slurp", "-f", "per_page=100"}
	for _, field := range fields {
		args = append(args, "-f", field)
	}
	out, err := c.api(ctx, repo, args...)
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
