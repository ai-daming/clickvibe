package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type boardEnv struct {
	s    *Server
	root string
	demo p.Project
	fd   *fixture
}

// boardRepo prepares one local project with the given claimable issues.
func boardRepo(t *testing.T, name string, ids ...string) (p.Project, *fixture) {
	t.Helper()
	d := testRepo(t)
	f := &fixture{base: seed.base}
	for _, id := range ids {
		f.issues = append(f.issues, p.Issue{ID: id, Title: "work", Body: "goal"})
	}
	return p.Project{Name: name, Kind: "local", Path: d, Base: "main"}, f
}

// boardEnvFor hosts two projects whose worker rosters share a stable profile
// ID, so identity, visibility and quote rules can be exercised across tasks
// and projects. Every project offers three claimable tasks, because claiming
// one project cancels the other's offered task on the way.
func boardEnvFor(t *testing.T) boardEnv {
	t.Helper()
	demo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	demo.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "小明"}}
	beta, fb := boardRepo(t, "beta", "t1", "t2", "t3")
	beta.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "Beta明"}}
	root := t.TempDir()
	s, err := New(root, []p.Project{demo, beta}, map[string]p.Host{"demo": fd, "beta": fb}, true)
	if err != nil {
		t.Fatal(err)
	}
	return boardEnv{s: s, root: root, demo: demo, fd: fd}
}

func claimFor(t *testing.T, e boardEnv, project string) p.Job {
	t.Helper()
	for range 3 {
		j, err := e.s.Claim(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if j.Claim == "" {
			break
		}
		if j.Project.Name == project {
			return j
		}
		if err := e.s.Act(t.Context(), p.Action{Project: j.Project.Name, Issue: j.Issue.ID, Action: "cancel"}); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatalf("no claim for %s", project)
	return p.Job{}
}

func boardPost(t *testing.T, e boardEnv, key, agent, role, id, text string, quotes ...string) p.Post {
	t.Helper()
	ps, err := e.s.Board(t.Context(), key, p.BoardRequest{Op: "post", Agent: agent, Role: role, ID: id, Text: text, Quotes: quotes})
	if err != nil || len(ps) != 1 {
		t.Fatal(ps, err)
	}
	return ps[0]
}

func boardRead(t *testing.T, e boardEnv, key, agent, role, query string, f *p.BoardFilter) []p.Post {
	t.Helper()
	// Register the reader with the claim the way the running Team does
	// before a member's session starts; tests exercising the unbound or
	// forged paths call Board directly instead.
	observeTeamSnapshot(t, e, key, teamSnapshotWith(p.MemberSnapshot{ID: agent, Role: role, State: "running"}))
	ps, err := e.s.Board(t.Context(), key, p.BoardRequest{Op: "read", Agent: agent, Role: role, Query: query, Filter: f})
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func TestBoardReadPagination(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	for i := range 25 {
		boardPost(t, e, j.Claim, "api", "worker", fmt.Sprintf("p%02d", i), fmt.Sprintf("msg p%02d", i))
	}
	page := boardRead(t, e, j.Claim, "api", "worker", "", nil)
	if len(page) != 20 {
		t.Fatalf("default limit: %d posts", len(page))
	}
	if page[0].Text != "msg p24" || page[19].Text != "msg p05" {
		t.Fatalf("newest-first order: %q .. %q", page[0].Text, page[19].Text)
	}
	for i, v := range page[:19] {
		if v.NextBefore != "" {
			t.Fatalf("post %d carries a cursor: %q", i, v.NextBefore)
		}
	}
	if page[19].NextBefore != page[19].ID || page[19].ID == "" {
		t.Fatalf("next cursor %q on id %q", page[19].NextBefore, page[19].ID)
	}
	rest := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Before: page[19].NextBefore})
	if len(rest) != 5 || rest[0].Text != "msg p04" || rest[4].Text != "msg p00" || rest[4].NextBefore != "" {
		t.Fatalf("cursor page: %+v", rest)
	}
	if tail := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Before: rest[4].ID}); len(tail) != 0 {
		t.Fatalf("exhausted page: %+v", tail)
	}
	if all := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Limit: 101}); len(all) != 25 || all[0].Text != "msg p24" {
		t.Fatalf("limit above count: %d posts", len(all))
	}
	if q := boardRead(t, e, j.Claim, "api", "worker", "p2", nil); len(q) != 5 || q[0].Text != "msg p24" || q[4].Text != "msg p20" || q[4].NextBefore != "" {
		t.Fatalf("query page: %+v", q)
	}
	for _, f := range []*p.BoardFilter{{Limit: -1}, {Before: "bogus"}} {
		if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: f}); err == nil {
			t.Fatalf("expected an error for %+v", f)
		}
	}
	// The Web search stays whole-result, without pagination or read metadata.
	all, err := e.s.Posts(t.Context(), "")
	if err != nil || len(all) != 25 || all[0].AuthorDisplay != "" || all[0].QuotePreviews != nil || all[0].NextBefore != "" {
		t.Fatalf("web posts: %d results %+v %v", len(all), all[0], err)
	}
}

