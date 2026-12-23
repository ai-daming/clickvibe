package server

// End-to-end acceptance fixtures for #639: one real Server over a mixed log
// history (online records, a legacy gzip archive, a new segmented archive and
// late/resent records) plus a second project for cross-scope checks. The
// tests in this file are deliberately self-contained and use their own fixture
// helpers so they do not collide with the implementation tests owned by the
// index/protocol workers.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	acc639OldIssue  = "oldissue"
	acc639SegIssue  = "segissue"
	acc639Hidden    = "hidden"
	acc639LargeBody = 600 << 10 // >= segBodyMin (512 KiB)
)

type acc639History struct {
	s        *Server
	root     string
	fixtures map[string]*fixture
	claims   map[string]string // project/issue -> claim
	projects []p.Project
}

// acc639NewServer builds one real Server over three freshly materialized
// testRepo copies: demo (legacy inline history), seg (segmented history) and
// other (a separate project for cross-scope checks). The generation runs once
// per process inside a t.TempDir that is then snapshotted in memory; the
// per-test copies created by acc639Mixed point their projects at their own
// restored repos so no writable object is ever shared between tests.
func acc639NewServer(t *testing.T) *acc639History {
	t.Helper()
	testRepo(t)
	fixtures := map[string]*fixture{
		"demo": {issues: []p.Issue{
			{ID: acc639OldIssue, Title: "old issue", Body: "old goal"},
		}, base: seed.base},
		"seg": {issues: []p.Issue{
			{ID: acc639SegIssue, Title: "segmented issue", Body: "segmented goal"},
		}, base: seed.base},
		"other": {issues: []p.Issue{
			{ID: acc639Hidden, Title: "hidden issue", Body: "hidden goal"},
		}, base: seed.base},
	}
	root := t.TempDir()
	var projects []p.Project
	for _, name := range []string{"demo", "seg", "other"} {
		d := filepath.Join(root, "repos", name)
		if err := os.CopyFS(d, seed.files); err != nil {
			t.Fatal(err)
		}
		projects = append(projects, p.Project{Name: name, Kind: "local", Path: d, Base: "main"})
	}
	s, err := New(filepath.Join(root, "server"), projects,
		map[string]p.Host{"demo": fixtures["demo"], "seg": fixtures["seg"], "other": fixtures["other"]}, true)
	if err != nil {
		t.Fatal(err)
	}
	return &acc639History{s: s, root: root, fixtures: fixtures, claims: map[string]string{}, projects: projects}
}

func (h *acc639History) claimFor(t *testing.T, project, issue string) string {
	if t != nil {
		t.Helper()
	}
	if c, ok := h.claims[project+"/"+issue]; ok {
		return c
	}
	if t != nil {
		t.Fatalf("no claim recorded for %s/%s", project, issue)
	}
	return ""
}

// acc639Log records one event under an already claimed issue. Time is always
// explicit so ordering across online and archived sources is deterministic.
func acc639Log(t *testing.T, s *Server, claim string, e p.Event) {
	t.Helper()
	if e.Agent == "" {
		e.Agent = "dev"
	}
	if e.Role == "" {
		e.Role = "worker"
	}
	if e.Time == "" {
		t.Fatal("acceptance fixture requires an explicit event time")
	}
	if err := s.Log(context.Background(), claim, e); err != nil {
		t.Fatalf("log %s/%s: %v", e.Kind, e.ID, err)
	}
}

