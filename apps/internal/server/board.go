package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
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
// position, persisted pin metadata, and visible incoming quote counts. The
// visible index is the single source of truth for visibility, dedup,
// cursors, quotes, citation counts, and pins; posts of projects this
// instance no longer hosts are absent from it.
type boardView struct {
	rows       []boardRecord
	visible    map[string]int
	pins       map[string]boardPinRecord
	quoteCount map[string]int
	now        time.Time
}

func (s *Server) loadBoard() (*boardView, error) {
	rows, e := entries[boardRecord](filepath.Join(s.root, "board"))
	if e != nil {
		return nil, e
	}
	pins, e := s.loadBoardPins()
	if e != nil {
		return nil, e
	}
	b := &boardView{
		rows:       rows,
		visible:    make(map[string]int, len(rows)),
		pins:       pins,
		quoteCount: make(map[string]int),
		now:        s.now(),
	}
	for i, row := range rows {
		if _, hosted := s.projects[row.Project]; hosted {
			b.visible[row.ID] = i
		}
	}
	for _, row := range rows {
		if _, ok := b.visible[row.ID]; !ok {
			continue
		}
		seen := make(map[string]struct{}, len(row.Quotes))
		for _, qid := range row.Quotes {
			if _, dup := seen[qid]; dup {
				continue
			}
			seen[qid] = struct{}{}
			if _, ok := b.visible[qid]; ok {
				b.quoteCount[qid]++
			}
		}
	}
	return b, nil
}

