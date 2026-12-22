package server

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The runner's transport reads at most 16 MiB per response, so a board page
// stops early at the softer target and always keeps at least one post.
const boardPageLimit = 8 << 20

// boardRecord is the archived form of a post. Identity marks the posting
// claim with a server-private hash so temporary members stay scoped to one
// claim without the claim itself ever leaving the server. Older records
// without the marker keep their readability.
type boardRecord struct {
	p.Post
	Identity string `json:"identity,omitempty"`
}

// boardView is the in-memory state behind one board operation: archived
// records in ingestion order plus one index of hosted posts by slice
// position. The index is the single source of truth for visibility, dedup,
// cursors and quotes; posts of projects this instance no longer hosts are
// absent from it.
type boardView struct {
	rows    []boardRecord
	visible map[string]int
}

func (s *Server) loadBoard() (*boardView, error) {
	rows, e := entries[boardRecord](filepath.Join(s.root, "board"))
	if e != nil {
		return nil, e
	}
	b := &boardView{rows: rows, visible: make(map[string]int, len(rows))}
	for i, row := range rows {
		if _, hosted := s.projects[row.Project]; hosted {
			b.visible[row.ID] = i
		}
	}
	return b, nil
}

// Posts keeps Web Console search unpaged, using the same project visibility
// as Agent reads even when a referenced project has since been removed.
func (s *Server) Posts(ctx context.Context, q string) ([]p.Post, error) {
	b, err := s.loadBoard()
	if err != nil {
		return nil, err
	}
	query := strings.ToLower(q)
	posts := []p.Post{}
	for i := len(b.rows) - 1; i >= 0; i-- {
		row := &b.rows[i]
		if _, ok := b.visible[row.ID]; ok && (query == "" || strings.Contains(strings.ToLower(row.Text), query)) {
			posts = append(posts, b.publicPost(row))
		}
	}
	return posts, nil
}

func (b *boardView) publicPost(row *boardRecord) p.Post {
	v := row.Post
	v.Quotes = nil
	for _, id := range row.Quotes {
		if _, ok := b.visible[id]; ok {
			v.Quotes = append(v.Quotes, id)
		}
	}
	return v
}

func boardExcerpt(text string) string {
	n := 0
	for i := range text {
		if n == 120 {
			return text[:i] + "…"
		}
		n++
	}
	return text
}

// Search filters apply to the post, not its visible sources.
func (b *boardView) rendered(row *boardRecord) p.Post {
	v := b.publicPost(row)
	v.AuthorDisplay = v.DisplayAuthor()
	for _, id := range v.Quotes {
		q := &b.rows[b.visible[id]]
		v.QuotePreviews = append(v.QuotePreviews, p.BoardQuote{
			ID: id, Project: q.Project, Issue: q.Issue, Role: q.Role,
			AuthorDisplay: q.DisplayAuthor(), Excerpt: boardExcerpt(q.Text),
		})
	}
	return v
}

// matchBoard applies the read filter. Profiled workers are recognised by
// stable profile ID across tasks; a temporary identity, including Lead and
// Reviewer, matches only its own claim, role and agent. The worker filter is
// the Lead's view of the current project; hosted-project visibility is
// already decided by the board index.
func matchBoard(row *boardRecord, f *p.BoardFilter, j p.Job, mineID, marker string) bool {
	if f.Project != "" && row.Project != f.Project {
		return false
	}
	if f.Issue != "" && row.Issue != f.Issue {
		return false
	}
	switch {
	case f.Mine:
		if mineID != "" {
			return row.Profile != nil && row.Profile.ID == mineID
		}
		return row.Identity == marker
	case f.Worker != "":
		return row.Profile != nil && row.Profile.ID == f.Worker && row.Project == j.Project.Name
	}
	return true
}