// acc639Finish claims and delivers every open issue in the fixture, recording
// the claim so late/resent events can still be logged after archiving.
func (h *acc639History) finishClaims(t *testing.T, logBefore func(project, issue, claim string)) {
	t.Helper()
	for range 8 {
		j, err := h.s.Claim(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if j.Claim == "" {
			return
		}
		h.claims[j.Project.Name+"/"+j.Issue.ID] = j.Claim
		if logBefore != nil {
			logBefore(j.Project.Name, j.Issue.ID, j.Claim)
		}
		head := seed.head
		if j.Base != seed.base {
			head = gitTest(t, j.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j.Base, "-m", "candidate")
		}
		gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, head)
		r := p.Result{Status: "ready", Summary: "done", Head: head,
			Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
		if err := h.s.Finish(context.Background(), j.Claim, r); err != nil {
			t.Fatalf("finish %s/%s: %v", j.Project.Name, j.Issue.ID, err)
		}
	}
	t.Fatal("claim loop did not drain")
}

// acc639Mixed builds the complete mixed-source history:
//   - demo/oldissue: legacy inline events packed into the gzip archive;
//   - demo/segissue: large bodies packed into zstd segment files;
//   - other/hidden: a separate project's private records;
//   - after the archive sweep, late online ("resent") events in both demo
//     issues, including one sharing a timestamp with archived records.
func acc639Clocks() (t0, tSame, t1, t2, t3 time.Time) {
	tSame = time.Date(2025, 5, 1, 12, 0, 0, 0, time.UTC)
	return tSame.Add(-2 * time.Second), tSame, tSame.Add(-1 * time.Second),
		tSame.Add(2 * time.Second), tSame.Add(3 * time.Second)
}

// acc639Shared holds the once-per-process generated mixed-source history as
// an in-memory snapshot of the closed on-disk state (mode, mtime and bytes of
// every file), the same way testRepo keeps its Git seed. Every test restores
// the snapshot into its own t.TempDir and reopens a real Server over the
// copy, so the expensive delivery, archive sweep and segmentation run once
// instead of once per test, and nothing is left behind on disk afterwards.
var acc639Shared struct {
	once     sync.Once
	built    bool
	err      error
	files    acc639Tree        // snapshot of the closed server root incl. repos
	now      time.Time         // the generation's final now override
	claims   map[string]string // project/issue -> claim
	fixtures map[string]*fixture
	projects []p.Project
}

func acc639BuildShared(t *testing.T) {
	t.Helper()
	acc639Shared.once.Do(func() {
		defer func() {
			if !acc639Shared.built && acc639Shared.err == nil {
				acc639Shared.err = errors.New("shared fixture generation aborted early")
			}
		}()
		acc639Shared.err = acc639Generate(t)
		acc639Shared.built = acc639Shared.err == nil
	})
	if acc639Shared.err != nil {
		t.Fatalf("generate shared acc639 history: %v", acc639Shared.err)
	}
}

// acc639Generate produces the full mixed-source history (deliveries, archive
// sweep, late re-deliveries) exactly once, closes the server's cached index
// handle so the SQLite file on disk is a checkpointed, self-consistent
// snapshot, snapshots the whole root in memory, and records the claim map and
// clock override the tests expect. The index handle is closed on every exit
// path, including generation failures.
func acc639Generate(t *testing.T) error {
	// Shrink the segment roll bound so the fixture really creates several
	// segment files; restore it before returning.
	oldMax := segMaxOriginal
	segMaxOriginal = 300 << 10
	defer func() { segMaxOriginal = oldMax }()

	gen := acc639NewServer(t)
	acc639Shared.fixtures = gen.fixtures
	acc639Shared.projects = gen.projects
	acc639Shared.claims = gen.claims
	s := gen.s
	// Close the cached index handle on every exit path — success or failure —
	// so the SQLite file on disk is a checkpointed, self-consistent snapshot
	// the per-test copies can open and no handle leaks into the generation's
	// t.TempDir teardown.
	defer func() {
		s.indexMu.Lock()
		s.dropLogIndexLocked()
		s.indexMu.Unlock()
	}()

	t0, tSame, t1, t2, t3 := acc639Clocks()
	commit1 := strings.Repeat("1", 40)
	commit2 := strings.Repeat("2", 40)
	commit3 := strings.Repeat("3", 40)
	gen.finishClaims(t, func(project, issue, claim string) {
		switch project + "/" + issue {
		case "demo/" + acc639OldIssue:
			acc639Log(t, gen.s, claim, p.Event{ID: "old-a", Time: t0.Format(time.RFC3339Nano), Kind: "command", Text: "old inline alpha",
				Call: "call-old", Provider: "prov-old", Model: "model-old", Result: "ok",
				PR: "org/repo#101", Candidate: commit1, Commits: []string{commit2}})
			acc639Log(t, gen.s, claim, p.Event{ID: "old-b", Time: tSame.Format(time.RFC3339Nano), Kind: "note", Text: "old inline same timestamp",
				Provider: "prov-old", Result: "failed"})
			acc639Log(t, gen.s, claim, p.Event{ID: "old-c", Time: t1.Format(time.RFC3339Nano), Kind: "done", Text: "old inline omega"})
		case "seg/" + acc639SegIssue:
			for i := 0; i < 3; i++ {
				body := fmt.Sprintf("large-segment-%d:", i) + strings.Repeat(string(rune('a'+i)), acc639LargeBody)
				at := tSame
				if i == 2 {
					at = t1
				}
				ev := p.Event{
					ID: fmt.Sprintf("seg-%d", i), Time: at.Format(time.RFC3339Nano),
					Kind: "model_in", Text: body,
					Call: "call-seg", Provider: "prov-seg", Model: "model-seg", Result: "ok",
				}
				switch i {
				case 0:
					ev.PR, ev.Candidate, ev.Commits = "org/repo#202", commit3, []string{commit2}
				case 1:
					ev.Model = "model-seg2"
				}
				acc639Log(t, gen.s, claim, ev)
			}
		case "other/" + acc639Hidden:
			acc639Log(t, gen.s, claim, p.Event{ID: "hidden-a", Time: t0.Format(time.RFC3339Nano), Kind: "note", Text: "secret other project body",
				Call: "call-hidden", Provider: "prov-hidden", Model: "model-hidden", Result: "ok", PR: "secret/pr#1"})
		}
	})

	// Advance past the online window and pack both demo issues plus the
	// other project: oldissue gets a legacy gzip-only archive, segissue a
	// segmented archive.
	base := gen.s.now()
	gen.s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	gen.s.sweepIssueArchives(context.Background())

	// Late online records after the archive switch (as if re-delivered).
	// old-late shares the archived t2 timestamp; seg-late is a new online
	// record in the segmented issue.
	oldClaim := gen.claimFor(t, "demo", acc639OldIssue)
	segClaim := gen.claimFor(t, "seg", acc639SegIssue)
	acc639Log(t, gen.s, oldClaim, p.Event{ID: "old-late", Time: t2.Format(time.RFC3339Nano), Kind: "note", Text: "late online delivery",
		Call: "call-late", Provider: "prov-old", Result: "ok"})
	acc639Log(t, gen.s, segClaim, p.Event{ID: "seg-late", Time: t3.Format(time.RFC3339Nano), Kind: "note", Text: "segmented issue late online"})

	// Snapshot the whole closed root (server state and repos) in memory;
	// the generation's t.TempDir cleans itself up at the end of the test
	// that triggered the build.
	files, err := acc639SnapshotTree(gen.root)
	if err != nil {
		return err
	}
	acc639Shared.files = files

	acc639Shared.now = base.Add(31 * 24 * time.Hour)
	acc639Shared.claims = gen.claims
	return nil
}

// acc639Node is one entry of the closed-history snapshot: bytes plus the
// mode and modification time a restored server needs to accept its index.
type acc639Node struct {
	mode  fs.FileMode
	mtime time.Time
	data  []byte // nil for directories
}

// acc639Tree is an in-memory snapshot of the closed on-disk history.
type acc639Tree map[string]acc639Node

// acc639SnapshotTree reads the whole closed root into memory.
func acc639SnapshotTree(root string) (acc639Tree, error) {
	tree := acc639Tree{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, e := filepath.Rel(root, path)
		if e != nil {
			return e
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if d.IsDir() {
			tree[rel] = acc639Node{mode: info.Mode()}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected non-regular fixture entry %s", rel)
		}
		data, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		tree[rel] = acc639Node{mode: info.Mode(), mtime: info.ModTime(), data: data}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tree, nil
}

// acc639CopyTree restores the snapshot into dst preserving modes and
// modification times: the log index proves each archive fresh by size and
// mtime, so a naive copy would make every reopened server declare its index
// stale.
func acc639CopyTree(dst string, src acc639Tree) error {
	for rel, node := range src {
		target := filepath.Join(dst, rel)
		if node.data == nil { // directory
			if err := os.MkdirAll(target, node.mode.Perm()); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, node.data, node.mode.Perm()); err != nil {
			return err
		}
		if err := os.Chtimes(target, node.mtime, node.mtime); err != nil {
			return err
		}
	}
	return nil
}

// acc639Mixed hands the test its own isolated copy of the shared history: a
// real Server reopened over a fresh restore of the closed in-memory snapshot,
// with per-test repo paths and the generation's clock override so all
// behavior matches a live fixture. The reopened server closes its cached
// index when the test finishes.
func acc639Mixed(t *testing.T) *acc639History {
	t.Helper()
	acc639BuildShared(t)
	dst := t.TempDir()
	if err := acc639CopyTree(dst, acc639Shared.files); err != nil {
		t.Fatalf("restore shared acc639 history: %v", err)
	}
	projects := make([]p.Project, len(acc639Shared.projects))
	for i, pr := range acc639Shared.projects {
		pr.Path = filepath.Join(dst, "repos", pr.Name)
		projects[i] = pr
	}
	s, err := New(filepath.Join(dst, "server"), projects,
		map[string]p.Host{"demo": acc639Shared.fixtures["demo"], "seg": acc639Shared.fixtures["seg"], "other": acc639Shared.fixtures["other"]}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		s.dropLogIndexLocked()
		s.indexMu.Unlock()
	})
	s.now = func() time.Time { return acc639Shared.now }
	return &acc639History{s: s, root: dst, fixtures: acc639Shared.fixtures, claims: maps.Clone(acc639Shared.claims), projects: projects}
}

type acc639Origin struct {
	Storage     string `json:"storage"`
	Phase       string `json:"phase"`
	Archive     string `json:"archive"`
	Segment     string `json:"segment"`
	Digest      string `json:"digest"`
	Path        string `json:"path"`
	DownloadURL string `json:"download_url"`
	Size        int64  `json:"size"`
}

type acc639Attachment struct {
	Digest      string   `json:"digest"`
	Kind        string   `json:"kind"`
	Path        string   `json:"path"`
	Status      string   `json:"status"`
	Pinned      bool     `json:"pinned"`
	Size        int64    `json:"size"`
	DownloadURL string   `json:"download_url"`
	EventIDs    []string `json:"event_ids"`
}

type acc639LogItem struct {
	p.Event
	Summary     string             `json:"summary"`
	TextOmitted bool               `json:"text_omitted"`
	Origin      *acc639Origin      `json:"origin"`
	Attachments []acc639Attachment `json:"attachments"`
}

type acc639Page struct {
	Events     []acc639LogItem `json:"events"`
	NextCursor string          `json:"next_cursor"`
	Coverage   struct {
		Snapshot string `json:"snapshot"`
		Through  string `json:"through"`
	} `json:"coverage"`
	Complete   bool `json:"complete"`
	Incomplete []struct {
		Scope  string `json:"scope"`
		Reason string `json:"reason"`
	} `json:"incomplete"`
}

func acc639Handler(t *testing.T, s *Server) http.Handler {
	t.Helper()
	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	return s.Handler("exec-secret", "admin", "pw", conn)
}

func acc639Do(t *testing.T, h http.Handler, method, target, body string, authed bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if authed {
		req.SetBasicAuth("admin", "pw")
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func acc639Get(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	return acc639Do(t, h, http.MethodGet, target, "", true)
}

func acc639DecodePage(t *testing.T, rec *httptest.ResponseRecorder) acc639Page {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("logs page answered %d: %.4s", rec.Code, rec.Body.String())
	}
	var page acc639Page
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode logs page: %v: %.4s", err, rec.Body.String())
	}
	return page
}

func acc639PagePath(params map[string]string) string {
	v := url.Values{}
	for k, val := range params {
		v.Set(k, val)
	}
	return "/api/logs?" + v.Encode()
}

// Baseline fixture check: the legacy full read sees every source once with
// its original body reattached from the segment files.
func TestAcc639FixtureMixedSourcesBaseline(t *testing.T) {
	h := acc639Mixed(t)
	es, err := h.s.LogsQuery(context.Background(), p.LogQuery{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]p.Event{}
	for _, e := range es {
		got[e.ID] = e
	}
	for _, id := range []string{"old-a", "old-b", "old-c", "old-late", "seg-late"} {
		if _, ok := got[archived(h.claimFor(t, "demo", acc639OldIssue), id)]; !ok {
			if _, ok := got[archived(h.claimFor(t, "seg", acc639SegIssue), id)]; !ok {
				t.Fatalf("missing %s in %d events", id, len(es))
			}
		}
	}
	segClaim := h.claimFor(t, "seg", acc639SegIssue)
	for i := 0; i < 3; i++ {
		e, ok := got[archived(segClaim, fmt.Sprintf("seg-%d", i))]
		if !ok {
			t.Fatalf("segmented event seg-%d missing", i)
		}
		if !strings.HasPrefix(e.Text, fmt.Sprintf("large-segment-%d:", i)) || len(e.Text) < acc639LargeBody {
			t.Fatalf("segmented event seg-%d body not reattached: len=%d", i, len(e.Text))
		}
	}
}

type acc639Want struct {
	ID             string
	Project, Issue string
	At             time.Time
}

func acc639Expected(h *acc639History) []acc639Want {
	oldClaim := h.claimFor(nil, "demo", acc639OldIssue)
	segClaim := h.claimFor(nil, "seg", acc639SegIssue)
	hiddenClaim := h.claimFor(nil, "other", acc639Hidden)
	t0, tSame, t1, t2, t3 := acc639Clocks()
	out := []acc639Want{
		{archived(oldClaim, "old-a"), "demo", acc639OldIssue, t0},
		{archived(oldClaim, "old-b"), "demo", acc639OldIssue, tSame},
		{archived(oldClaim, "old-c"), "demo", acc639OldIssue, t1},
		{archived(oldClaim, "old-late"), "demo", acc639OldIssue, t2},
		{archived(segClaim, "seg-0"), "seg", acc639SegIssue, tSame},
		{archived(segClaim, "seg-1"), "seg", acc639SegIssue, tSame},
		{archived(segClaim, "seg-2"), "seg", acc639SegIssue, t1},
		{archived(segClaim, "seg-late"), "seg", acc639SegIssue, t3},
		{archived(hiddenClaim, "hidden-a"), "other", acc639Hidden, t0},
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		if out[i].Issue != out[j].Issue {
			return out[i].Issue < out[j].Issue
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func acc639ItemIDs(items []acc639LogItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.ID)
	}
	return out
}

func acc639WantIDs(want []acc639Want) []string {
	out := make([]string, 0, len(want))
	for _, w := range want {
		out = append(out, w.ID)
	}
	return out
}

func acc639RequireIDs(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: got %d ids, want %d\ngot  %v\nwant %v", what, len(got), len(want), got, want)
	}
}

// Index pagination across online, legacy gzip, segmented archive and late
// records: stable time/identity order, newest-N first page, cursor pages,
// inclusive bounds and scope isolation. The full first page also checks the
// metadata-only index list shape (summary + origin, no full body).
func TestAcc639IndexPaginationOrderAndFilters(t *testing.T) {
	h := acc639Mixed(t)
	handler := acc639Handler(t, h.s)
	want := acc639Expected(h)
	wantIDs := acc639WantIDs(want)

	full := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "agent": "dev",
	})))
	if !full.Complete || len(full.Incomplete) != 0 {
		t.Fatalf("full index page incomplete: complete=%v incomplete=%+v", full.Complete, full.Incomplete)
	}
	if full.Coverage.Snapshot == "" || full.Coverage.Through == "" {
		t.Fatalf("full index page lacks coverage: %+v", full.Coverage)
	}
	acc639RequireIDs(t, "full index order", acc639ItemIDs(full.Events), wantIDs)
	for _, item := range full.Events {
		if !item.TextOmitted {
			t.Fatalf("index list item %s did not mark text omitted", item.ID)
		}
		if item.Origin == nil || item.Origin.Storage == "" {
			t.Fatalf("index list item %s lacks origin: %+v", item.ID, item.Origin)
		}
		if len(item.Text) >= acc639LargeBody {
			t.Fatalf("index list item %s returned the full %d-byte body", item.ID, len(item.Text))
		}
	}

	// First page newest N ascending; continuation pages older, pinned to the
	// same coverage snapshot and covering every record exactly once.
	first := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "3", "agent": "dev",
	})))
	acc639RequireIDs(t, "first page", acc639ItemIDs(first.Events), wantIDs[6:9])
	cursor := first.NextCursor
	if cursor == "" {
		t.Fatal("first page has no next_cursor")
	}
	snapshot, through := first.Coverage.Snapshot, first.Coverage.Through
	// A cursor is bound to its filter set: another filter is refused with a
	// bounded 400 and the raw token is not echoed.
	mismatch := acc639Get(t, handler, acc639PagePath(map[string]string{
		"cursor": cursor, "limit": "3", "agent": "server",
	}))
	if mismatch.Code != http.StatusBadRequest {
		t.Fatalf("mismatched cursor filter answered %d: %s", mismatch.Code, mismatch.Body.String())
	}
	if strings.Contains(mismatch.Body.String(), cursor) {
		t.Fatalf("mismatched cursor diagnostic echoed raw token: %s", mismatch.Body.String())
	}
	pages := [][]string{acc639ItemIDs(first.Events)}
	for cursor != "" {
		next := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
			"cursor": cursor, "limit": "3", "agent": "dev",
		})))
		if !next.Complete || len(next.Incomplete) != 0 {
			t.Fatalf("cursor page incomplete: %+v", next)
		}
		if next.Coverage.Snapshot != snapshot || next.Coverage.Through != through {
			t.Fatalf("cursor moved coverage: %+v vs snapshot=%s through=%s", next.Coverage, snapshot, through)
		}
		if len(next.Events) == 0 {
			t.Fatal("empty cursor page with non-empty next_cursor")
		}
		ids := acc639ItemIDs(next.Events)
		if len(ids) > 3 {
			t.Fatalf("cursor page exceeded limit: %v", ids)
		}
		for i := 1; i < len(ids); i++ {
			// Each page is itself ascending; compare via full order later.
			_ = i
		}
		pages = append(pages, ids)
		if next.NextCursor == cursor {
			t.Fatal("cursor repeated itself")
		}
		cursor = next.NextCursor
	}
	var union []string
	for i := len(pages) - 1; i >= 0; i-- {
		union = append(union, pages[i]...)
	}
	if len(pages) != 3 {
		t.Fatalf("pages=%d want 3: %v", len(pages), pages)
	}
	acc639RequireIDs(t, "pagination union", union, wantIDs)

	// Bounds: since and until are inclusive; until<since is a 400.
	boundary := want[6].At
	var wantUntil, wantSince []string
	for _, w := range want {
		if !w.At.After(boundary) {
			wantUntil = append(wantUntil, w.ID)
		}
		if !w.At.Before(boundary) {
			wantSince = append(wantSince, w.ID)
		}
	}
	until := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "agent": "dev", "until": boundary.UTC().Format(time.RFC3339Nano),
	})))
	acc639RequireIDs(t, "until inclusive", acc639ItemIDs(until.Events), wantUntil)
	since := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "agent": "dev", "since": boundary.UTC().Format(time.RFC3339Nano),
	})))
	acc639RequireIDs(t, "since inclusive", acc639ItemIDs(since.Events), wantSince)
	bad := acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "10", "since": want[6].At.Format(time.RFC3339Nano),
		"until": want[0].At.Format(time.RFC3339Nano),
	}))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("until<since answered %d: %s", bad.Code, bad.Body.String())
	}
	for _, q := range []string{
		"page=2&limit=3",
		"page=1&limit=3&cursor=not-a-cursor",
		"page=1&limit=-1",
		"page=1&limit=3&since=yesterday",
		"page=1&limit=3&until=2999-99-99",
	} {
		rec := acc639Get(t, handler, "/api/logs?"+q)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid query %s answered %d: %s", q, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "not-a-cursor") || strings.Contains(rec.Body.String(), "yesterday") {
			t.Fatalf("invalid query %s echoed raw input: %s", q, rec.Body.String())
		}
	}

	// Scope isolation: a project or issue filter never returns another
	// scope's records; the hidden project's records stay in their scope.
	scoped := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "project": "demo", "issue": acc639OldIssue, "agent": "dev",
	})))
	acc639RequireIDs(t, "demo/oldissue", acc639ItemIDs(scoped.Events), []string{
		archived(h.claimFor(t, "demo", acc639OldIssue), "old-a"),
		archived(h.claimFor(t, "demo", acc639OldIssue), "old-c"),
		archived(h.claimFor(t, "demo", acc639OldIssue), "old-b"),
		archived(h.claimFor(t, "demo", acc639OldIssue), "old-late"),
	})
	other := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "project": "other", "agent": "dev",
	})))
	acc639RequireIDs(t, "other scope", acc639ItemIDs(other.Events), []string{
		archived(h.claimFor(t, "other", acc639Hidden), "hidden-a"),
	})
}

