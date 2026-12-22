package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func boardReadsDir(root string) string { return filepath.Join(root, "board_reads") }

func archivedBoardReads(t *testing.T, root string) []p.BoardRead {
	t.Helper()
	rows, err := entries[p.BoardRead](boardReadsDir(root))
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func boardReadQuery(t *testing.T, s *Server, f p.BoardReadFilter) []p.BoardRead {
	t.Helper()
	rows, err := s.BoardReads(t.Context(), f)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestBoardReadCapture(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "api", "worker", "p1", "first post")
	boardPost(t, e, j.Claim, "api", "worker", "p2", "second post")

	page := boardRead(t, e, j.Claim, "api", "worker", "post", &p.BoardFilter{Project: "demo"})
	if len(page) != 2 {
		t.Fatalf("read page: %+v", page)
	}
	rows := archivedBoardReads(t, e.root)
	if len(rows) != 1 {
		t.Fatalf("one read, one record: %d", len(rows))
	}
	row := rows[0]
	if row.Time == "" {
		t.Fatal("record carries a timestamp")
	}
	if row.Project != "demo" || row.Issue != j.Issue.ID || row.Role != "worker" || row.Agent != "api" {
		t.Fatalf("reader identity from the claim: %+v", row)
	}
	if row.Profile == nil || row.Profile.ID != "backend" || row.Profile.Name != "小明" {
		t.Fatalf("stable profile bound: %+v", row.Profile)
	}
	if row.Query != "post" || row.Filter == nil || row.Filter.Project != "demo" {
		t.Fatalf("query conditions recorded: %+v", row)
	}
	// Newest first, exactly what the read served.
	if len(row.PostIDs) != 2 || row.PostIDs[0] != page[0].ID || row.PostIDs[1] != page[1].ID {
		t.Fatalf("post ids in return order: %+v vs %+v", row.PostIDs, page)
	}
	if row.ID == "" || len(row.ID) > 64 {
		t.Fatalf("server-assigned id: %q", row.ID)
	}

	// A zero-hit read is still a fact, with an empty (non-null) list.
	boardRead(t, e, j.Claim, "api", "worker", "no-such-text", nil)
	rows = archivedBoardReads(t, e.root)
	if len(rows) != 2 || len(rows[1].PostIDs) != 0 || rows[1].PostIDs == nil || rows[1].Query != "no-such-text" {
		t.Fatalf("zero-hit read: %+v", rows)
	}

	// Admin-facing board queries never record a read.
	if _, err := e.s.Posts(t.Context(), "post"); err != nil {
		t.Fatal(err)
	}
	if n := len(archivedBoardReads(t, e.root)); n != 2 {
		t.Fatalf("Posts must not record reads: %d", n)
	}

	// Failed reads (bad filter) record nothing.
	if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Limit: -1}}); err == nil {
		t.Fatal("negative limit must fail")
	}
	if n := len(archivedBoardReads(t, e.root)); n != 2 {
		t.Fatalf("failed read must not record: %d", n)
	}
}

func TestBoardReadCaptureUnprofiledIdentity(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "ghost", "worker", "g1", "ghost post")
	boardRead(t, e, j.Claim, "ghost", "worker", "", nil)
	boardRead(t, e, j.Claim, "cap", "lead", "", nil)
	rows := archivedBoardReads(t, e.root)
	if len(rows) != 2 {
		t.Fatalf("two reads: %d", len(rows))
	}
	for _, row := range rows {
		switch row.Agent {
		case "ghost":
			if row.Profile != nil {
				t.Fatalf("unprofiled worker keeps no profile: %+v", row.Profile)
			}
		case "cap":
			if row.Role != "lead" || row.Profile != nil {
				t.Fatalf("lead identity: %+v", row)
			}
		default:
			t.Fatalf("unexpected reader: %+v", row)
		}
	}
}

