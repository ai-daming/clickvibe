package server

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Board-read capture -------------------------------------------------------
//
// Board reads are observed facts, not state: archiving one must never
// change what the agent's cv_board_read returns, and a failed archive
// write is a bounded diagnostic on the server, not a read failure.

// recordBoardRead archives one trusted read fact under board_reads/.
// Identity comes from the current claim and project configuration only;
// the record is written inside the caller's archive lock. A write
// failure is logged redacted and single-line, and the read result is
// returned untouched either way (failure contract #698).
func (s *Server) recordBoardRead(key string, j p.Job, r p.BoardRequest, posts []p.Post) {
	ids := make([]string, len(posts))
	for i, post := range posts {
		ids[i] = post.ID
	}
	rec := p.BoardRead{
		ID:      hash("board_read", key, strconv.FormatInt(time.Now().UnixNano(), 10)),
		Time:    s.now().UTC().Format(time.RFC3339Nano),
		Project: j.Project.Name,
		Issue:   j.Issue.ID,
		Role:    r.Role,
		Agent:   r.Agent,
		Profile: s.memberProfile(key, j.Project.WorkerProfiles, r.Role, r.Agent),
		Query:   r.Query,
		Filter:  r.Filter,
		PostIDs: ids,
	}
	if rec.PostIDs == nil {
		rec.PostIDs = []string{}
	}
	if err := s.record(filepath.Join(s.root, "board_reads"), rec.ID, rec); err != nil {
		slog.Error("board read archive failed", "err", Safe(err))
	}
}

// BoardReads serves the admin read query over the archived facts.
// Newest first; the clamping default-and-max limit mirrors the board's.
// Hosted-project visibility is applied on both the records (a read made
// by a claim of a since-removed project stays hidden) and their
// PostIDs (posts of removed projects never leak through a query). The
// board feature switch does not gate this path: persisted history
// stays readable while disabled. A missing archive is an empty result.
func (s *Server) BoardReads(ctx context.Context, f p.BoardReadFilter) ([]p.BoardRead, error) {
	if f.Limit < 0 {
		return nil, errBoardReadFilter("invalid board read limit")
	}
	limit := p.BoardDefaultLimit
	if f.Limit > 0 {
		limit = min(f.Limit, p.BoardMaxLimit)
	}
	rows, e := entries[p.BoardRead](filepath.Join(s.root, "board_reads"))
	if e != nil {
		return nil, e
	}
	// A record the archive decoded but that carries no server-assigned ID
	// or time is malformed, not empty: serving it (or silently skipping it)
	// would hide a broken archive behind plausible output.
	for i := range rows {
		if rows[i].ID == "" || rows[i].Time == "" {
			return nil, fmt.Errorf("malformed board read record: missing id or time")
		}
	}
	b, e := s.loadBoard()
	if e != nil {
		return nil, e
	}
	out := []p.BoardRead{}
	seenCursor := f.Before == ""
	for i := len(rows) - 1; i >= 0; i-- {
		row := &rows[i]
		_, hosted := s.projects[row.Project]
		if !seenCursor {
			if row.ID == f.Before {
				// A cursor naming a hidden record is indistinguishable from
				// a cursor naming nothing: resolving it before the hosting
				// check would turn visibility into an existence oracle.
				if !hosted {
					return nil, errBoardReadFilter("unknown board read cursor")
				}
				seenCursor = true
			}
			continue
		}
		if !hosted {
			continue
		}
		ids := make([]string, 0, len(row.PostIDs))
		for _, id := range row.PostIDs {
			if _, ok := b.visible[id]; ok {
				ids = append(ids, id)
			}
		}
		if !matchBoardRead(row, f, ids) {
			continue
		}
		out = append(out, p.BoardRead{ID: row.ID, Time: row.Time, Project: row.Project, Issue: row.Issue, Role: row.Role, Agent: row.Agent, Profile: row.Profile, Query: row.Query, Filter: row.Filter, PostIDs: ids})
		if len(out) == limit {
			break
		}
	}
	if !seenCursor {
		return nil, errBoardReadFilter("unknown board read cursor")
	}
	return out, nil
}

// matchBoardRead applies the stored-filter fields. Post selects the reads
// that served that post (as written — the visibility trim above decides
// what the query exposes).
func matchBoardRead(row *p.BoardRead, f p.BoardReadFilter, postIDs []string) bool {
	if f.Project != "" && row.Project != f.Project {
		return false
	}
	if f.Issue != "" && row.Issue != f.Issue {
		return false
	}
	if f.Role != "" && row.Role != f.Role {
		return false
	}
	if f.Agent != "" && row.Agent != f.Agent {
		return false
	}
	if f.Post != "" && !slices.Contains(postIDs, f.Post) {
		return false
	}
	return true
}

// errBoardReadFilter marks a bad client filter with the shared protocol
// sentinel, so the HTTP layer maps it to 400 instead of a desk failure.
func errBoardReadFilter(msg string) error {
	return fmt.Errorf("%w: %s", p.ErrBoardReadFilter, msg)
}

// BoardReadReader is served by the Server's archive directly.
var _ p.BoardReadReader = (*Server)(nil)