// A cursor pins its coverage snapshot while new records arrive and the
// archive sweep switches sources; the pinned pages stay exact and the new
// state is visible to a fresh query with updated coverage.
func TestAcc639CursorPinnedUnderConcurrentWrites(t *testing.T) {
	h := acc639Mixed(t)
	handler := acc639Handler(t, h.s)
	want := acc639Expected(h)
	wantIDs := acc639WantIDs(want)

	first := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "3", "agent": "dev",
	})))
	cursor := first.NextCursor
	if cursor == "" {
		t.Fatal("first page has no next_cursor")
	}
	snapshot, through := first.Coverage.Snapshot, first.Coverage.Through
	pages := [][]string{acc639ItemIDs(first.Events)}

	t0, _, _, _, _ := acc639Clocks()
	oldClaim := h.claimFor(t, "demo", acc639OldIssue)
	acc639Log(t, h.s, oldClaim, p.Event{
		ID: "old-new", Time: t0.Add(500 * time.Millisecond).Format(time.RFC3339Nano),
		Kind: "note", Text: "new record during pagination",
	})
	// Simulate the online window sweep moving the late records into the
	// archives while the cursor is open.
	curNow := h.s.now()
	h.s.now = func() time.Time { return curNow.Add(24 * time.Hour) }
	h.s.sweepIssueArchives(context.Background())

	for cursor != "" {
		next := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
			"cursor": cursor, "limit": "3", "agent": "dev",
		})))
		if next.Coverage.Snapshot != snapshot || next.Coverage.Through != through {
			t.Fatalf("cursor coverage moved under writes: %+v vs snapshot=%s through=%s", next.Coverage, snapshot, through)
		}
		if !next.Complete || len(next.Incomplete) != 0 {
			t.Fatalf("pinned cursor page incomplete: %+v", next)
		}
		pages = append(pages, acc639ItemIDs(next.Events))
		cursor = next.NextCursor
	}
	var union []string
	for i := len(pages) - 1; i >= 0; i-- {
		union = append(union, pages[i]...)
	}
	acc639RequireIDs(t, "pinned pagination union", union, wantIDs)

	fresh := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "agent": "dev",
	})))
	if !fresh.Complete {
		t.Fatalf("fresh query incomplete: %+v", fresh.Incomplete)
	}
	freshIDs := acc639ItemIDs(fresh.Events)
	if len(freshIDs) != len(wantIDs)+1 {
		t.Fatalf("fresh query returned %d ids, want %d: %v", len(freshIDs), len(wantIDs)+1, freshIDs)
	}
	newID := archived(oldClaim, "old-new")
	if !slices.Contains(freshIDs, newID) {
		t.Fatalf("fresh query misses concurrent record %s: %v", newID, freshIDs)
	}
	if fresh.Coverage.Through == "" {
		t.Fatalf("fresh query lacks coverage through: %+v", fresh.Coverage)
	}
}