func TestBoardReadLimitCap(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	for i := range 102 {
		boardPost(t, e, j.Claim, "api", "worker", fmt.Sprintf("m%03d", i), fmt.Sprintf("bulk %03d", i))
	}
	page := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Limit: 102})
	if len(page) != 100 || page[0].Text != "bulk 101" || page[99].NextBefore != page[99].ID {
		t.Fatalf("capped page: %d posts, cursor %q", len(page), page[99].NextBefore)
	}
}

func TestBoardReadPageBound(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	text := strings.Repeat("<", 1<<16) // escapes to 6 bytes per rune in JSON
	v := p.Post{BoardRequest: p.BoardRequest{ID: "big00", Agent: "api", Role: "worker", Op: "post", Text: text}, Time: e.s.now().UTC().Format(time.RFC3339Nano), Project: "demo", Issue: j.Issue.ID}
	escaped, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	// All records have equal-length IDs and identical remaining fields.
	if total := 60 * len(escaped); total <= 16<<20 {
		t.Fatalf("fixture must exceed the node limit when escaped: %d", total)
	}
	dir := filepath.Join(e.root, "board")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Seed compact, valid JSON on disk. Board must still escape the same
	// content and enforce the full response size when reading every page.
	var record bytes.Buffer
	enc := json.NewEncoder(&record)
	enc.SetEscapeHTML(false)
	for i := range 60 {
		v.ID = fmt.Sprintf("big%02d", i)
		record.Reset()
		if err := enc.Encode(v); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, v.ID+".json"), record.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	page := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Limit: 100})
	blob, err := json.Marshal(page)
	if err != nil || len(blob) == 0 {
		t.Fatal(err)
	}
	if len(blob) >= 16<<20 {
		t.Fatalf("page breaches the node limit: %d bytes", len(blob))
	}
	if len(page) < 2 || len(page) >= 60 {
		t.Fatalf("page must stop early with several posts: %d", len(page))
	}
	last := page[len(page)-1]
	if last.NextBefore == "" || last.NextBefore != last.ID {
		t.Fatalf("page must continue from the last post: %q", last.NextBefore)
	}
	seen, read := map[string]bool{}, 0
	add := func(ps []p.Post) {
		for _, v := range ps {
			if seen[v.ID] {
				t.Fatalf("post %q read twice", v.ID)
			}
			seen[v.ID] = true
			read++
		}
	}
	add(page)
	for before := last.NextBefore; ; {
		ps := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Limit: 100, Before: before})
		if len(ps) == 0 {
			t.Fatalf("cursor %q returned an empty page", before)
		}
		add(ps)
		tail := ps[len(ps)-1]
		if tail.NextBefore == "" {
			break
		}
		before = tail.NextBefore
	}
	if read != 60 || len(seen) != 60 {
		t.Fatalf("continuation read %d posts (%d unique), want 60", read, len(seen))
	}
}

