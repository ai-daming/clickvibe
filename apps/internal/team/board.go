package team

// Model-facing types and dispatch of the shared-board tools cv_board_read
// and cv_board_post. Filtering, paging and quote previews are resolved by
// the server, which owns the final permission decisions; the client maps
// the arguments, keeps identity bound to the current member and renders
// only the fields the model needs.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var boardTools = []string{"cv_board_read", "cv_board_post"}

// boardArgs are the model-facing arguments of the board tools. The read
// filter is embedded so both tools share one decoder; Limit is preset to
// the documented default before decoding. Identity is never accepted from
// the model: Agent and Role always come from the member that owns the
// session.
type boardArgs struct {
	protocol.BoardFilter
	Query   string   `json:"query"`
	Message string   `json:"message"`
	Quotes  []string `json:"quotes"`
}

// boardPostView is one rendered board post for the model: the public fields
// only, with source IDs, citation/pin metadata, and one-layer quote excerpts.
type boardPostView struct {
	ID            string                `json:"id"`
	Project       string                `json:"project"`
	Issue         string                `json:"issue"`
	Role          string                `json:"role"`
	Agent         string                `json:"agent"`
	AuthorDisplay string                `json:"author_display,omitempty"`
	Time          string                `json:"time"`
	Text          string                `json:"text"`
	Quotes        []string              `json:"quotes,omitempty"`
	QuotePreviews []protocol.BoardQuote `json:"quote_previews,omitempty"`
	QuoteCount    int                   `json:"quote_count,omitempty"`
	Pinned        bool                  `json:"pinned,omitempty"`
	PinnedAt      string                `json:"pinned_at,omitempty"`
	PinExpiresAt  string                `json:"pin_expires_at,omitempty"`
}

type boardReadView struct {
	Posts      []boardPostView `json:"posts"`
	NextBefore string          `json:"next_before,omitempty"`
}

func (s *toolSession) invokeBoard(name string, args json.RawMessage) (string, error) {
	req := boardArgs{BoardFilter: protocol.BoardFilter{Limit: protocol.BoardDefaultLimit}}
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return "", fmt.Errorf("tool arguments: %w", err)
	}
	read := name == "cv_board_read"
	if read {
		if req.Limit < 1 || req.Limit > protocol.BoardMaxLimit {
			return "", fmt.Errorf("limit must be between 1 and %d", protocol.BoardMaxLimit)
		}
		if !protocol.ValidBoardSort(req.Sort) {
			return "", fmt.Errorf("sort must be %s or %s", protocol.BoardSortNewest, protocol.BoardSortQuoted)
		}
		if req.Sort == protocol.BoardSortQuoted && req.Before != "" {
			return "", fmt.Errorf("before cannot be combined with %s sort", protocol.BoardSortQuoted)
		}
		if req.ID != "" {
			if !protocol.ValidBoardPostID(req.ID) {
				return "", fmt.Errorf("invalid board post id")
			}
			if req.Query != "" || req.Project != "" || req.Issue != "" || req.Before != "" || req.Mine || req.Worker != "" || req.Sort != "" || req.Pinned {
				return "", fmt.Errorf("id cannot be combined with other filters")
			}
		}
		if req.Worker != "" {
			if req.Mine {
				return "", fmt.Errorf("worker and mine cannot be combined")
			}
			if req.Project != "" && req.Project != s.team.job.Project.Name {
				return "", fmt.Errorf("worker only filters the current project")
			}
			req.Project = s.team.job.Project.Name
		}
	}
	// Keep the request context in the member's history, like every other tool.
	// Idle board visits record one compact summary back to the real member at
	// the end instead of appending raw tool arguments or full board pages.
	defer func() {
		if s.idleBoard {
			return
		}
		details := []string{req.Message, req.Query, req.Project, req.Issue, req.Worker, req.Before, req.ID, req.Sort}
		if read && req.Pinned {
			details = append(details, "pinned")
		}
		if !read {
			details = append(details, strings.Join(req.Quotes, ", "))
		}
		if line := strings.TrimSpace(strings.Join(details, " ")); line != "" {
			s.team.rememberCurrent(s.me, s.gen, name+" request — "+line)
		}
	}()
	var filter *protocol.BoardFilter
	action, text, query := "post", req.Message, ""
	if read {
		action, text, query, filter = "read", "", req.Query, &req.BoardFilter
	}
	posts, err := s.team.sink.Board(s.ctx, protocol.BoardRequest{
		ID: hexID(12), Agent: s.me.id, Role: s.me.role, Op: action,
		Text: text, Query: query, Filter: filter, Quotes: req.Quotes,
	})
	if err != nil {
		if !s.idleBoard {
			s.team.note(s.me.id, "board "+action+" failed: "+protocol.Diagnostic(err.Error())+". Continue without the board.")
		}
		return "", err
	}
	summary := action + " " + text + query
	if read && req.ID != "" {
		summary = action + " id=" + req.ID
	} else if read && (req.Sort != "" || req.Pinned) {
		var tags []string
		if req.Sort != "" {
			tags = append(tags, "sort="+req.Sort)
		}
		if req.Pinned {
			tags = append(tags, "pinned=true")
		}
		if query != "" {
			tags = append(tags, query)
		}
		summary = action + " " + strings.Join(tags, " ")
	}
	s.team.logf(s.logContext(), s.me.id, s.me.role, "board", "", oneLine(summary))
	if !read {
		if len(posts) == 0 || posts[0].ID == "" {
			return "", fmt.Errorf("board post returned no id")
		}
		if s.idleBoard && s.boardVisit != nil {
			s.boardVisit.recordPost(posts[0].ID)
		}
		out, e := json.Marshal(map[string]string{"id": posts[0].ID})
		return string(out), e
	}
	if s.idleBoard && s.boardVisit != nil {
		s.boardVisit.recordRead()
	}
	view := boardReadView{Posts: make([]boardPostView, 0, len(posts))}
	for _, post := range posts {
		view.Posts = append(view.Posts, boardPostView{
			ID: post.ID, Project: post.Project, Issue: post.Issue, Role: post.Role, Agent: post.Agent,
			AuthorDisplay: post.DisplayAuthor(), Time: post.Time, Text: post.Text,
			Quotes: post.Quotes, QuotePreviews: post.QuotePreviews,
			QuoteCount: post.QuoteCount, Pinned: post.Pinned, PinnedAt: post.PinnedAt, PinExpiresAt: post.PinExpiresAt,
		})
	}
	if len(posts) > 0 {
		view.NextBefore = posts[len(posts)-1].NextBefore // cursor of the last returned post only
	}
	out, err := json.Marshal(view)
	return string(out), err
}