// Body search is scoped, cancellable, and explicit about corruption. Cancel
// returns either the documented 499 or a 200 page marked incomplete with the
// search scope, never a complete result.
func TestAcc639SearchScopeCancelAndCorruptArchive(t *testing.T) {
	t.Run("scope", func(t *testing.T) {
		h := acc639Mixed(t)
		handler := acc639Handler(t, h.s)
		want := acc639Expected(h)
		segClaim := h.claimFor(t, "seg", acc639SegIssue)

		got := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
			"page": "1", "limit": "50", "project": "seg", "q": "large-segment", "agent": "dev",
		})))
		if !got.Complete || len(got.Incomplete) != 0 {
			t.Fatalf("search incomplete: %+v", got)
		}
		var wantSeg []string
		for _, w := range want {
			for i := 0; i < 3; i++ {
				if w.ID == archived(segClaim, fmt.Sprintf("seg-%d", i)) {
					wantSeg = append(wantSeg, w.ID)
				}
			}
		}
		acc639RequireIDs(t, "segmented search hits", acc639ItemIDs(got.Events), wantSeg)
		for _, item := range got.Events {
			if len(item.Text) >= acc639LargeBody {
				t.Fatalf("search metadata response leaked full body for %s", item.ID)
			}
		}

		// Cross-scope search never returns another scope's hit.
		noLeak := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
			"page": "1", "limit": "50", "project": "demo", "q": "secret", "agent": "dev",
		})))
		if len(noLeak.Events) != 0 {
			t.Fatalf("search in demo leaked other-project hit: %+v", noLeak.Events)
		}
		secret := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
			"page": "1", "limit": "50", "project": "other", "q": "secret", "agent": "dev",
		})))
		acc639RequireIDs(t, "other secret search", acc639ItemIDs(secret.Events), []string{
			archived(h.claimFor(t, "other", acc639Hidden), "hidden-a"),
		})
		issueOnly := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
			"page": "1", "limit": "50", "issue": acc639OldIssue, "q": "large-segment", "agent": "dev",
		})))
		if len(issueOnly.Events) != 0 {
			t.Fatalf("issue-only search leaked segmented issue hits: %+v", issueOnly.Events)
		}
		bad := acc639Get(t, handler, "/api/logs?page=1&limit=10&q=secret-marker")
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("unscoped q answered %d: %s", bad.Code, bad.Body.String())
		}
		if strings.Contains(bad.Body.String(), "secret-marker") {
			t.Fatalf("q diagnostic echoed raw input: %s", bad.Body.String())
		}

		// Cancellation: cancel the request context before dispatch. The
		// handler must answer 499 or an explicit incomplete search page.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodGet, acc639PagePath(map[string]string{
			"page": "1", "limit": "50", "project": "seg", "q": "large-segment", "agent": "dev",
		}), nil).WithContext(ctx)
		req.SetBasicAuth("admin", "pw")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			var page acc639Page
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatalf("canceled search bad JSON: %v %s", err, rec.Body.String())
			}
			if page.Complete {
				t.Fatalf("canceled search reported complete: %+v", page)
			}
			found := false
			for _, inc := range page.Incomplete {
				if inc.Scope == "search" && strings.TrimSpace(inc.Reason) != "" {
					found = true
				}
			}
			if !found {
				t.Fatalf("canceled search lacks search diagnostic: %+v", page.Incomplete)
			}
		} else if rec.Code != 499 {
			t.Fatalf("canceled search answered %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("corrupt segment expand", func(t *testing.T) {
		h := acc639Mixed(t)
		handler := acc639Handler(t, h.s)
		// Ensure the index and archives exist before damage.
		_ = acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
			"page": "1", "limit": "50", "project": "seg",
		})))
		segDir := filepath.Join(h.s.iaDir("seg", acc639SegIssue), "segments")
		ents, err := os.ReadDir(segDir)
		if err != nil || len(ents) < 3 {
			t.Fatalf("segment fixture: %v %d", err, len(ents))
		}
		for _, ent := range ents {
			if strings.HasSuffix(ent.Name(), ".json.zst") {
				if err := os.WriteFile(filepath.Join(segDir, ent.Name()), []byte("corrupt segment"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		segClaim := h.claimFor(t, "seg", acc639SegIssue)
		rec := acc639Get(t, handler, "/api/logs/event?project=seg&issue="+acc639SegIssue+"&id="+archived(segClaim, "seg-0"))
		if rec.Code == http.StatusOK {
			t.Fatalf("corrupt segment expanded successfully: %s", rec.Body.String())
		}
		if rec.Code < 400 || rec.Body.Len() == 0 || rec.Body.Len() > 4096 {
			t.Fatalf("corrupt expansion diagnostic %d len=%d", rec.Code, rec.Body.Len())
		}
		if strings.Contains(rec.Body.String(), "large-segment-0:") {
			t.Fatalf("corrupt expansion leaked body: %s", rec.Body.String())
		}
	})

	t.Run("corrupt scoped archive", func(t *testing.T) {
		h := acc639Mixed(t)
		handler := acc639Handler(t, h.s)
		// Build the index first, then damage demo/oldissue's gzip archive.
		_ = acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
			"page": "1", "limit": "50", "project": "demo",
		})))
		archive := filepath.Join(h.s.iaDir("demo", acc639OldIssue), issueArchiveFile)
		if err := os.WriteFile(archive, []byte("not a gzip archive"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec := acc639Get(t, handler, acc639PagePath(map[string]string{
			"page": "1", "limit": "50", "project": "demo", "issue": acc639OldIssue,
		}))
		if rec.Code == http.StatusOK {
			var page acc639Page
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatalf("corrupt archive page JSON: %v %s", err, rec.Body.String())
			}
			if page.Complete || len(page.Incomplete) == 0 {
				t.Fatalf("corrupt archive reported complete: %+v", page)
			}
		} else if rec.Code < 400 || rec.Body.Len() == 0 || rec.Body.Len() > 4096 {
			t.Fatalf("corrupt archive diagnostic %d len=%d", rec.Code, rec.Body.Len())
		}
	})
}