func TestBoardReadFiltersAndVisibility(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	jd := claimFor(t, e, "demo")
	jb := claimFor(t, e, "beta")
	d := boardPost(t, e, jd.Claim, "api", "worker", "d1", "demo root")
	b := boardPost(t, e, jb.Claim, "api", "worker", "b1", "beta root", d.ID)
	r := boardPost(t, e, jd.Claim, "api", "worker", "d2", "demo reply", b.ID, d.ID)
	page := boardRead(t, e, jd.Claim, "api", "worker", "", nil)
	if len(page) != 3 || page[0].ID != r.ID || page[1].ID != b.ID || page[2].ID != d.ID {
		t.Fatalf("hosted projects by default: %+v", page)
	}
	// Quote previews stay in reference order, one layer, with author display.
	if got := r.QuotePreviews; len(got) != 2 || got[0].ID != b.ID || got[1].ID != d.ID {
		t.Fatalf("quote order: %+v", got)
	}
	if q := r.QuotePreviews[0]; q.Project != "beta" || q.Issue != jb.Issue.ID || q.Role != "worker" || q.AuthorDisplay != "Beta明" || q.Excerpt != "beta root" {
		t.Fatalf("cross-project quote: %+v", q)
	}
	if q := r.QuotePreviews[1]; q.AuthorDisplay != "小明" || strings.Contains(q.Excerpt, "…") {
		t.Fatalf("same-project quote: %+v", q)
	}
	if got := r.AuthorDisplay; got != "小明" {
		t.Fatalf("author display: %q", got)
	}
	if got := b.AuthorDisplay; got != "Beta明" {
		t.Fatalf("beta author display: %q", got)
	}
	// Exact project and issue filters.
	if page = boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Project: "demo"}); len(page) != 2 {
		t.Fatalf("project filter: %+v", page)
	}
	// A filter must not mask a cross-project quote.
	if q := page[0].QuotePreviews; len(q) != 2 || q[0].Project != "beta" {
		t.Fatalf("filtered cross-project quote: %+v", q)
	}
	if page = boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Project: "demo", Issue: jd.Issue.ID}); len(page) != 2 {
		t.Fatalf("issue filter: %+v", page)
	}
	if page = boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Project: "beta"}); len(page) != 1 || page[0].ID != b.ID {
		t.Fatalf("beta filter: %+v", page)
	}
	for _, f := range []*p.BoardFilter{{Project: "missing"}, {Issue: "other"}} {
		if page = boardRead(t, e, jd.Claim, "api", "worker", "", f); len(page) != 0 {
			t.Fatalf("empty filter result for %+v: %+v", f, page)
		}
	}
}

