package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// Comment is a single issue/PR comment as seen through gh.
type Comment struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt time.Time
}

type commentPayload struct {
	ID        int64         `json:"id"`
	Body      string        `json:"body"`
	User      *actorPayload `json:"user"`
	CreatedAt time.Time     `json:"created_at"`
	HTMLURL   string        `json:"html_url"`
}

func (p commentPayload) toComment() Comment {
	author := ""
	if p.User != nil {
		author = p.User.Login
	}
	return Comment{ID: p.ID, Author: author, Body: p.Body, CreatedAt: p.CreatedAt}
}

// Comments lists all comments of an issue (or PR — same endpoint), following
// every page. A nonempty result that fails to decode is an error so callers
// (e.g. the github_comment feedback channel) fail closed instead of silently
// missing a responder reply.
func (c *Client) Comments(ctx context.Context, repo config.Repo, number int) ([]Comment, error) {
	out, err := c.api(ctx, repo,
		"repos/"+repoSlug(repo)+"/issues/"+strconv.Itoa(number)+"/comments",
		"--paginate", "--slurp",
		"-X", "GET",
		"-f", "per_page=100",
	)
	if err != nil {
		return nil, fmt.Errorf("github: comments of %s#%d: %w", repoSlug(repo), number, err)
	}
	var pages [][]commentPayload
	if err := json.Unmarshal(out, &pages); err != nil {
		return nil, fmt.Errorf("github: decode comments of %s#%d: %w", repoSlug(repo), number, err)
	}
	comments := make([]Comment, 0, 16)
	for _, page := range pages {
		for _, p := range page {
			comments = append(comments, p.toComment())
		}
	}
	return comments, nil
}

// PostComment publishes body on issue number and returns the created comment.
// The body travels as a gh -f argument (never through a shell), so newlines
// and hidden markers such as `<!-- clickvibe:attention ... -->` are safe.
func (c *Client) PostComment(ctx context.Context, repo config.Repo, number int, body string) (Comment, error) {
	out, err := c.api(ctx, repo,
		"repos/"+repoSlug(repo)+"/issues/"+strconv.Itoa(number)+"/comments",
		"-X", "POST",
		"-f", "body="+body,
	)
	if err != nil {
		return Comment{}, fmt.Errorf("github: post comment on %s#%d: %w", repoSlug(repo), number, err)
	}
	var p commentPayload
	if err := json.Unmarshal(out, &p); err != nil {
		return Comment{}, fmt.Errorf("github: decode posted comment on %s#%d: %w", repoSlug(repo), number, err)
	}
	return p.toComment(), nil
}

// Actor returns the login gh is authenticated as under repo's identity.
func (c *Client) Actor(ctx context.Context, repo config.Repo) (string, error) {
	out, err := c.api(ctx, repo, "user", "-X", "GET", "--jq", ".login")
	if err != nil {
		return "", fmt.Errorf("github: resolve actor for %s: %w", repoSlug(repo), err)
	}
	login := strings.TrimSpace(string(out))
	if login == "" || login == "null" {
		return "", fmt.Errorf("github: empty actor for %s", repoSlug(repo))
	}
	return login, nil
}