func TestBoardReadsQueryFiltersAndOrder(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	jd := claimFor(t, e, "demo")
	jb := claimFor(t, e, "beta")
	boardPost(t, e, jd.Claim, "api", "worker", "d1", "demo one")
	boardPost(t, e, jd.Claim, "api", "worker", "d2", "demo two")
	b := boardPost(t, e, jb.Claim, "api", "worker", "b1", "beta one")
	// Four reads in a known order; beta's read saw both projects' posts.
	boardRead(t, e, jd.Claim, "api", "worker", "demo one", nil)
	boardRead(t, e, jd.Claim, "api", "worker", "", nil)
	boardRead(t, e, jb.Claim, "api", "worker", "beta one", nil)
	boardRead(t, e, jd.Claim, "api", "worker", "demo two", nil)

	rows := boardReadQuery(t, e.s, p.BoardReadFilter{})
	if len(rows) != 4 || rows[0].Query != "demo two" || rows[3].Query != "demo one" {
		t.Fatalf("newest first: %+v", rows)
	}
	// b served both the beta read and the demo read that saw it.
	if rows := boardReadQuery(t, e.s, p.BoardReadFilter{Post: b.ID}); len(rows) != 2 || rows[0].Query != "beta one" || len(rows[1].PostIDs) != 3 {
		t.Fatalf("post filter: %+v", rows)
	}
	if rows := boardReadQuery(t, e.s, p.BoardReadFilter{Project: "beta"}); len(rows) != 1 {
		t.Fatalf("project filter: %+v", rows)
	}
	if rows := boardReadQuery(t, e.s, p.BoardReadFilter{Issue: jd.Issue.ID, Role: "worker"}); len(rows) != 3 {
		t.Fatalf("issue+role filter: %+v", rows)
	}
	if rows := boardReadQuery(t, e.s, p.BoardReadFilter{Agent: "cap"}); len(rows) != 0 {
		t.Fatalf("agent filter: %+v", rows)
	}
	// Limit mirrors the board's default-and-max clamping; a page cursor
	// excludes itself.
	if rows := boardReadQuery(t, e.s, p.BoardReadFilter{Limit: 2}); len(rows) != 2 || rows[0].Query != "demo two" {
		t.Fatalf("limited page: %+v", rows)
	}
	rest := boardReadQuery(t, e.s, p.BoardReadFilter{Before: rows[1].ID, Limit: 100})
	if len(rest) != 2 || rest[0].Query != "" || rest[1].Query != "demo one" {
		t.Fatalf("cursor page: %+v", rest)
	}
	if _, err := e.s.BoardReads(t.Context(), p.BoardReadFilter{Before: "nope"}); err == nil {
		t.Fatal("unknown cursor must fail")
	}
	if _, err := e.s.BoardReads(t.Context(), p.BoardReadFilter{Limit: -1}); !errors.Is(err, p.ErrBoardReadFilter) {
		t.Fatal("negative limit must carry the shared filter sentinel")
	}
	if _, err := e.s.BoardReads(t.Context(), p.BoardReadFilter{Before: "nope"}); !errors.Is(err, p.ErrBoardReadFilter) {
		t.Fatal("unknown cursor must carry the shared filter sentinel")
	}
}