func TestBoardReadIdentity(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j1 := claimFor(t, e, "demo")
	boardPost(t, e, j1.Claim, "api", "worker", "a1", "backend one")
	boardPost(t, e, j1.Claim, "ghost", "worker", "g1", "ghost one")
	boardPost(t, e, j1.Claim, "rev", "reviewer", "r1", "review one")
	boardPost(t, e, j1.Claim, "cap", "lead", "l1", "lead one")
	if err := e.s.Act(t.Context(), p.Action{Project: "demo", Issue: j1.Issue.ID, Action: "cancel"}); err != nil {
		t.Fatal(err)
	}
	j2 := claimFor(t, e, "demo")
	boardPost(t, e, j2.Claim, "api", "worker", "a2", "backend two")
	g2 := boardPost(t, e, j2.Claim, "ghost", "worker", "g2", "ghost two")
	boardPost(t, e, j2.Claim, "rev", "reviewer", "r2", "review two")
	boardPost(t, e, j2.Claim, "cap", "lead", "l2", "lead two")
	if got := boardRead(t, e, j2.Claim, "api", "worker", "", &p.BoardFilter{Mine: true}); len(got) != 2 || got[0].Text != "backend two" || got[1].Text != "backend one" {
		t.Fatalf("profiled worker across tasks: %+v", got)
	}
	if got := boardRead(t, e, j2.Claim, "ghost", "worker", "", &p.BoardFilter{Mine: true}); len(got) != 1 || got[0].Text != "ghost two" {
		t.Fatalf("unprofiled worker stays claim-scoped: %+v", got)
	}
	if got := boardRead(t, e, j2.Claim, "rev", "reviewer", "", &p.BoardFilter{Mine: true}); len(got) != 1 || got[0].Text != "review two" {
		t.Fatalf("reviewer stays claim-scoped: %+v", got)
	}
	if got := boardRead(t, e, j2.Claim, "cap", "lead", "", &p.BoardFilter{Mine: true}); len(got) != 1 || got[0].Text != "lead two" {
		t.Fatalf("lead stays claim-scoped: %+v", got)
	}
	if got := boardRead(t, e, j2.Claim, "cap", "lead", "", &p.BoardFilter{Worker: "backend"}); len(got) != 2 || got[0].Text != "backend two" || got[1].Text != "backend one" {
		t.Fatalf("worker filter by profile ID: %+v", got)
	}
	if _, err := e.s.Board(t.Context(), j2.Claim, p.BoardRequest{Op: "read", Agent: "cap", Role: "lead", Filter: &p.BoardFilter{Worker: "backend", Mine: true}}); err == nil {
		t.Fatal("worker and mine must be mutually exclusive")
	}
	if _, err := e.s.Board(t.Context(), j2.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Worker: "backend"}}); err == nil {
		t.Fatal("worker filter is Lead-only")
	}
	if _, err := e.s.Board(t.Context(), j2.Claim, p.BoardRequest{Op: "read", Agent: "cap", Role: "lead", Filter: &p.BoardFilter{Worker: "backend", Project: "beta"}}); err == nil {
		t.Fatal("worker filter must stay in the current project")
	}
	// Display falls back to the posting agent, on posts and on quotes.
	qg := boardPost(t, e, j2.Claim, "rev", "reviewer", "qg", "cite ghost", g2.ID)
	if qg.AuthorDisplay != "rev" || len(qg.QuotePreviews) != 1 || qg.QuotePreviews[0].AuthorDisplay != "ghost" {
		t.Fatalf("agent fallback display: %+v", qg)
	}
	// The same stable profile ID in another project stays outside the Lead's
	// current project when filtering workers.
	jb := claimFor(t, e, "beta")
	bb := boardPost(t, e, jb.Claim, "api", "worker", "bb", "beta backend")
	if got := boardRead(t, e, j2.Claim, "cap", "lead", "", &p.BoardFilter{Worker: "backend"}); len(got) != 2 {
		t.Fatalf("worker filter must stay in the current project: %+v", got)
	}
	if bb.AuthorDisplay != "Beta明" {
		t.Fatalf("beta profile snapshot: %q", bb.AuthorDisplay)
	}
}