func acc639DecodeNDJSON(t *testing.T, rec *httptest.ResponseRecorder) []p.Event {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("export answered %d: %s", rec.Code, rec.Body.String())
	}
	var out []p.Event
	dec := json.NewDecoder(strings.NewReader(rec.Body.String()))
	for {
		var e p.Event
		err := dec.Decode(&e)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("bad NDJSON: %v: %.4s", err, rec.Body.String())
		}
		out = append(out, e)
	}
	return out
}

type acc639Manifest struct {
	Coverage struct {
		Snapshot string `json:"snapshot"`
		Through  string `json:"through"`
	} `json:"coverage"`
	Complete   bool `json:"complete"`
	Incomplete []struct {
		Scope  string `json:"scope"`
		Reason string `json:"reason"`
	} `json:"incomplete"`
	Events    []acc639LogItem    `json:"events"`
	Originals []acc639Attachment `json:"originals"`
}

func acc639DecodeManifest(t *testing.T, rec *httptest.ResponseRecorder) acc639Manifest {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest answered %d: %s", rec.Code, rec.Body.String())
	}
	var m acc639Manifest
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode manifest: %v: %.4s", err, rec.Body.String())
	}
	return m
}

func acc639ReadBundle(t *testing.T, rec *httptest.ResponseRecorder) map[string][]byte {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("bundle answered %d: %s", rec.Code, rec.Body.String())
	}
	gz, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("bundle gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatalf("bundle tar: %v", err)
		}
		if _, dup := files[hdr.Name]; dup {
			t.Fatalf("bundle repeats entry %q", hdr.Name)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("bundle read %s: %v", hdr.Name, err)
		}
		files[hdr.Name] = b
	}
}

// Index-mode export keeps the exact selection, order, snapshot and bytes of
// the same query, carries the documented headers, and the manifest/bundle
// return the same batch with byte-identical logs.ndjson.
func TestAcc639ExportConsistencyManifestAndBundle(t *testing.T) {
	h := acc639Mixed(t)
	handler := acc639Handler(t, h.s)
	want := acc639Expected(h)
	wantIDs := acc639WantIDs(want)

	page := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "3", "agent": "dev",
	})))
	exportPath := "/api/logs/export?" + url.Values{"page": {"1"}, "limit": {"3"}, "agent": {"dev"}}.Encode()
	rec := acc639Get(t, handler, exportPath)
	events := acc639DecodeNDJSON(t, rec)
	var exportIDs []string
	for _, e := range events {
		exportIDs = append(exportIDs, e.ID)
	}
	acc639RequireIDs(t, "export selection", exportIDs, acc639ItemIDs(page.Events))
	acc639RequireIDs(t, "export first page", exportIDs, wantIDs[6:9])
	if got := rec.Header().Get("X-ClickVibe-Logs-Mode"); got != "index" {
		t.Fatalf("export mode header %q", got)
	}
	if got := rec.Header().Get("X-ClickVibe-Logs-Snapshot"); got != page.Coverage.Snapshot || got == "" {
		t.Fatalf("export snapshot header %q vs %q", got, page.Coverage.Snapshot)
	}
	if got := rec.Header().Get("X-ClickVibe-Logs-Coverage-Through"); got != page.Coverage.Through || got == "" {
		t.Fatalf("export coverage header %q vs %q", got, page.Coverage.Through)
	}
	if got := rec.Header().Get("X-ClickVibe-Logs-Complete"); got != "true" {
		t.Fatalf("export complete header %q", got)
	}
	if got := rec.Header().Get("X-ClickVibe-Logs-Incomplete"); got != "0" {
		t.Fatalf("export incomplete header %q", got)
	}
	if got := rec.Header().Get("X-ClickVibe-Logs-Next-Cursor"); got != page.NextCursor {
		t.Fatalf("export next cursor header %q vs %q", got, page.NextCursor)
	}

	// Full index-mode export returns full bodies (including segmented ones)
	// in the same order as the query.
	fullPath := "/api/logs/export?" + url.Values{"page": {"1"}, "limit": {"100"}, "agent": {"dev"}}.Encode()
	full := acc639DecodeNDJSON(t, acc639Get(t, handler, fullPath))
	var fullIDs []string
	bodies := map[string]int{}
	for _, e := range full {
		fullIDs = append(fullIDs, e.ID)
		bodies[e.ID] = len(e.Text)
	}
	acc639RequireIDs(t, "full export order", fullIDs, wantIDs)
	segClaim := h.claimFor(t, "seg", acc639SegIssue)
	for i := 0; i < 3; i++ {
		if n := bodies[archived(segClaim, fmt.Sprintf("seg-%d", i))]; n < acc639LargeBody {
			t.Fatalf("full export body for seg-%d is %d bytes", i, n)
		}
	}

	manifestPath := "/api/logs/export/manifest?" + url.Values{"page": {"1"}, "limit": {"3"}, "agent": {"dev"}}.Encode()
	manifest := acc639DecodeManifest(t, acc639Get(t, handler, manifestPath))
	if !manifest.Complete || len(manifest.Incomplete) != 0 {
		t.Fatalf("manifest incomplete: %+v", manifest)
	}
	if manifest.Coverage.Snapshot != page.Coverage.Snapshot || manifest.Coverage.Through != page.Coverage.Through {
		t.Fatalf("manifest coverage %+v vs page %+v", manifest.Coverage, page.Coverage)
	}
	var manifestIDs []string
	for _, e := range manifest.Events {
		manifestIDs = append(manifestIDs, e.ID)
	}
	acc639RequireIDs(t, "manifest events", manifestIDs, acc639ItemIDs(page.Events))

	bundlePath := "/api/logs/export/bundle?" + url.Values{"page": {"1"}, "limit": {"3"}, "agent": {"dev"}}.Encode()
	files := acc639ReadBundle(t, acc639Get(t, handler, bundlePath))
	if !bytes.Equal(files["logs.ndjson"], []byte(acc639Get(t, handler, exportPath).Body.String())) {
		t.Fatal("bundle logs.ndjson differs from export bytes")
	}
	var bundled acc639Manifest
	if err := json.Unmarshal(files["manifest.json"], &bundled); err != nil {
		t.Fatalf("bundle manifest JSON: %v", err)
	}
	if !bundled.Complete || bundled.Coverage.Snapshot != manifest.Coverage.Snapshot {
		t.Fatalf("bundle manifest differs: %+v", bundled)
	}
	var bundledIDs []string
	for _, e := range bundled.Events {
		bundledIDs = append(bundledIDs, e.ID)
	}
	acc639RequireIDs(t, "bundle manifest events", bundledIDs, acc639ItemIDs(page.Events))
}