func parseBoardTime(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

// pinActive reports whether a persisted pin currently applies. Permanent
// pins (no expires_at) stay active; a malformed expiry never grants an
// indefinite pin, and expiry is exclusive at the exact instant.
func (b *boardView) pinActive(pin boardPinRecord) bool {
	if pin.ExpiresAt == "" {
		return true
	}
	expires := parseBoardTime(pin.ExpiresAt)
	if expires.IsZero() {
		return false
	}
	return b.now.Before(expires)
}

// orderIndices returns slice positions of visible rows in the requested
// deterministic order:
//   - "": pinned visible rows (pinned_at desc, then ingestion desc), then
//     unpinned visible rows (ingestion desc) unless pinnedOnly is true.
//   - "newest": strict ingestion desc order (no pin boost).
//   - "quoted": visible quote count desc, then ingestion desc.
func (b *boardView) orderIndices(sort string, pinnedOnly bool) []int {
	if sort == p.BoardSortNewest || sort == p.BoardSortQuoted {
		idx := make([]int, 0, len(b.visible))
		for i := len(b.rows) - 1; i >= 0; i-- {
			id := b.rows[i].ID
			if _, ok := b.visible[id]; !ok {
				continue
			}
			if pinnedOnly {
				if pin, pinned := b.pins[id]; !pinned || !b.pinActive(pin) {
					continue
				}
			}
			idx = append(idx, i)
		}
		if sort == p.BoardSortQuoted {
			slices.SortStableFunc(idx, func(a, c int) int {
				qa := b.quoteCount[b.rows[a].ID]
				qc := b.quoteCount[b.rows[c].ID]
				if qa != qc {
					return qc - qa
				}
				return c - a
			})
		}
		return idx
	}
	pinned := make([]int, 0, len(b.pins))
	var unpinned []int
	for i := len(b.rows) - 1; i >= 0; i-- {
		id := b.rows[i].ID
		if _, ok := b.visible[id]; !ok {
			continue
		}
		if pin, isPinned := b.pins[id]; isPinned && b.pinActive(pin) {
			pinned = append(pinned, i)
		} else if !pinnedOnly {
			unpinned = append(unpinned, i)
		}
	}
	slices.SortStableFunc(pinned, func(a, c int) int {
		ta := parseBoardTime(b.pins[b.rows[a].ID].PinnedAt)
		tc := parseBoardTime(b.pins[b.rows[c].ID].PinnedAt)
		if cmp := tc.Compare(ta); cmp != 0 {
			return cmp
		}
		return c - a
	})
	return append(pinned, unpinned...)
}

// Posts keeps Web Console search unpaged, using the same project visibility
// and pinned-first ordering as Agent reads even when a referenced project has
// since been removed.
func (s *Server) Posts(ctx context.Context, q string) ([]p.Post, error) {
	b, err := s.loadBoard()
	if err != nil {
		return nil, err
	}
	query := strings.ToLower(q)
	posts := []p.Post{}
	for _, i := range b.orderIndices("", false) {
		row := &b.rows[i]
		if query == "" || strings.Contains(strings.ToLower(row.Text), query) {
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
	v.QuoteCount = b.quoteCount[row.ID]
	if pin, ok := b.pins[row.ID]; ok && b.pinActive(pin) {
		v.Pinned = true
		v.PinnedAt = pin.PinnedAt
		v.PinExpiresAt = pin.ExpiresAt
	} else {
		v.Pinned = false
		v.PinnedAt = ""
		v.PinExpiresAt = ""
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
	if !p.ValidBoardSort(f.Sort) {
		return nil, errors.New("invalid board sort")
	}
	if f.Sort == p.BoardSortQuoted && f.Before != "" {
		return nil, errors.New("before cursor cannot be combined with quoted sort")
	}
	if f.ID != "" {
		if !p.ValidBoardPostID(f.ID) {
			return nil, errors.New("invalid board post id")
		}
		if r.Query != "" || f.Project != "" || f.Issue != "" || f.Before != "" || f.Mine || f.Worker != "" || f.Sort != "" || f.Pinned {
			return nil, errors.New("id filter cannot be combined with other filters")
		}
	}
	limit := p.BoardDefaultLimit
	if f.Limit > 0 {
		limit = min(f.Limit, p.BoardMaxLimit)
	}
	b, e := s.loadBoard()
	if e != nil {
		return nil, e
	}
	if f.ID != "" {
		// Nonexistent and unhosted-project IDs return the same error so
		// visibility never becomes an existence oracle.
		i, ok := b.visible[f.ID]
		if !ok {
			return nil, errors.New("unknown board post")
		}
		return []p.Post{b.rendered(&b.rows[i])}, nil
	}
	order := b.orderIndices(f.Sort, f.Pinned)
	start := 0
	if f.Before != "" {
		if _, ok := b.visible[f.Before]; !ok {
			return nil, errors.New("unknown board cursor")
		}
		pos := slices.IndexFunc(order, func(i int) bool { return b.rows[i].ID == f.Before })
		if pos < 0 {
			return nil, errors.New("unknown board cursor")
		}
		start = pos + 1
	}
	var mineID, marker string
	if me := s.memberProfile(key, j.Project.WorkerProfiles, r.Role, r.Agent); me != nil {
		mineID = me.ID
	} else {
		marker = hash(key, r.Role, r.Agent)
	}
	query := strings.ToLower(r.Query)
	out := []p.Post{}
	var size int
	for _, i := range order[start:] {
		row := &b.rows[i]
		if !matchBoard(row, f, j, mineID, marker) {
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
			if f.Sort != p.BoardSortQuoted {
				out[len(out)-1].NextBefore = out[len(out)-1].ID
			}
			break
		}
		out = append(out, v)
		size += len(encoded)
	}
	return out, nil
}

// cloneLeaseBindings copies the maps before updating a published snapshot.
func cloneLeaseBindings(l lease) lease {
	l.Bound = maps.Clone(l.Bound)
	l.BoundID = maps.Clone(l.BoundID)
	return l
}

// rememberMember records one Runner-asserted member identity in the
// claim's binding under the lease lock. The first registered role is
// canonical and the binding only grows.
func rememberMember(l *lease, agent, role string) bool {
	if agent == "" || agent == "[redacted]" || !snapshotWord.MatchString(agent) || containsClaimKey(agent) || p.Diagnostic(agent) != agent {
		return false
	}
	if role != "lead" && role != "worker" && role != "reviewer" {
		return false
	}
	if l.Bound == nil {
		l.Bound = make(map[string]string)
	}
	if _, seen := l.Bound[agent]; seen {
		return false
	}
	l.Bound[agent] = role
	return true
}

// bindRegisteredMember folds an authenticated Runner member registration —
// the Team's "profile" event, written before that member's session starts —
// into the claim's identity binding. Newer Runners also push a synchronous
// binding tick; this path keeps older Runners' first reads bound too. A
// profile event that names a member instance the acting claim's frozen
// snapshot actually contains additionally records the unified identity
// binding (identity_binding.go); anything else keeps the legacy path.
func (s *Server) bindRegisteredMember(key string, e p.Event) {
	role := e.Role
	if key == "" || role != "lead" && role != "worker" && role != "reviewer" {
		return
	}
	unlock := s.lockLeaseWrite(key)
	defer unlock()
	cur, ok := s.leaseSnapshot(key)
	if !ok || cur.Released || !s.now().Before(cur.Until) {
		return
	}
	n := cloneLeaseBindings(cur)
	changed := rememberMember(&n, e.Agent, role)
	if bindUnifiedMember(&n, e) {
		changed = true
	}
	if !changed {
		return
	}
	// A profile event replays on every dedup recovery, so a failed bind is
	// recoverable on the next replay: log a bounded, redacted diagnostic
	// and leave the published lease unchanged.
	if err := s.saveLease(&n); err != nil {
		slog.Error("board binding persist failed", "session", p.RunSession(key), "err", strings.ReplaceAll(Safe(err), key, "[claim]"))
	}
}

// boundIdentity resolves a board read's canonical (agent, role) from the
// claim's server-held member binding. Only authenticated Runner assertions
// (the synchronous registration tick and the member's profile event) write
// that binding; the BoardRequest's own identity fields are client-supplied
// and never trusted on their own. The binding must name the agent and the
// requested role: an unbound claim (before the Runner's first registration),
// an unknown agent, or a mismatched role are all refused before anything is
// read or archived. The caller holds no other server lock here: leases only,
// never under the archive lock.
func (s *Server) boundIdentity(key, agent, role string) (string, string, bool) {
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil || l.Released || l.Bound == nil {
		return "", "", false
	}
	boundRole, ok := l.Bound[agent]
	if !ok || boundRole != role {
		return "", "", false
	}
	return agent, boundRole, true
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
	if r.Op == "read" {
		// A read fact's reader identity comes from the binding, never from
		// the request fields: the Runner registers members before their
		// sessions start, and anything the binding does not name — including
		// any read before the first registration — is refused before
		// reading or archiving, so startup can never archive an unbound
		// identity. Posts keep their existing identity behavior: this gate
		// is the read archive's contract, not a new posting rule.
		agent, role, ok := s.boundIdentity(key, r.Agent, r.Role)
		if !ok {
			return nil, errors.New("unknown board member")
		}
		r.Agent, r.Role = agent, role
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
	v := p.Post{BoardRequest: r, Profile: s.memberProfile(key, j.Project.WorkerProfiles, r.Role, r.Agent), Time: s.now().UTC().Format(time.RFC3339Nano), Project: j.Project.Name, Issue: j.Issue.ID}
	rec := boardRecord{Post: v, Identity: hash(key, r.Role, r.Agent)}
	if err := s.record(filepath.Join(s.root, "board"), r.ID, rec); err != nil {
		return nil, err
	}
	return []p.Post{b.rendered(&rec)}, nil
}