func TestBoardReadsVisibilityAndRemovedProjects(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	jd := claimFor(t, e, "demo")
	jb := claimFor(t, e, "beta")
	d := boardPost(t, e, jd.Claim, "api", "worker", "d1", "demo root")
	boardPost(t, e, jb.Claim, "api", "worker", "b1", "beta post", d.ID)
	// Beta's read served a demo post plus its own; demo's read saw both projects.
	boardRead(t, e, jb.Claim, "api", "worker", "", nil)
	boardRead(t, e, jd.Claim, "api", "worker", "", nil)

	// beta is no longer hosted in this instance.
	s2, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	rows := boardReadQuery(t, s2, p.BoardReadFilter{})
	if len(rows) != 1 || rows[0].Project != "demo" {
		t.Fatalf("records of removed projects stay hidden: %+v", rows)
	}
	if len(rows[0].PostIDs) != 1 || rows[0].PostIDs[0] != d.ID {
		t.Fatalf("the surviving record keeps only hosted post ids: %+v", rows[0].PostIDs)
	}
	// The beta read's mixed post_ids would have been trimmed if it were
	// visible; prove the trim on a record that survives via the Post filter.
	boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Project: "demo"})
	if rows := boardReadQuery(t, s2, p.BoardReadFilter{Post: d.ID}); len(rows) != 2 {
		t.Fatalf("post filter across surviving records: %+v", rows)
	}
}

func TestBoardReadsMixedInvisiblePostIDs(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	jd := claimFor(t, e, "demo")
	jb := claimFor(t, e, "beta")
	boardPost(t, e, jb.Claim, "api", "worker", "b1", "beta doomed")
	boardPost(t, e, jd.Claim, "api", "worker", "d1", "demo keeper")
	// Demo's read returns beta's post first, then demo's.
	page := boardRead(t, e, jd.Claim, "api", "worker", "", nil)
	if len(page) != 2 || page[1].Project != "beta" {
		t.Fatalf("mixed page: %+v", page)
	}
	s2, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	rows := boardReadQuery(t, s2, p.BoardReadFilter{})
	if len(rows) != 1 || len(rows[0].PostIDs) != 1 || rows[0].PostIDs[0] != page[0].ID {
		t.Fatalf("invisible post ids are trimmed: %+v", rows)
	}
	if rows := boardReadQuery(t, s2, p.BoardReadFilter{Post: page[1].ID}); len(rows) != 0 {
		t.Fatalf("a hidden post selects nothing: %+v", rows)
	}
}

func TestBoardReadsHistoryWhileBoardDisabled(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "api", "worker", "p1", "kept post")
	boardRead(t, e, j.Claim, "api", "worker", "", nil)
	s2, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, false)
	if err != nil {
		t.Fatal(err)
	}
	if rows := boardReadQuery(t, s2, p.BoardReadFilter{}); len(rows) != 1 || len(rows[0].PostIDs) != 1 {
		t.Fatalf("history stays readable while disabled: %+v", rows)
	}
	// The disabled board records no new reads, because reads fail first.
	if _, err := s2.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker"}); err == nil || !strings.Contains(err.Error(), "board disabled") {
		t.Fatalf("board stays disabled: %v", err)
	}
	if n := len(archivedBoardReads(t, e.root)); n != 1 {
		t.Fatalf("no new records while disabled: %d", n)
	}
}

func TestBoardReadsEmptyArchive(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	f := &fixture{base: seed.base}
	f.issues = append(f.issues, p.Issue{ID: "t1", Title: "work", Body: "goal"})
	demo := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	s, err := New(t.TempDir(), []p.Project{demo}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.BoardReads(t.Context(), p.BoardReadFilter{})
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("missing archive is an empty result: %+v %v", rows, err)
	}
}

func TestBoardReadsCorruptArchiveIsAnError(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardRead(t, e, j.Claim, "api", "worker", "", nil)
	if err := os.WriteFile(filepath.Join(boardReadsDir(e.root), "broken.json"), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.BoardReads(t.Context(), p.BoardReadFilter{}); err == nil {
		t.Fatal("a corrupt archive must fail loudly, not look empty")
	}
}

func TestBoardReadCaptureFailsOpen(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "api", "worker", "p1", "readable post")
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}))
	// A file where the archive directory belongs makes every write fail.
	if err := os.WriteFile(boardReadsDir(e.root), []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	posts, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker"})
	if err != nil || len(posts) != 1 || posts[0].ID == "" {
		t.Fatalf("failed capture must not break the read: %+v %v", posts, err)
	}
}
