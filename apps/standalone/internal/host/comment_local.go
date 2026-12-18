// comment_local.go - the local (GitSocial) comment paths. Issue comments are
// social comments on the pm item; machine metadata travels in the shared
// hidden marker inside the comment body, so a native comment keeps its
// original text and author.
package host

import (
	"context"
	"fmt"
	"sort"
	"strings"

	gsgitmsg "github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gsprotocol "github.com/gitsocial-org/gitsocial/library/core/protocol"
	"github.com/gitsocial-org/gitsocial/library/extensions/pm"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/host/comments"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// Comments reads one issue's comments oldest first. A comment written by
// this machine (matched by its workspace email) carries its hidden role;
// every other comment is a native user comment with its original text and
// author.
func (h *localHost) Comments(ctx context.Context, issue string) ([]protocol.Comment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return nil, err
	}
	decoded, err := h.commentsLocked(h.workspace(), issue)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(decoded, func(i, j int) bool { return decoded[i].At.Before(decoded[j].At) })
	return decoded, nil
}

// Comment appends one comment to the issue through the shared Write flow:
// one write attempt at most, the read back decides the outcome.
func (h *localHost) Comment(ctx context.Context, issue string, c protocol.Comment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return err
	}
	// GitSocial stores Markdown with LF line endings. Compare the same
	// representation on readback and on a repeated request.
	c.Text = strings.ReplaceAll(c.Text, "\r\n", "\n")
	ws := h.workspace()
	read := func() ([]protocol.Comment, error) { return h.commentsLocked(ws, issue) }
	write := func(body string) error {
		res := pm.CommentOnItem(ws, issue, body)
		if !res.Success {
			return errCause("comment write", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
		}
		return nil
	}
	if err := comments.Write(c, read, write); err != nil {
		return errCause("comment write", fmt.Sprintf("project %q: %s", h.project.Name, err))
	}
	return nil
}

// commentsLocked reads the issue's comments and decodes their hidden
// metadata. Only the workspace email decides own; the display author is the
// post's author name, never the email. The caller holds cacheMu.
func (h *localHost) commentsLocked(ws gsgitmsg.Workspace, issue string) ([]protocol.Comment, error) {
	res := pm.GetItemComments(ws, issue)
	if !res.Success {
		return nil, errCause("comment list", fmt.Sprintf("project %q: %s: %s", h.project.Name, res.Error.Code, res.Error.Message))
	}
	out := make([]protocol.Comment, 0, len(res.Data))
	for _, post := range res.Data {
		out = append(out, comments.Decode(protocol.Comment{
			ID:     gsprotocol.RefHash(post.ID),
			Author: post.Author.Name,
			Text:   post.Content,
			At:     post.Timestamp,
		}, post.Author.Email == ws.Email))
	}
	return out, nil
}