// Large streamed originals are located from their events, downloaded
// byte-exact, deduplicated by digest in manifest/bundle, and a damaged
// original segment fails explicitly without truncation or silent omission.
func TestAcc639LargeOriginalLocateAndDedupedBundle(t *testing.T) {
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	data := strings.Repeat("streamed-original-payload-", 6000)
	dataDigest := stageCompressedOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), data, 64<<10)
	artifactBody := "acceptance artifact report bytes"
	artifactDigest := putArtifact(t, s, "demo", "opaque", "acceptance/report.txt", artifactBody)
	now := time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC)
	for i, id := range []string{"orig-a", "orig-b"} {
		ev := p.Event{ID: id, Agent: "dev", Role: "worker", Kind: p.OriginalKind,
			To: dataDigest, Text: p.OriginalRel(dataDigest),
			Time: now.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)}
		if err := s.Log(context.Background(), j.Claim, ev); err != nil {
			t.Fatalf("log original %s: %v", id, err)
		}
	}
	artEv := p.Event{ID: "art-a", Agent: "dev", Role: "worker", Kind: "artifact",
		To: artifactDigest, Text: "acceptance/report.txt",
		Time: now.Add(2 * time.Second).Format(time.RFC3339Nano)}
	if err := s.Log(context.Background(), j.Claim, artEv); err != nil {
		t.Fatalf("log artifact: %v", err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	handler := acc639Handler(t, s)
	// Index list carries metadata/origin only, no expanded original body.
	list := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "project": "demo", "issue": "opaque", "agent": "dev",
	})))
	byID := map[string]acc639LogItem{}
	for _, item := range list.Events {
		byID[item.ID] = item
	}
	origID := archived(j.Claim, "orig-a")
	origItem, ok := byID[origID]
	if !ok {
		t.Fatalf("index list misses original event %s", origID)
	}
	if !origItem.TextOmitted || origItem.Origin == nil {
		t.Fatalf("original list item not metadata-only: %+v", origItem)
	}

	// Locate from one event: full event + origin/attachments, download exact.
	var loc struct {
		Event       p.Event            `json:"event"`
		Origin      *acc639Origin      `json:"origin"`
		Attachments []acc639Attachment `json:"attachments"`
	}
	locRec := acc639Get(t, handler, "/api/logs/event?project=demo&issue=opaque&id="+origID)
	if locRec.Code != http.StatusOK {
		t.Fatalf("locate original event answered %d: %s", locRec.Code, locRec.Body.String())
	}
	if err := json.Unmarshal(locRec.Body.Bytes(), &loc); err != nil {
		t.Fatalf("decode located event: %v: %s", err, locRec.Body.String())
	}
	if loc.Event.ID != origID || loc.Event.Text != p.OriginalRel(dataDigest) || loc.Event.To != dataDigest {
		t.Fatalf("located original event wrong: %+v", loc.Event)
	}
	if loc.Origin == nil || loc.Origin.Storage == "" {
		t.Fatalf("located original lacks origin: %+v", loc.Origin)
	}
	downloadURL := ""
	for _, a := range loc.Attachments {
		if a.Digest == dataDigest && a.DownloadURL != "" {
			downloadURL = a.DownloadURL
		}
	}
	if downloadURL == "" && loc.Origin != nil {
		downloadURL = loc.Origin.DownloadURL
	}
	if downloadURL == "" {
		t.Fatalf("located original has no download url: %+v %+v", loc.Origin, loc.Attachments)
	}
	dl := acc639Get(t, handler, downloadURL)
	if dl.Code != http.StatusOK || dl.Body.String() != data {
		t.Fatalf("original download %d: %d bytes vs %d", dl.Code, dl.Body.Len(), len(data))
	}

	// Manifest dedupes originals by digest even though two events reference
	// the same data digest; the bundle carries one exact original per digest.
	manifestPath := "/api/logs/export/manifest?" + url.Values{
		"page": {"1"}, "limit": {"100"}, "project": {"demo"}, "issue": {"opaque"}, "agent": {"dev"},
	}.Encode()
	manifest := acc639DecodeManifest(t, acc639Get(t, handler, manifestPath))
	seen := map[string]int{}
	foundData, foundArt := false, false
	dataEventIDs := 0
	for _, o := range manifest.Originals {
		seen[o.Digest]++
		switch o.Digest {
		case dataDigest:
			foundData = true
			dataEventIDs = len(o.EventIDs)
		case artifactDigest:
			foundArt = true
		}
	}
	for d, n := range seen {
		if n != 1 {
			t.Fatalf("manifest repeats original digest %s %d times", d, n)
		}
	}
	if !foundData || !foundArt {
		t.Fatalf("manifest originals missing: want %s,%s got %v", dataDigest, artifactDigest, seen)
	}
	origEvents := 0
	for _, e := range manifest.Events {
		for _, a := range e.Attachments {
			if a.Digest == dataDigest {
				origEvents++
			}
		}
	}
	if origEvents != 2 && dataEventIDs != 2 {
		t.Fatalf("manifest should carry both events for one original: attachments=%d event_ids=%d", origEvents, dataEventIDs)
	}

	bundlePath := "/api/logs/export/bundle?" + url.Values{
		"page": {"1"}, "limit": {"100"}, "project": {"demo"}, "issue": {"opaque"}, "agent": {"dev"},
	}.Encode()
	files := acc639ReadBundle(t, acc639Get(t, handler, bundlePath))
	if string(files["originals/"+dataDigest]) != data {
		t.Fatalf("bundle original %s bytes mismatch (%d vs %d)", dataDigest, len(files["originals/"+dataDigest]), len(data))
	}
	if string(files["originals/"+artifactDigest]) != artifactBody {
		t.Fatalf("bundle artifact %s bytes mismatch", artifactDigest)
	}
	if len(files["originals/"+dataDigest]) == 0 || len(files["originals/"+artifactDigest]) == 0 {
		t.Fatal("bundle omitted an original")
	}

	// Damage one original segment: download, locate/bundle fail explicitly.
	segPath := filepath.Join(s.artifactDir("demo", "opaque"), p.OriginalsRoot, dataDigest, p.OriginalSegmentFile(1))
	if err := os.WriteFile(segPath, []byte("damaged original segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	badDL := acc639Get(t, handler, downloadURL)
	if badDL.Code != http.StatusInternalServerError || badDL.Body.Len() == 0 || badDL.Body.Len() > 4096 {
		t.Fatalf("damaged original download answered %d len=%d", badDL.Code, badDL.Body.Len())
	}
	if strings.Contains(badDL.Body.String(), "streamed-original-payload") {
		t.Fatalf("damaged original leaked content: %s", badDL.Body.String())
	}
	badBundle := acc639Get(t, handler, bundlePath)
	if badBundle.Code == http.StatusOK || badBundle.Body.Len() == 0 || badBundle.Body.Len() > 4096 {
		t.Fatalf("damaged original bundle answered %d len=%d", badBundle.Code, badBundle.Body.Len())
	}
}

func acc639IndexFiles(t *testing.T, s *Server) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == s.root {
				return nil
			}
			switch d.Name() {
			case "events", "issuearchive", "artifacts", "origins", "leases", "requests", "ends", "tmp", "auditlog":
				return fs.SkipDir
			}
			return nil
		}
		name := strings.ToLower(d.Name())
		if strings.Contains(name, "index") || strings.HasSuffix(name, ".db") ||
			strings.HasSuffix(name, ".sqlite") || strings.HasSuffix(name, ".sqlite3") ||
			strings.HasSuffix(name, "-wal") || strings.HasSuffix(name, "-shm") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk index files: %v", err)
	}
	return out
}

func acc639RemoveIndex(t *testing.T, s *Server) int {
	t.Helper()
	path := s.logIndexPath()
	candidates := []string{path, path + "-wal", path + "-shm", path + "-journal"}
	removed := 0
	for _, p := range candidates {
		if err := os.Remove(p); err == nil {
			removed++
		} else if !os.IsNotExist(err) {
			t.Fatalf("remove index %s: %v", p, err)
		}
	}
	if removed == 0 {
		for _, p := range acc639IndexFiles(t, s) {
			if err := os.Remove(p); err != nil {
				t.Fatalf("remove index %s: %v", p, err)
			}
			removed++
		}
	}
	return removed
}

type acc639IndexStatus struct {
	State      string `json:"state"`
	Snapshot   string `json:"snapshot"`
	Through    string `json:"through"`
	Diagnostic string `json:"diagnostic"`
}

func acc639DecodeStatus(t *testing.T, rec *httptest.ResponseRecorder) acc639IndexStatus {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("index status answered %d: %s", rec.Code, rec.Body.String())
	}
	var st acc639IndexStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode index status: %v: %s", err, rec.Body.String())
	}
	return st
}