func TestBoardQuotePreviews(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	long := strings.Repeat("用", 130)
	a := boardPost(t, e, j.Claim, "api", "worker", "a", "root cause")
	b := boardPost(t, e, j.Claim, "api", "worker", "b", long, a.ID)
	c := boardPost(t, e, j.Claim, "ghost", "worker", "c", "summary", b.ID)
	if q := c.QuotePreviews; len(q) != 1 || q[0].ID != b.ID || q[0].AuthorDisplay != "小明" {
		t.Fatalf("one layer: %+v", q)
	}
	if got := c.QuotePreviews[0].Excerpt; got != strings.Repeat("用", 120)+"…" {
		t.Fatalf("excerpt: %d runes", len([]rune(got)))
	}
	if q := b.QuotePreviews; len(q) != 1 || q[0].ID != a.ID || q[0].Excerpt != "root cause" || strings.Contains(q[0].Excerpt, "…") {
		t.Fatalf("inner layer: %+v", q)
	}
	if c.AuthorDisplay != "ghost" {
		t.Fatalf("fallback display must be the posting agent: %q", c.AuthorDisplay)
	}
	// Quotes into projects the instance no longer hosts are dropped, while
	// the stored posts themselves stay readable.
	jb := claimFor(t, e, "beta")
	bq := boardPost(t, e, jb.Claim, "api", "worker", "bq", "beta root")
	dq := boardPost(t, e, j.Claim, "ghost", "worker", "dq", "demo cites beta", bq.ID)
	// Idempotency compares the complete stored quotes, including quotes that
	// the receipt previews would filter.
	same, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "post", Agent: "ghost", Role: "worker", ID: "dq", Text: "demo cites beta", Quotes: []string{bq.ID}})
	if err != nil || len(same) != 1 || same[0].ID != dq.ID {
		t.Fatalf("idempotent repost: %+v %v", same, err)
	}
	if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "post", Agent: "ghost", Role: "worker", ID: "dq", Text: "demo cites beta"}); err == nil {
		t.Fatal("changed quotes must conflict")
	}
	page := boardRead(t, e, j.Claim, "ghost", "worker", "", &p.BoardFilter{Project: "demo"})
	if len(page) != 4 || page[0].ID != dq.ID || page[0].QuotePreviews[0].Project != "beta" {
		t.Fatalf("cross-project quote under a project filter: %+v", page)
	}
	s2, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	e.s = s2
	page = boardRead(t, e, j.Claim, "ghost", "worker", "", nil)
	if len(page) != 4 || len(page[0].QuotePreviews) != 0 || len(page[0].Quotes) != 0 {
		t.Fatalf("quotes into unhosted projects: %+v", page)
	}
	replay, err := s2.Board(t.Context(), j.Claim, p.BoardRequest{Op: "post", Agent: "ghost", Role: "worker", ID: "dq", Text: "demo cites beta", Quotes: []string{bq.ID}})
	if err != nil || len(replay) != 1 || replay[0].ID != dq.ID || len(replay[0].Quotes) != 0 {
		t.Fatalf("replay after project removal: %+v %v", replay, err)
	}
	if ps, err := e.s.Posts(t.Context(), "beta root"); err != nil || len(ps) != 0 {
		t.Fatalf("unhosted posts stay hidden: %d %v", len(ps), err)
	}
	if ps, err := e.s.Posts(t.Context(), "demo cites beta"); err != nil || len(ps) != 1 || len(ps[0].Quotes) != 0 {
		t.Fatalf("web references to removed project: %+v %v", ps, err)
	}
	if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "ghost", Role: "worker", Filter: &p.BoardFilter{Before: bq.ID}}); err == nil {
		t.Fatal("a post of an invisible project cannot be a cursor")
	}
}

func TestBoardIdentityMarkerStaysPrivate(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	// Read-only request fields must never persist with the post.
	marked, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "post", Agent: "ghost", Role: "worker", ID: "g", Text: "marked", Query: "leak", Filter: &p.BoardFilter{Limit: 5}})
	if err != nil || len(marked) != 1 {
		t.Fatal(marked, err)
	}
	files, err := os.ReadDir(filepath.Join(e.root, "board"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	data, err := os.ReadFile(filepath.Join(e.root, "board", files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err = json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	marker, _ := row["identity"].(string)
	if len(marker) != 64 || marker == j.Claim {
		t.Fatalf("server-private marker: %q", marker)
	}
	for _, leaked := range []string{"filter", "query"} {
		if _, ok := row[leaked]; ok {
			t.Fatalf("read field %q persisted with the post", leaked)
		}
	}
	blob, err := json.Marshal(boardRead(t, e, j.Claim, "ghost", "worker", "", &p.BoardFilter{Mine: true}))
	if err != nil || len(blob) == 0 {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), j.Claim) || strings.Contains(string(blob), "identity") {
		t.Fatalf("claim or marker leaked: %s", blob)
	}
	if mine := boardRead(t, e, j.Claim, "ghost", "worker", "", &p.BoardFilter{Mine: true}); len(mine) != 1 || mine[0].Text != "marked" {
		t.Fatalf("marker-based mine: %+v", mine)
	}
}

func TestBoardReadGuards(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "api", "worker", "p", "text")
	if _, err := e.s.Board(t.Context(), "stale", p.BoardRequest{Op: "read", Agent: "api", Role: "worker"}); !errors.Is(err, ErrStale) {
		t.Fatalf("stale claim read: %v", err)
	}
	if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: ""}); err == nil {
		t.Fatal("board member required")
	}
}