// readBoard pages matching posts newest first. The cursor is a stored,
// currently visible post ID that excludes itself; an unknown or invisible
// cursor is an error. A page never crosses the runner's response bound.
func (s *Server) readBoard(key string, j p.Job, r p.BoardRequest) ([]p.Post, error) {
	f := r.Filter
	if f == nil {
		f = &p.BoardFilter{}
	}
	if f.Limit < 0 {
		return nil, errors.New("invalid board limit")
	}
	if f.Worker != "" && f.Mine {
		return nil, errors.New("worker and mine filters are mutually exclusive")
	}
	if f.Worker != "" && r.Role != "lead" {
		return nil, errors.New("worker filter requires the Lead")
	}
	if f.Worker != "" && f.Project != "" && f.Project != j.Project.Name {
		return nil, errors.New("worker filter must stay in the current project")
	}
	limit := p.BoardDefaultLimit
	if f.Limit > 0 {
		limit = min(f.Limit, p.BoardMaxLimit)
	}
	b, e := s.loadBoard()
	if e != nil {
		return nil, e
	}
	end := len(b.rows)
	if f.Before != "" {
		i, ok := b.visible[f.Before]
		if !ok {
			return nil, errors.New("unknown board cursor")
		}
		end = i
	}
	var mineID, marker string
	if me := profile(j.Project.WorkerProfiles, r.Role, r.Agent); me != nil {
		mineID = me.ID
	} else {
		marker = hash(key, r.Role, r.Agent)
	}
	query := strings.ToLower(r.Query)
	out := []p.Post{}
	var size int
	for i := end - 1; i >= 0; i-- {
		row := &b.rows[i]
		if _, ok := b.visible[row.ID]; !ok || !matchBoard(row, f, j, mineID, marker) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(row.Text), query) {
			continue
		}
		v := b.rendered(row)
		encoded, e := json.Marshal(v)
		if e != nil {
			return nil, e
		}
		if len(out) > 0 && (len(out) == limit || size+len(encoded) > boardPageLimit) {
			out[len(out)-1].NextBefore = out[len(out)-1].ID
			break
		}
		out = append(out, v)
		size += len(encoded)
	}
	return out, nil
}

// observedMember reports whether the claim's observed team snapshot names
// this (agent, role) pair. The snapshot is the server-held claim/member
// binding: the Runner reports its running members through the tick and the
// Server sanitizes and keeps it on the lease. The second result reports
// whether a snapshot has been observed at all — the lease may be too young
// to carry one, in which case no verdict exists. Callers hold no other
// server lock here: leases only, never under the archive lock.
func (s *Server) observedMember(key, agent, role string) (observed bool, bound bool) {
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil {
		return false, false
	}
	if l.snapshot == nil {
		return false, false
	}
	for _, m := range l.snapshot.Members {
		if m.ID == agent && m.Role == role {
			return true, true
		}
	}
	return false, true
}

func (s *Server) Board(ctx context.Context, key string, r p.BoardRequest) ([]p.Post, error) {
	j, e := s.current(key, false)
	if e != nil {
		return nil, e
	}
	if !s.board || !j.Board {
		return nil, errors.New("board disabled")
	}
	if r.Agent == "" || (r.Role != "lead" && r.Role != "worker" && r.Role != "reviewer") {
		return nil, errors.New("unknown board member")
	}
	// The request's identity fields are the client's word; the only
	// server-held member fact for a claim is the team snapshot the Runner
	// reports through its tick. Once one has been observed, an identity it
	// does not name is forged and refused before anything is read, posted
	// or archived. No snapshot yet keeps the checks above: the binding is
	// unavailable, not contradicted.
	if observed, bound := s.observedMember(key, r.Agent, r.Role); bound && !observed {
		return nil, errors.New("unknown board member")
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	if r.Op == "read" {
		posts, err := s.readBoard(key, j, r)
		// Observation rides on the read, never in front of it: capture
		// happens only for a successful read and cannot change its result.
		if err == nil {
			s.recordBoardRead(key, j, r, posts)
		}
		return posts, err
	}
	if r.Op != "post" || r.ID == "" || strings.TrimSpace(r.Text) == "" || len(r.Text) > 65536 || len(r.Quotes) > 20 {
		return nil, errors.New("invalid board post")
	}
	r.ID = hash(key, r.Agent, r.ID)
	b, e := s.loadBoard()
	if e != nil {
		return nil, e
	}
	if i, ok := b.visible[r.ID]; ok {
		old := &b.rows[i]
		if r.Text != old.Text || r.Role != old.Role || !slices.Equal(r.Quotes, old.Quotes) {
			return nil, errors.New("post ID conflict")
		}
		return []p.Post{b.rendered(old)}, nil
	}
	for _, id := range r.Quotes {
		if _, ok := b.visible[id]; !ok {
			return nil, errors.New("quoted post unavailable")
		}
	}
	r.Filter, r.Query = nil, ""
	v := p.Post{BoardRequest: r, Profile: profile(j.Project.WorkerProfiles, r.Role, r.Agent), Time: s.now().UTC().Format(time.RFC3339Nano), Project: j.Project.Name, Issue: j.Issue.ID}
	rec := boardRecord{Post: v, Identity: hash(key, r.Role, r.Agent)}
	if err := s.record(filepath.Join(s.root, "board"), r.ID, rec); err != nil {
		return nil, err
	}
	return []p.Post{b.rendered(&rec)}, nil
}