// Rebuild from an empty index reproduces the visible records, summaries,
// ordering and scope visibility; a lost index answers explicitly (never a
// silent legacy fallback), while the old read form still works as fallback.
func TestAcc639IndexRebuildAndMissingIndex(t *testing.T) {
	h := acc639Mixed(t)
	handler := acc639Handler(t, h.s)
	want := acc639Expected(h)
	wantIDs := acc639WantIDs(want)

	before := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "agent": "dev",
	})))
	acc639RequireIDs(t, "before rebuild", acc639ItemIDs(before.Events), wantIDs)
	beforeSummaries := map[string]string{}
	beforeOrigins := map[string]string{}
	for _, item := range before.Events {
		beforeSummaries[item.ID] = item.Summary
		if item.Origin != nil {
			beforeOrigins[item.ID] = item.Origin.Storage + "|" + item.Origin.Phase
		}
	}

	st := acc639DecodeStatus(t, acc639Get(t, handler, "/api/logs/index/status"))
	if st.State == "" || st.Snapshot == "" || st.Through == "" {
		t.Fatalf("index status incomplete: %+v", st)
	}
	rb := acc639Do(t, handler, http.MethodPost, "/api/logs/index/rebuild", "{}", true)
	acc639DecodeStatus(t, rb)

	// Remove every index file: index-mode reads report a bounded explicit
	// failure, not a silent legacy fallback or complete result.
	if n := acc639RemoveIndex(t, h.s); n == 0 {
		t.Fatal("fixture did not create any index file to remove")
	}
	missing := acc639Get(t, handler, acc639PagePath(map[string]string{"page": "1", "limit": "10"}))
	if missing.Code == http.StatusOK {
		t.Fatalf("missing index answered 200: %s", missing.Body.String())
	}
	if missing.Body.Len() == 0 || missing.Body.Len() > 4096 {
		t.Fatalf("missing index diagnostic len=%d: %.4s", missing.Body.Len(), missing.Body.String())
	}
	if strings.Contains(missing.Body.String(), "pw") || strings.Contains(missing.Body.String(), "exec-secret") {
		t.Fatalf("missing index diagnostic leaked credential: %s", missing.Body.String())
	}

	// The old read form remains the explicit fallback even while the index
	// is absent: full archived bodies are returned exactly as before.
	legacy := acc639Get(t, handler, "/api/logs?project=demo&issue="+acc639OldIssue)
	if legacy.Code != http.StatusOK {
		t.Fatalf("legacy read with missing index answered %d: %s", legacy.Code, legacy.Body.String())
	}
	var legacyBody struct {
		Events []p.Event `json:"events"`
	}
	if err := json.Unmarshal(legacy.Body.Bytes(), &legacyBody); err != nil {
		t.Fatalf("legacy response JSON: %v: %.4s", err, legacy.Body.String())
	}
	var legacyOldA p.Event
	for _, e := range legacyBody.Events {
		if e.Kind == "command" && strings.Contains(e.Text, "old inline alpha") {
			legacyOldA = e
		}
	}
	if legacyOldA.ID == "" {
		t.Fatalf("legacy fallback lost archived body: %+v", legacyBody.Events)
	}

	// Rebuild from the empty index restores every record, summary and
	// origin projection with the same scope isolation.
	restored := acc639Do(t, handler, http.MethodPost, "/api/logs/index/rebuild", "{}", true)
	acc639DecodeStatus(t, restored)
	after := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "agent": "dev",
	})))
	acc639RequireIDs(t, "after rebuild", acc639ItemIDs(after.Events), wantIDs)
	for _, item := range after.Events {
		if beforeSummaries[item.ID] != item.Summary {
			t.Fatalf("summary changed for %s: %q -> %q", item.ID, beforeSummaries[item.ID], item.Summary)
		}
		if item.Origin == nil || beforeOrigins[item.ID] != item.Origin.Storage+"|"+item.Origin.Phase {
			t.Fatalf("origin projection changed for %s: %q -> %+v", item.ID, beforeOrigins[item.ID], item.Origin)
		}
	}
	other := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "project": "other", "agent": "dev",
	})))
	acc639RequireIDs(t, "post-rebuild other scope", acc639ItemIDs(other.Events), []string{
		archived(h.claimFor(t, "other", acc639Hidden), "hidden-a"),
	})
	postStatus := acc639DecodeStatus(t, acc639Get(t, handler, "/api/logs/index/status"))
	if postStatus.State == "" || postStatus.Snapshot == "" || postStatus.Through == "" {
		t.Fatalf("post-rebuild status incomplete: %+v", postStatus)
	}
}

// Every new route shares console authentication and scope isolation:
// unauthenticated calls are 401, foreign issues/projects answer generic
// misses, and no foreign body or hit appears in bundles or locations.
func TestAcc639AuthorizationAndForeignScope(t *testing.T) {
	h := acc639Mixed(t)
	handler := acc639Handler(t, h.s)
	legacyPath := "/api/logs?project=demo&issue=" + acc639OldIssue
	hiddenID := archived(h.claimFor(t, "other", acc639Hidden), "hidden-a")
	for _, target := range []string{
		"/api/logs?page=1&limit=10",
		"/api/logs/event?project=other&issue=" + acc639Hidden + "&id=" + hiddenID,
		"/api/logs/export?page=1&limit=10",
		"/api/logs/export/manifest?page=1&limit=10",
		"/api/logs/export/bundle?page=1&limit=10",
		"/api/logs/index/status",
		legacyPath,
	} {
		rec := acc639Do(t, handler, http.MethodGet, target, "", false)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s answered %d", target, rec.Code)
		}
	}
	if rec := acc639Do(t, handler, http.MethodPost, "/api/logs/index/rebuild", "{}", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated rebuild answered %d", rec.Code)
	}

	// Foreign scope: asking for the hidden event under demo/oldissue is a
	// generic 404 with no body or scope leak.
	foreign := acc639Get(t, handler, "/api/logs/event?project=demo&issue="+acc639OldIssue+"&id="+hiddenID)
	if foreign.Code != http.StatusNotFound {
		t.Fatalf("foreign event locate answered %d: %s", foreign.Code, foreign.Body.String())
	}
	if strings.Contains(foreign.Body.String(), "secret other project body") || strings.Contains(foreign.Body.String(), hiddenID) {
		t.Fatalf("foreign locate leaked data: %s", foreign.Body.String())
	}

	// A demo-scoped bundle carries only demo records, never the other
	// project's secret body or digest.
	bundlePath := "/api/logs/export/bundle?" + url.Values{
		"page": {"1"}, "limit": {"100"}, "project": {"demo"},
	}.Encode()
	files := acc639ReadBundle(t, acc639Get(t, handler, bundlePath))
	ndjson := string(files["logs.ndjson"])
	if strings.Contains(ndjson, "secret other project body") || strings.Contains(ndjson, hiddenID) {
		t.Fatalf("demo bundle leaked other-project record")
	}
	if strings.Contains(ndjson, "large-segment-") {
		t.Fatalf("demo bundle leaked segmented-project record")
	}
	// Unknown project keeps the existing explicit error/no-leak contract.
	if rec := acc639Get(t, handler, "/api/logs?project=no-such-project&issue=x&page=1&limit=10"); rec.Code == http.StatusOK {
		t.Fatalf("unknown project answered 200: %s", rec.Body.String())
	}
}

func acc639WantSubset(want []acc639Want, ids ...string) []string {
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	var out []string
	for _, w := range want {
		if set[w.ID] {
			out = append(out, w.ID)
		}
	}
	return out
}