func TestBoardDisabled(t *testing.T) {
	t.Parallel()
	pr, f := boardRepo(t, "demo", "opaque")
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(j, err)
	}
	if _, err := s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker"}); err == nil {
		t.Fatal("disabled board must fail reads")
	}
	if _, err := s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "post", Agent: "api", Role: "worker", ID: "x", Text: "t"}); err == nil {
		t.Fatal("disabled board must fail posts")
	}
}

func TestBoardReadByIDAndVisibility(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	jd := claimFor(t, e, "demo")
	jb := claimFor(t, e, "beta")
	betaPost := boardPost(t, e, jb.Claim, "api", "worker", "b1", "beta secret body")
	longText := "full demo body " + strings.Repeat("字", 150)
	demoPost := boardPost(t, e, jd.Claim, "api", "worker", "d1", longText, betaPost.ID)
	observeTeamSnapshot(t, e, jd.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "api", Role: "worker", State: "running"},
		p.MemberSnapshot{ID: "cap", Role: "lead", State: "running"},
	))

	// Exact ID read returns the full post with quotes and previews, no cursor, and no private identity marker.
	got := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{ID: demoPost.ID, Limit: 20})
	if len(got) != 1 || got[0].ID != demoPost.ID || got[0].Text != longText || got[0].NextBefore != "" {
		t.Fatalf("read by id mismatch: %+v", got)
	}
	if got[0].AuthorDisplay != "小明" || len(got[0].Quotes) != 1 || got[0].Quotes[0] != betaPost.ID || len(got[0].QuotePreviews) != 1 || got[0].QuotePreviews[0].Excerpt != "beta secret body" {
		t.Fatalf("read by id quote fields mismatch: %+v", got[0])
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), jd.Claim) || strings.Contains(string(raw), "identity") {
		t.Fatalf("claim or identity leaked: %s", raw)
	}

	// Reading by ID records a board_reads fact with filter.id and the served post ID.
	reads := archivedBoardReads(t, e.root)
	if len(reads) != 1 || reads[0].Filter == nil || reads[0].Filter.ID != demoPost.ID || len(reads[0].PostIDs) != 1 || reads[0].PostIDs[0] != demoPost.ID {
		t.Fatalf("board read record mismatch: %+v", reads)
	}
	if reads[0].Agent != "api" || reads[0].Role != "worker" || reads[0].Project != "demo" {
		t.Fatalf("board read identity mismatch: %+v", reads[0])
	}

	// Cross-project visible post can also be read by exact ID; mine=false is accepted.
	cross := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{ID: betaPost.ID, Mine: false})
	if len(cross) != 1 || cross[0].ID != betaPost.ID || cross[0].Text != "beta secret body" {
		t.Fatalf("cross-project read by id mismatch: %+v", cross)
	}
	if n := len(archivedBoardReads(t, e.root)); n != 2 {
		t.Fatalf("expected 2 read records, got %d", n)
	}

	// Prefix of a valid ID, missing ID, malformed IDs, and conflicting filters all fail without recording reads.
	var missingErr error
	if _, missingErr = e.s.Board(t.Context(), jd.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: "does-not-exist"}}); missingErr == nil || missingErr.Error() != "unknown board post" {
		t.Fatalf("missing id error: %v", missingErr)
	}
	if _, err := e.s.Board(t.Context(), jd.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: demoPost.ID[:8]}}); err == nil || err.Error() != "unknown board post" {
		t.Fatalf("prefix must not match: %v", err)
	}
	for _, bad := range []string{"   ", "bad id", "bad\nid", "bad\x00id", strings.Repeat("a", p.BoardMaxIDLen+1)} {
		if _, err := e.s.Board(t.Context(), jd.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: bad}}); err == nil || err.Error() != "invalid board post id" {
			t.Fatalf("expected invalid board post id for %q, got %v", bad, err)
		}
	}
	for _, req := range []p.BoardRequest{
		{Op: "read", Agent: "api", Role: "worker", Query: "demo", Filter: &p.BoardFilter{ID: demoPost.ID}},
		{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: demoPost.ID, Project: "demo"}},
		{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: demoPost.ID, Issue: jd.Issue.ID}},
		{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: demoPost.ID, Before: betaPost.ID}},
		{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: demoPost.ID, Mine: true}},
		{Op: "read", Agent: "cap", Role: "lead", Filter: &p.BoardFilter{ID: demoPost.ID, Worker: "backend"}},
	} {
		if _, err := e.s.Board(t.Context(), jd.Claim, req); err == nil || err.Error() != "id filter cannot be combined with other filters" {
			t.Fatalf("expected conflict error for %+v, got %v", req, err)
		}
	}
	if _, err := e.s.Board(t.Context(), jd.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: demoPost.ID, Limit: -1}}); err == nil || err.Error() != "invalid board limit" {
		t.Fatalf("expected invalid board limit, got %v", err)
	}
	// Unbound/forged member cannot read by ID.
	if _, err := e.s.Board(t.Context(), jd.Claim, p.BoardRequest{Op: "read", Agent: "ghost", Role: "worker", Filter: &p.BoardFilter{ID: demoPost.ID}}); err == nil || err.Error() != "unknown board member" {
		t.Fatalf("expected unknown board member, got %v", err)
	}
	if n := len(archivedBoardReads(t, e.root)); n != 2 {
		t.Fatalf("failed id reads must record nothing: %d", n)
	}

	// Remove beta from hosted projects: betaPost becomes invisible with the same error as a missing ID,
	// demoPost stays readable with its quote to betaPost stripped, and disabled board still rejects ID reads.
	s2, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	e.s = s2
	observeTeamSnapshot(t, e, jd.Claim, teamSnapshotWith(p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}))
	if _, err := s2.Board(t.Context(), jd.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: betaPost.ID}}); err == nil || err.Error() != missingErr.Error() || strings.Contains(err.Error(), "beta") {
		t.Fatalf("unhosted id must match missing id error without leaking content: %v", err)
	}
	if n := len(archivedBoardReads(t, e.root)); n != 2 {
		t.Fatalf("invisible id read must record nothing: %d", n)
	}
	surviving := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{ID: demoPost.ID})
	if len(surviving) != 1 || surviving[0].Text != longText || len(surviving[0].Quotes) != 0 || len(surviving[0].QuotePreviews) != 0 {
		t.Fatalf("visible post with removed-project quote: %+v", surviving)
	}
	// Normal reads keep working after failed ID reads.
	if list := boardRead(t, e, jd.Claim, "api", "worker", "", nil); len(list) != 1 || list[0].ID != demoPost.ID {
		t.Fatalf("normal list after id reads: %+v", list)
	}
	// Disabled board still gates reads by ID.
	sOff, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sOff.Board(t.Context(), jd.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: demoPost.ID}}); err == nil || !strings.Contains(err.Error(), "board disabled") {
		t.Fatalf("disabled board must fail id read: %v", err)
	}
}
