// comment.go - the GitHub comment paths. Issue comments are read through
// one paginated gh api call (decoded page by page, no --slurp) and written
// through the shared comments.Write flow; machine metadata travels in the
// hidden marker inside the Markdown body, so a native comment keeps its
// original text and author.
package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/host/comments"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// ghComment is the issue-comment JSON shape gh returns (only the fields we
// consume).
type ghComment struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// commentsURL is the REST path of one issue's comments.
func commentsURL(repo, num string) string {
	return "repos/" + repo + "/issues/" + num + "/comments"
}

// Comments reads one issue's comments in the pages' native order, which is
// GitHub's oldest-first creation order; no client-side re-ordering. A
// comment by this machine's login decodes its hidden role; every other
// comment is a native user comment with the original text and author.
func (h *Host) Comments(ctx context.Context, issue string) ([]protocol.Comment, error) {
	num, err := issueNumber(issue)
	if err != nil {
		return nil, err
	}
	out, err := h.gh(ctx, "list comments",
		"api", "--paginate", commentsURL(h.project.Repo, num)+"?per_page=100")
	if err != nil {
		return nil, err
	}
	result := make([]protocol.Comment, 0)
	dec := json.NewDecoder(strings.NewReader(out))
	pages := 0
	for {
		var page []ghComment
		if err := dec.Decode(&page); err == io.EOF {
			break
		} else if err != nil {
			return nil, &failure{phase: "list comments", cause: "unparsable comment page"}
		}
		if page == nil {
			return nil, &failure{phase: "list comments", cause: "comment page is null"}
		}
		pages++
		for _, c := range page {
			decoded := comments.Decode(protocol.Comment{
				ID:     fmt.Sprintf("%d", c.ID),
				Author: c.User.Login,
				Text:   c.Body,
				At:     c.CreatedAt,
			}, c.User.Login != "" && c.User.Login == h.login)
			// The comment time is the API's created_at, never the marker's
			// write time; GitHub's native page order is kept.
			decoded.At = c.CreatedAt
			result = append(result, decoded)
		}
	}
	if pages == 0 {
		return nil, &failure{phase: "list comments", cause: "empty comment output"}
	}
	return result, nil
}

// Comment appends one comment to the issue through the shared Write flow:
// one POST attempt at most, the read back decides the outcome.
func (h *Host) Comment(ctx context.Context, issue string, c protocol.Comment) error {
	num, err := issueNumber(issue)
	if err != nil {
		return err
	}
	read := func() ([]protocol.Comment, error) { return h.Comments(ctx, issue) }
	write := func(body string) error {
		_, err := h.gh(ctx, "comment write",
			"api", commentsURL(h.project.Repo, num), "--method", "POST",
			"-f", "body="+body)
		return err
	}
	return comments.Write(c, read, write)
}