// Explicit recorded identifiers select exact records across all sources;
// old records missing a field never match a filter asking for it and stay
// visible without that filter. Time/project/issue/member/call/PR/commit
// selections locate the original body from online, gzip and segment stores.
func TestAcc639ExplicitIdentifierFiltersAndMissingFields(t *testing.T) {
	h := acc639Mixed(t)
	handler := acc639Handler(t, h.s)
	want := acc639Expected(h)
	oldClaim := h.claimFor(t, "demo", acc639OldIssue)
	segClaim := h.claimFor(t, "seg", acc639SegIssue)
	hiddenClaim := h.claimFor(t, "other", acc639Hidden)
	id := func(claim, authored string) string { return archived(claim, authored) }
	commit2 := strings.Repeat("2", 40)
	commit3 := strings.Repeat("3", 40)

	cases := []struct {
		name   string
		params map[string]string
		want   []string
	}{
		{"call old", map[string]string{"call": "call-old"}, acc639WantSubset(want, id(oldClaim, "old-a"))},
		{"call seg", map[string]string{"call": "call-seg"}, acc639WantSubset(want,
			id(segClaim, "seg-0"), id(segClaim, "seg-1"), id(segClaim, "seg-2"))},
		{"provider old", map[string]string{"provider": "prov-old"}, acc639WantSubset(want,
			id(oldClaim, "old-a"), id(oldClaim, "old-b"), id(oldClaim, "old-late"))},
		{"model seg", map[string]string{"model": "model-seg"}, acc639WantSubset(want,
			id(segClaim, "seg-0"), id(segClaim, "seg-2"))},
		{"model seg2", map[string]string{"model": "model-seg2"}, acc639WantSubset(want, id(segClaim, "seg-1"))},
		{"result ok", map[string]string{"result": "ok"}, acc639WantSubset(want,
			id(oldClaim, "old-a"), id(hiddenClaim, "hidden-a"), id(segClaim, "seg-0"),
			id(segClaim, "seg-1"), id(segClaim, "seg-2"), id(oldClaim, "old-late"))},
		{"pr", map[string]string{"pr": "org/repo#202"}, acc639WantSubset(want, id(segClaim, "seg-0"))},
		{"candidate", map[string]string{"candidate": commit3}, acc639WantSubset(want, id(segClaim, "seg-0"))},
		{"commit delivered", map[string]string{"commit": commit2}, acc639WantSubset(want,
			id(oldClaim, "old-a"), id(segClaim, "seg-0"))},
		{"commit candidate", map[string]string{"commit": commit3}, acc639WantSubset(want, id(segClaim, "seg-0"))},
		{"project+call", map[string]string{"project": "seg", "call": "call-seg"}, acc639WantSubset(want,
			id(segClaim, "seg-0"), id(segClaim, "seg-1"), id(segClaim, "seg-2"))},
		{"missing fields never match", map[string]string{"call": "call-missing"}, nil},
	}
	for _, tc := range cases {
		params := map[string]string{"page": "1", "limit": "100", "agent": "dev"}
		for k, v := range tc.params {
			params[k] = v
		}
		got := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(params)))
		if !got.Complete {
			t.Fatalf("%s incomplete: %+v", tc.name, got)
		}
		acc639RequireIDs(t, tc.name, acc639ItemIDs(got.Events), tc.want)
	}

	// The old record without any identifier fields is still visible when
	// no identifier filter asks for one.
	unfiltered := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "project": "demo", "issue": acc639OldIssue, "agent": "dev",
	})))
	if !slices.Contains(acc639ItemIDs(unfiltered.Events), id(oldClaim, "old-c")) {
		t.Fatalf("legacy unlabelled record missing from unfiltered list: %v", acc639ItemIDs(unfiltered.Events))
	}

	// Member (agent) filter plus time window locates the late online event.
	late := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "project": "demo", "issue": acc639OldIssue,
		"agent": "dev", "kind": "note", "since": acc639ClocksMust().t2.Format(time.RFC3339Nano),
	})))
	acc639RequireIDs(t, "member/time filter", acc639ItemIDs(late.Events), []string{id(oldClaim, "old-late")})

	// Each selected record locates its full original body from its own
	// storage: legacy gzip, zstd segment and online source.
	locate := func(eventID string, wantTextLen int, prefix string) {
		t.Helper()
		rec := acc639Get(t, handler, "/api/logs/event?project="+url.QueryEscape(
			map[bool]string{true: "seg", false: "demo"}[strings.HasPrefix(prefix, "large-segment-")])+
			"&issue="+url.QueryEscape(
			map[bool]string{true: acc639SegIssue, false: acc639OldIssue}[strings.HasPrefix(prefix, "large-segment-")])+
			"&id="+url.QueryEscape(eventID))
		if rec.Code != http.StatusOK {
			t.Fatalf("locate %s answered %d: %s", eventID, rec.Code, rec.Body.String())
		}
		var loc struct {
			Event  p.Event       `json:"event"`
			Origin *acc639Origin `json:"origin"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &loc); err != nil {
			t.Fatalf("decode locate %s: %v", eventID, err)
		}
		if loc.Event.ID != eventID || !strings.HasPrefix(loc.Event.Text, prefix) || len(loc.Event.Text) < wantTextLen {
			t.Fatalf("located %s body wrong: id=%q len=%d prefix=%q", eventID, loc.Event.ID, len(loc.Event.Text), loc.Event.Text[:min(20, len(loc.Event.Text))])
		}
		if loc.Origin == nil || loc.Origin.Storage == "" {
			t.Fatalf("located %s lacks origin: %+v", eventID, loc.Origin)
		}
	}
	locate(id(oldClaim, "old-a"), len("old inline alpha"), "old inline alpha")
	locate(id(segClaim, "seg-1"), acc639LargeBody, "large-segment-1:")
	locate(id(oldClaim, "old-late"), len("late online delivery"), "late online delivery")
}

type acc639ClockSet struct {
	t0, tSame, t1, t2, t3 time.Time
}

func acc639ClocksMust() acc639ClockSet {
	t0, tSame, t1, t2, t3 := acc639Clocks()
	return acc639ClockSet{t0, tSame, t1, t2, t3}
}

// Segment read accounting: an ordinary index list and scoped search metadata
// are served without decompressing archived segment bodies; expanding one
// event decompresses exactly the segment holding that event; a full-body
// legacy read still works. Counts are recorded for acceptance evidence.
func TestAcc639SegmentDecodeCounts(t *testing.T) {
	h := acc639Mixed(t)
	handler := acc639Handler(t, h.s)
	segClaim := h.claimFor(t, "seg", acc639SegIssue)

	var hookCount atomic.Int64
	oldHook := segDecodeHook
	segDecodeHook = func(string) { hookCount.Add(1) }
	defer func() { segDecodeHook = oldHook }()
	reset := func() {
		h.s.ResetLogSegmentDecodes()
		hookCount.Store(0)
	}

	reset()
	full := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "100", "agent": "dev",
	})))
	if listCount := h.s.LogSegmentDecodes(); listCount != 0 || hookCount.Load() != 0 {
		t.Fatalf("ordinary index list decoded %d archive segments (hook=%d), want 0", listCount, hookCount.Load())
	}
	t.Logf("ordinary index list segment decodes: server=%d hook=%d", h.s.LogSegmentDecodes(), hookCount.Load())

	reset()
	search := acc639DecodePage(t, acc639Get(t, handler, acc639PagePath(map[string]string{
		"page": "1", "limit": "50", "project": "seg", "q": "large-segment", "agent": "dev",
	})))
	if !search.Complete || len(search.Events) != 3 {
		t.Fatalf("scoped search wrong result: %+v", search)
	}
	searchCount := h.s.LogSegmentDecodes()
	if searchCount == 0 || searchCount > 3 || hookCount.Load() != searchCount {
		t.Fatalf("scoped search decoded server=%d hook=%d segments, want 1..3 equal", searchCount, hookCount.Load())
	}
	t.Logf("scoped body search segment decodes: server=%d hook=%d", searchCount, hookCount.Load())

	reset()
	segID := archived(segClaim, "seg-1")
	loc := acc639Get(t, handler, "/api/logs/event?project=seg&issue="+acc639SegIssue+"&id="+segID)
	if loc.Code != http.StatusOK {
		t.Fatalf("expand segment event answered %d: %s", loc.Code, loc.Body.String())
	}
	expandCount := h.s.LogSegmentDecodes()
	if expandCount != 1 || hookCount.Load() != 1 {
		t.Fatalf("expanding one segmented event decoded server=%d hook=%d segments, want exactly 1", expandCount, hookCount.Load())
	}
	var got struct {
		Event p.Event `json:"event"`
	}
	if err := json.Unmarshal(loc.Body.Bytes(), &got); err != nil {
		t.Fatalf("expand JSON: %v", err)
	}
	if got.Event.ID != segID || len(got.Event.Text) < acc639LargeBody || !strings.HasPrefix(got.Event.Text, "large-segment-1:") {
		t.Fatalf("expanded segment body wrong: id=%s len=%d", got.Event.ID, len(got.Event.Text))
	}
	t.Logf("single event expansion segment decodes: server=%d hook=%d", expandCount, hookCount.Load())

	// The legacy full read still returns archived bodies (it decodes the
	// archive's segments as before) and does not affect the index counts.
	reset()
	legacy := acc639Get(t, handler, "/api/logs?project=seg&issue="+acc639SegIssue)
	if legacy.Code != http.StatusOK {
		t.Fatalf("legacy full read answered %d: %s", legacy.Code, legacy.Body.String())
	}
	t.Logf("legacy full read segment decodes: server=%d hook=%d", h.s.LogSegmentDecodes(), hookCount.Load())
	if len(full.Events) != len(acc639Expected(h)) {
		t.Fatalf("full index page had %d events", len(full.Events))
	}
}
