package server

// #639 implementation tests: rebuildable SQLite metadata projection,
// shared selection/cursor/coverage, scoped search cancellation, lazy
// segment expansion, export/manifest/bundle consistency and failure
// diagnostics.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func idx639Log(t *testing.T, s *Server, claim string, e p.Event) {
	t.Helper()
	if e.Agent == "" {
		e.Agent = "idx"
	}
	if e.Role == "" {
		e.Role = "worker"
	}
	if err := s.Log(context.Background(), claim, e); err != nil {
		t.Fatalf("log %s: %v", e.ID, err)
	}
}

func idx639IDs(items []p.LogItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

func idx639MustPage(t *testing.T, s *Server, q p.LogQuery) p.LogPage {
	t.Helper()
	page, err := s.LogsPage(context.Background(), q)
	if err != nil {
		t.Fatalf("LogsPage %+v: %v", q, err)
	}
	return page
}

// New identifier filters match only recorded facts (with the narrow
// explicit audit fallbacks), old events missing a field stay visible
// without the filter, and a cursor pins the snapshot/filter.
func TestIdx639FiltersAuditFallbackAndCursorSnapshot(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	project, issue := pr.Name, j.Issue.ID
	claim := j.Claim
	base := time.Date(2025, 4, 1, 10, 0, 0, 0, time.UTC)
	commit := strings.Repeat("a", 40)
	cand := strings.Repeat("b", 40)
	idx639Log(t, s, claim, p.Event{ID: "e1", Time: base.Format(time.RFC3339Nano), Kind: "command", Text: "first body",
		Call: "call-1", Provider: "prov-a", Model: "model-a", Result: "ok", PR: "org/repo#1", Candidate: cand, Commits: []string{commit}})
	idx639Log(t, s, claim, p.Event{ID: "e2", Time: base.Add(time.Second).Format(time.RFC3339Nano), Kind: "note", Text: "legacy missing fields"})
	// A recorded audit event supplies the legacy fallback facts.
	if err := s.RecordAudit(context.Background(), p.Event{Project: project, Issue: issue,
		Kind: "channel", Agent: "feishu", Role: "connector",
		Time: base.Add(2 * time.Second).Format(time.RFC3339Nano),
		Text: "audit fallback", Audit: &p.Audit{Source: "feishu", Entry: "reply", RequestID: "call-audit", Outcome: "failed"}}); err != nil {
		t.Fatal(err)
	}
	idx639Log(t, s, claim, p.Event{ID: "e3", Time: base.Add(3 * time.Second).Format(time.RFC3339Nano), Kind: "note", Text: "explicit call overrides audit",
		Call: "call-explicit", Audit: &p.Audit{Source: "web", RequestID: "call-audit", Outcome: "ok"}})

	pageQ := p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 100}
	page := idx639MustPage(t, s, pageQ)
	if !page.Complete || len(page.Incomplete) != 0 || len(page.Events) < 3 {
		t.Fatalf("unfiltered page incomplete: complete=%v incomplete=%+v n=%d", page.Complete, page.Incomplete, len(page.Events))
	}
	for _, it := range page.Events {
		if !it.TextOmitted || it.Text != "" || it.Origin == nil || it.Origin.Storage == "" {
			t.Fatalf("index item not metadata-only: %+v", it)
		}
		if it.ID == archived(claim, "e1") && it.Summary != "first body" {
			t.Fatalf("summary missing: %+v", it.Summary)
		}
	}
	// Legacy read still returns full Text.
	legacy, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue})
	if err != nil {
		t.Fatal(err)
	}
	var legacyFirst p.Event
	for _, e := range legacy {
		if e.ID == archived(claim, "e1") {
			legacyFirst = e
		}
	}
	if legacyFirst.Text != "first body" || legacyFirst.Call != "call-1" || legacyFirst.Provider != "prov-a" {
		t.Fatalf("legacy read lost fields/body: %+v", legacyFirst)
	}

	matchIDs := func(q p.LogQuery) []string {
		t.Helper()
		q.Project, q.Issue, q.Page, q.Limit = project, issue, 1, 100
		pg := idx639MustPage(t, s, q)
		return idx639IDs(pg.Events)
	}
	if got := matchIDs(p.LogQuery{Call: "call-1"}); len(got) != 1 || got[0] != archived(claim, "e1") {
		t.Fatalf("call filter: %v", got)
	}
	// Explicit Event.Call rejects the audit fallback on that same event,
	// while the audit-only event still matches through RequestID.
	auditMatches := matchIDs(p.LogQuery{Call: "call-audit"})
	if len(auditMatches) != 1 || auditMatches[0] == archived(claim, "e3") {
		t.Fatalf("call audit fallback leaked explicit event: %v", auditMatches)
	}
	if got := matchIDs(p.LogQuery{Provider: "prov-a"}); len(got) != 1 {
		t.Fatalf("provider filter: %v", got)
	}
	if got := matchIDs(p.LogQuery{Model: "model-a"}); len(got) != 1 {
		t.Fatalf("model filter: %v", got)
	}
	if got := matchIDs(p.LogQuery{Result: "failed"}); len(got) != 1 {
		t.Fatalf("result audit fallback: %v", got)
	}
	if got := matchIDs(p.LogQuery{PR: "org/repo#1"}); len(got) != 1 {
		t.Fatalf("pr filter: %v", got)
	}
	if got := matchIDs(p.LogQuery{Candidate: cand}); len(got) != 1 {
		t.Fatalf("candidate filter: %v", got)
	}
	if got := matchIDs(p.LogQuery{Commit: commit}); len(got) != 1 {
		t.Fatalf("commit filter: %v", got)
	}
	if got := matchIDs(p.LogQuery{Commit: cand}); len(got) != 1 {
		t.Fatalf("commit candidate match: %v", got)
	}
	// Missing fields never match a filter asking for one; old data still
	// appears without that filter.
	for _, q := range []p.LogQuery{
		{Call: "nope"}, {Provider: "nope"}, {Model: "nope"}, {Result: "nope"}, {PR: "nope"},
	} {
		if got := matchIDs(q); len(got) != 0 {
			t.Fatalf("missing field %+v matched: %v", q, got)
		}
	}
	// until is inclusive; since+until excludes broken-clock events.
	if got := matchIDs(p.LogQuery{Until: base.Add(time.Second)}); len(got) != 2 {
		t.Fatalf("until inclusive: %v", got)
	}
	if got := matchIDs(p.LogQuery{Since: base.Add(time.Second), Until: base.Add(2 * time.Second)}); len(got) != 2 {
		t.Fatalf("since/until window: %v", got)
	}

	// Cursor paginates newest-N then older pages, pinned to its snapshot
	// while a concurrent write lands.
	first := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 2})
	if len(first.Events) != 2 || first.NextCursor == "" {
		t.Fatalf("first page: %d %q", len(first.Events), first.NextCursor)
	}
	snap, through := first.Coverage.Snapshot, first.Coverage.Through
	// Wrong filter with a valid cursor must be rejected without echo.
	badQ := p.LogQuery{Project: project, Issue: issue, Agent: "idx", Cursor: first.NextCursor, Kind: "note"}
	if _, err := s.LogsPage(context.Background(), badQ); !errors.Is(err, p.ErrLogCursor) {
		t.Fatalf("cursor/filter mismatch must be ErrLogCursor, got %v", err)
	}
	// Concurrently append a new event; the cursor page sees only the
	// pinned snapshot while a fresh query sees the new event and coverage.
	idx639Log(t, s, claim, p.Event{ID: "late", Time: base.Add(10 * time.Second).Format(time.RFC3339Nano), Kind: "note", Text: "late concurrent"})
	var seen []string
	seen = append(seen, idx639IDs(first.Events)...)
	cursor := first.NextCursor
	for cursor != "" {
		pg := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Cursor: cursor})
		if pg.Coverage.Snapshot != snap || pg.Coverage.Through != through {
			t.Fatalf("cursor coverage moved: %+v vs %s/%s", pg.Coverage, snap, through)
		}
		ids := idx639IDs(pg.Events)
		for _, id := range ids {
			if id == archived(claim, "late") {
				t.Fatalf("pinned cursor page admitted concurrent event: %v", ids)
			}
		}
		seen = append(seen, ids...)
		cursor = pg.NextCursor
	}
	if len(seen) != 3 || len(slices.Compact(slices.Clone(seen))) != len(seen) {
		t.Fatalf("cursor pagination duplicate/missing: %v", seen)
	}
	fresh := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 100})
	if !slices.Contains(idx639IDs(fresh.Events), archived(claim, "late")) {
		t.Fatalf("fresh query missed concurrent record")
	}
	if fresh.Coverage.Snapshot == snap || fresh.Coverage.Through.Equal(through) {
		t.Fatalf("fresh coverage did not advance: %+v", fresh.Coverage)
	}
}

// Ordinary index listing reads zero segments; expanding one event decodes
// only its segment (or none for online/inline); scoped body search is
// cancellable and reads only candidate segments.
func TestIdx639LazySegmentReadsSearchCancelAndCorrupt(t *testing.T) {
	oldMax := segMaxOriginal
	segMaxOriginal = 300 << 10
	defer func() { segMaxOriginal = oldMax }()
	s, f, pr, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	project, issue := pr.Name, j.Issue.ID
	claim := j.Claim
	base := time.Date(2025, 5, 1, 12, 0, 0, 0, time.UTC)
	body := func(i int) string {
		return fmt.Sprintf("segment-body-%d:", i) + strings.Repeat(fmt.Sprintf("z%d", i), int(segBodyMin)/2+1024)
	}
	for i := 0; i < 3; i++ {
		idx639Log(t, s, claim, p.Event{ID: fmt.Sprintf("big-%d", i), Agent: "idx", Role: "worker",
			Kind: "model_in", Time: base.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano), Text: body(i)})
	}
	baseNow := s.now()
	s.now = func() time.Time { return baseNow.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	idx639Log(t, s, claim, p.Event{ID: "late-inline", Agent: "idx", Role: "worker",
		Kind: "note", Time: base.Add(5 * time.Second).Format(time.RFC3339Nano), Text: "late online inline"})

	var hookCount atomic.Int64
	oldHook := segDecodeHook
	segDecodeHook = func(string) { hookCount.Add(1) }
	defer func() { segDecodeHook = oldHook }()

	// Normal index list: metadata only, zero segment decodes.
	hookCount.Store(0)
	s.ResetLogSegmentDecodes()
	page := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 100})
	if len(page.Events) != 4 || !page.Complete {
		t.Fatalf("index page: %d complete=%v incomplete=%+v", len(page.Events), page.Complete, page.Incomplete)
	}
	if hookCount.Load() != 0 || s.LogSegmentDecodes() != 0 {
		t.Fatalf("ordinary index list decoded segments: hook=%d server=%d", hookCount.Load(), s.LogSegmentDecodes())
	}
	// The SQLite projection must not carry the full original body.
	if raw, err := os.ReadFile(s.logIndexPath()); err != nil {
		t.Fatalf("read index file: %v", err)
	} else if bytes.Contains(raw, []byte(body(0)[:2048])) {
		t.Fatal("SQLite index copied a full original body")
	}
	for _, it := range page.Events {
		if !it.TextOmitted || it.Text != "" {
			t.Fatalf("list returned full body: %+v", it)
		}
	}

	// Expanding one segmented event decodes exactly its one segment.
	segID := archived(claim, "big-1")
	hookCount.Store(0)
	s.ResetLogSegmentDecodes()
	loc, err := s.LocateLogOriginal(context.Background(), p.LogOriginalRef{Project: project, Issue: issue, ID: segID})
	if err != nil {
		t.Fatalf("locate segment event: %v", err)
	}
	if loc.Event.Text != body(1) || loc.Origin.Storage != "segment" || loc.Origin.Segment == "" {
		t.Fatalf("expanded segmented event wrong: storage=%s len=%d", loc.Origin.Storage, len(loc.Event.Text))
	}
	if hookCount.Load() != 1 || s.LogSegmentDecodes() != 1 {
		t.Fatalf("expansion should decode exactly one segment: hook=%d server=%d", hookCount.Load(), s.LogSegmentDecodes())
	}

	// Online inline event expands with zero segment decodes.
	hookCount.Store(0)
	loc, err = s.LocateLogOriginal(context.Background(), p.LogOriginalRef{Project: project, Issue: issue, ID: archived(claim, "late-inline")})
	if err != nil || loc.Event.Text != "late online inline" || hookCount.Load() != 0 {
		t.Fatalf("online expand: %q err=%v decodes=%d", loc.Event.Text, err, hookCount.Load())
	}

	// Scoped body search finds only the requested body and never leaks
	// another scope; result body is a bounded excerpt, not the full text.
	hookCount.Store(0)
	sp, err := s.SearchLogs(context.Background(), p.LogQuery{Project: project, Issue: issue, Text: "segment-body-2:"})
	if err != nil || !sp.Complete || len(sp.Events) != 1 || sp.Events[0].ID != archived(claim, "big-2") {
		t.Fatalf("search: %+v err=%v", sp, err)
	}
	if strings.Contains(sp.Events[0].Text, body(2)) || sp.Events[0].Text != "" || sp.Events[0].Summary == "" {
		t.Fatalf("search leaked full body: text=%d summary=%d", len(sp.Events[0].Text), len(sp.Events[0].Summary))
	}
	if hookCount.Load() == 0 || hookCount.Load() > 3 {
		t.Fatalf("search should decode only candidate segments, got %d", hookCount.Load())
	}
	// Search text only matches authoritative bodies, never index metadata.
	miss, err := s.SearchLogs(context.Background(), p.LogQuery{Project: project, Issue: issue, Text: "no-such-body-needle"})
	if err != nil || !miss.Complete || len(miss.Events) != 0 {
		t.Fatalf("absent search: %+v err=%v", miss, err)
	}

	// Cancel during the first segment decode: the search returns an
	// explicit incomplete page, never a complete-looking empty result.
	ctx, cancel := context.WithCancel(context.Background())
	segDecodeHook = func(string) { cancel() }
	cp, err := s.SearchLogs(ctx, p.LogQuery{Project: project, Issue: issue, Text: "segment-body-"})
	segDecodeHook = func(string) { hookCount.Add(1) }
	if err != nil {
		t.Fatalf("canceled search should return explicit incomplete page, got err %v", err)
	}
	if cp.Complete || len(cp.Incomplete) == 0 || cp.Incomplete[0].Scope != "search" {
		t.Fatalf("canceled search not explicit: complete=%v incomplete=%+v", cp.Complete, cp.Incomplete)
	}

	// Corrupt one segment: expansion and search fail explicitly without
	// leaking the body; the ordinary index list still reads no segment and
	// reports the stale source explicitly via its freshness check/rebuild.
	segDir := filepath.Join(s.iaDir(project, issue), "segments")
	ents, err := os.ReadDir(segDir)
	if err != nil || len(ents) < 3 {
		t.Fatalf("segments: %v %d", err, len(ents))
	}
	a, ok, err := loadArchiveHeader(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil || !ok {
		t.Fatalf("archive header for segment target: %v", err)
	}
	var targetSeg string
	for _, seg := range a.Segments {
		for _, id := range seg.IDs {
			if id == segID {
				targetSeg = filepath.Join(segDir, seg.File)
			}
		}
	}
	if targetSeg == "" {
		t.Fatal("no segment file holds target event")
	}
	if err := os.WriteFile(targetSeg, []byte("corrupt segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LocateLogOriginal(context.Background(), p.LogOriginalRef{Project: project, Issue: issue, ID: segID}); err == nil || strings.Contains(err.Error(), "segment-body-") {
		t.Fatalf("corrupt segment locate must fail explicitly: %v", err)
	}
	if sp, err := s.SearchLogs(context.Background(), p.LogQuery{Project: project, Issue: issue, Text: "segment-body-0:"}); err == nil && sp.Complete {
		t.Fatalf("corrupt segment search must not report complete: %+v", sp)
	}
}

// Rebuild from an empty index reproduces records/summaries/origins and
// legacy compacted semantics; missing and corrupt indexes are explicit.
func TestIdx639RebuildEmptyIndexAndCompactedArchive(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	project, issue := pr.Name, j.Issue.ID
	claim := j.Claim
	base := time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC)
	idx639Log(t, s, claim, p.Event{ID: "a", Kind: "command", Text: "alpha inline", Time: base.Format(time.RFC3339Nano)})
	idx639Log(t, s, claim, p.Event{ID: "b", Kind: "done", Text: "beta result", Time: base.Add(time.Second).Format(time.RFC3339Nano), Commits: []string{strings.Repeat("c", 40)}})
	baseNow := s.now()
	s.now = func() time.Time { return baseNow.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	idx639Log(t, s, claim, p.Event{ID: "late", Kind: "note", Text: "late online", Time: base.Add(5 * time.Second).Format(time.RFC3339Nano)})

	before := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 100})
	if len(before.Events) != 3 {
		t.Fatalf("before rebuild n=%d", len(before.Events))
	}
	// Remove the whole index directory: explicit missing result, while the
	// old read entry still serves full archived bodies.
	if err := os.RemoveAll(filepath.Join(s.root, "index")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LogsPage(context.Background(), p.LogQuery{Project: project, Issue: issue, Page: 1, Limit: 10}); !errors.Is(err, ErrLogIndexMissing) {
		t.Fatalf("missing index must be explicit, got %v", err)
	}
	if st := s.LogIndexStatus(context.Background()); st.State != "missing" {
		t.Fatalf("missing index status: %+v", st)
	}
	legacy, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue})
	if err != nil || len(legacy) < 3 {
		t.Fatalf("legacy read while index missing: %d %v", len(legacy), err)
	}
	foundAlpha := false
	for _, e := range legacy {
		if e.Text == "alpha inline" {
			foundAlpha = true
		}
	}
	if !foundAlpha {
		t.Fatal("legacy read lost archived body while index missing")
	}
	st, err := s.RebuildLogIndex(context.Background())
	if err != nil || st.State != "ready" || st.Snapshot == "" || st.Through.IsZero() {
		t.Fatalf("rebuild: %+v err=%v", st, err)
	}
	after := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 100})
	if !slices.Equal(idx639IDs(before.Events), idx639IDs(after.Events)) {
		t.Fatalf("rebuild IDs changed: %v -> %v", idx639IDs(before.Events), idx639IDs(after.Events))
	}
	for i := range before.Events {
		if before.Events[i].Summary != after.Events[i].Summary ||
			before.Events[i].ArchivePhase != after.Events[i].ArchivePhase ||
			before.Events[i].Origin.Storage != after.Events[i].Origin.Storage {
			t.Fatalf("rebuild projection changed at %d:\n%+v\n%+v", i, before.Events[i], after.Events[i])
		}
	}
	// Scope isolation survives rebuild: foreign issue empty, unknown
	// project explicit error.
	if other := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: "other", Page: 1, Limit: 10}); len(other.Events) != 0 {
		t.Fatalf("foreign issue leaked after rebuild: %+v", other.Events)
	}
	if _, err := s.LogsPage(context.Background(), p.LogQuery{Project: "nope", Page: 1}); err == nil {
		t.Fatal("unknown project must error")
	}

	// Corrupt archive: rebuild fails with the bounded scope diagnostic and
	// does not silently drop the issue.
	archive := filepath.Join(s.iaDir(project, issue), issueArchiveFile)
	saved, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("not gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LogsPage(context.Background(), p.LogQuery{Project: project, Issue: issue, Page: 1, Limit: 10}); err == nil {
		t.Fatal("corrupt archive list must fail explicitly")
	}
	if _, err := s.RebuildLogIndex(context.Background()); err == nil || !strings.Contains(err.Error(), "损坏") {
		t.Fatalf("corrupt archive rebuild must fail explicitly: %v", err)
	}
	if err := os.WriteFile(archive, saved, 0o600); err != nil {
		t.Fatal(err)
	}

	// Legacy compacted package: reduced events project compacted, missing
	// model body stays empty, search never invents a hit, expansion works.
	legacyEvents := []p.Event{
		{ID: "s1", Project: project, Issue: issue, Time: base.Format(time.RFC3339Nano), Agent: "runner", Role: "runner", Kind: "start", Session: p.RunSession(claim)},
		{ID: "m1", Project: project, Issue: issue, Time: base.Add(time.Second).Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "model_in", Session: p.RunSession(claim)},
	}
	writeCompactedArchive(t, s, project, issue, legacyEvents, map[string]p.Event{
		"m1": {ID: "m1", Project: project, Issue: issue, Agent: "dev", Role: "worker", Kind: "model_in", Session: p.RunSession(claim), Text: "original prompt body"},
	})
	st, err = s.RebuildLogIndex(context.Background())
	if err != nil || st.State != "ready" {
		t.Fatalf("rebuild compacted: %+v %v", st, err)
	}
	cp := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Page: 1, Limit: 100})
	byID := map[string]p.LogItem{}
	for _, it := range cp.Events {
		byID[it.ID] = it
	}
	if it, ok := byID["m1"]; !ok || it.ArchivePhase != "compacted" {
		t.Fatalf("legacy compacted event projection: %+v", byID["m1"])
	}
	loc, err := s.LocateLogOriginal(context.Background(), p.LogOriginalRef{Project: project, Issue: issue, ID: "m1"})
	if err != nil || loc.Event.Text != "" {
		t.Fatalf("compacted stripped body must stay missing-empty: %+v err=%v", loc.Event, err)
	}
	if sp, err := s.SearchLogs(context.Background(), p.LogQuery{Project: project, Issue: issue, Text: "original prompt body"}); err != nil || len(sp.Events) != 0 {
		t.Fatalf("search invented body for reduced record: %+v err=%v", sp, err)
	}
}

// Dirty-index gaps and export/manifest see the same selection and report
// incomplete scopes explicitly; published attachments/originals resolve
// through LocateLogOriginal and OpenLogOriginal with verification.
func TestIdx639IncompleteDiagnosticsAndOriginalLocator(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	project, issue := pr.Name, j.Issue.ID
	claim := j.Claim
	base := time.Date(2025, 7, 1, 8, 0, 0, 0, time.UTC)
	data := strings.Repeat("streamed original bytes ", 5000)
	origDigest := stageCompressedOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), data, 64<<10)
	artDigest := putArtifact(t, s, project, issue, "delivery/report.txt", "artifact bytes")
	for i, id := range []string{"orig-a", "orig-b"} {
		idx639Log(t, s, claim, p.Event{ID: id, Kind: p.OriginalKind, To: origDigest, Text: p.OriginalRel(origDigest),
			Time: base.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)})
	}
	idx639Log(t, s, claim, p.Event{ID: "art-a", Kind: "artifact", To: artDigest, Text: "delivery/report.txt",
		Time: base.Add(2 * time.Second).Format(time.RFC3339Nano)})
	baseNow := s.now()
	s.now = func() time.Time { return baseNow.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	// Dirty marker: page is explicitly incomplete with its scope, no raw
	// secret in the diagnostic; export refuses to pass it off as complete.
	s.markLogIndexDirty(project, issue, errors.New("index write failed token=secret-value"))
	dirtyPage := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 100})
	if dirtyPage.Complete || len(dirtyPage.Incomplete) == 0 || dirtyPage.Incomplete[0].Scope != project+"#"+issue {
		t.Fatalf("dirty page not explicit: %+v", dirtyPage)
	}
	if strings.Contains(dirtyPage.Incomplete[0].Reason, "secret-value") {
		t.Fatalf("dirty diagnostic leaked secret: %q", dirtyPage.Incomplete[0].Reason)
	}
	if exp, err := s.ExportLogs(context.Background(), p.LogQuery{Project: project, Issue: issue, Page: 1, Limit: 100}); err == nil || exp.Complete {
		t.Fatalf("dirty export must fail incomplete: %+v err=%v", exp, err)
	}
	man, err := s.ExportManifest(context.Background(), p.LogQuery{Project: project, Issue: issue, Page: 1, Limit: 100})
	if err != nil || man.Complete || len(man.Incomplete) == 0 {
		t.Fatalf("dirty manifest must be incomplete: %+v err=%v", man, err)
	}
	// Rebuild clears the dirty marker and restores complete selection.
	if _, err := s.RebuildLogIndex(context.Background()); err != nil {
		t.Fatal(err)
	}
	page := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 100})
	if !page.Complete {
		t.Fatalf("rebuild did not clear incomplete state: %+v", page.Incomplete)
	}

	// Locate a published original event: full event + origin digest +
	// attachment download URL; body download exact.
	loc, err := s.LocateLogOriginal(context.Background(), p.LogOriginalRef{Project: project, Issue: issue, ID: archived(claim, "orig-a")})
	if err != nil {
		t.Fatalf("locate original: %v", err)
	}
	if loc.Event.To != origDigest || loc.Origin.Storage != "original" || loc.Origin.Digest != origDigest || loc.Origin.DownloadURL == "" {
		t.Fatalf("located original origin: %+v", loc.Origin)
	}
	if len(loc.Attachments) != 1 || loc.Attachments[0].Digest != origDigest || loc.Attachments[0].DownloadURL == "" || loc.Attachments[0].Size != int64(len(data)) {
		t.Fatalf("located original attachment: %+v", loc.Attachments)
	}
	// OpenLogOriginal returns the exact verified bytes for both original
	// and artifact, and rejects a corrupt original segment.
	for _, tc := range []struct{ digest, want string }{{origDigest, data}, {artDigest, "artifact bytes"}} {
		stream, err := s.OpenLogOriginal(context.Background(), p.LogOriginalRef{Project: project, Issue: issue, Digest: tc.digest})
		if err != nil {
			t.Fatalf("open original %s: %v", tc.digest, err)
		}
		b, _ := io.ReadAll(stream.Body)
		stream.Body.Close()
		if string(b) != tc.want || stream.Size != int64(len(tc.want)) {
			t.Fatalf("open original %s: got %d bytes size=%d", tc.digest, len(b), stream.Size)
		}
	}
	// Export manifest dedupes the shared original digest.
	man, err = s.ExportManifest(context.Background(), p.LogQuery{Project: project, Issue: issue, Page: 1, Limit: 100})
	if err != nil || !man.Complete {
		t.Fatalf("manifest: %+v err=%v", man, err)
	}
	counts := map[string]int{}
	eventCount := 0
	for _, o := range man.Originals {
		counts[o.Digest]++
	}
	if counts[origDigest] != 1 || counts[artDigest] != 1 {
		t.Fatalf("manifest originals not deduped: %v", counts)
	}
	for _, e := range man.Events {
		for _, a := range e.Attachments {
			if a.Digest == origDigest {
				eventCount++
			}
		}
	}
	if eventCount != 2 {
		t.Fatalf("manifest lost duplicate reference events: %d", eventCount)
	}

	// Exact scope authorization: foreign project/issue locates as not
	// found; OpenLogOriginal refuses another project's scope.
	if _, err := s.LocateLogOriginal(context.Background(), p.LogOriginalRef{Project: project, Issue: "other", ID: archived(claim, "orig-a")}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign locate must be not-found: %v", err)
	}
	if _, err := s.OpenLogOriginal(context.Background(), p.LogOriginalRef{Project: "nope", Issue: issue, Digest: artDigest}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign origin open must be not-found: %v", err)
	}
	// A damaged original segment fails verification, never leaks content.
	segPath := filepath.Join(s.artifactDir(project, issue), p.OriginalsRoot, origDigest, p.OriginalSegmentFile(1))
	if err := os.WriteFile(segPath, []byte("damaged segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenLogOriginal(context.Background(), p.LogOriginalRef{Project: project, Issue: issue, Digest: origDigest}); err == nil {
		t.Fatal("damaged original opened without verification failure")
	}
}

// Old HTTP request forms keep full-body legacy semantics, explicit index
// forms return metadata/summary with zero segment decodes, and expansion
// returns the authoritative body; the export NDJSON matches its query.
func TestIdx639LegacyHTTPCompatibilityAndExpand(t *testing.T) {
	oldMax := segMaxOriginal
	segMaxOriginal = 300 << 10
	defer func() { segMaxOriginal = oldMax }()
	s, f, pr, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	project, issue := pr.Name, j.Issue.ID
	claim := j.Claim
	big := "big-http-body:" + strings.Repeat("q", int(segBodyMin)+1000)
	base := time.Date(2025, 8, 1, 8, 0, 0, 0, time.UTC)
	idx639Log(t, s, claim, p.Event{ID: "b1", Kind: "model_in", Text: big, Time: base.Format(time.RFC3339Nano)})
	baseNow := s.now()
	s.now = func() time.Time { return baseNow.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	idx639Log(t, s, claim, p.Event{ID: "n1", Kind: "note", Text: "second inline", Time: base.Add(time.Second).Format(time.RFC3339Nano)})

	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("exec", "admin", "pw", conn)
	get := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.SetBasicAuth("admin", "pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	var hookCount atomic.Int64
	oldHook := segDecodeHook
	segDecodeHook = func(string) { hookCount.Add(1) }
	defer func() { segDecodeHook = oldHook }()

	// Legacy /api/logs (old parameter form only) still returns full text.
	hookCount.Store(0)
	q := url.Values{"project": {project}, "issue": {issue}}
	rec := get("/api/logs?" + q.Encode())
	if rec.Code != 200 {
		t.Fatalf("legacy logs %d %s", rec.Code, rec.Body.String())
	}
	var legacyBody struct {
		Events []p.Event `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &legacyBody); err != nil {
		t.Fatal(err)
	}
	fullSeen := false
	for _, e := range legacyBody.Events {
		if e.ID == archived(claim, "b1") && e.Text == big {
			fullSeen = true
		}
	}
	if !fullSeen {
		t.Fatal("legacy /api/logs lost full segmented body")
	}

	// Explicit index form: metadata only, zero segment decodes.
	hookCount.Store(0)
	idxQ := url.Values{"project": {project}, "issue": {issue}, "agent": {"idx"}, "page": {"1"}, "limit": {"10"}}
	rec = get("/api/logs?" + idxQ.Encode())
	if rec.Code != 200 {
		t.Fatalf("index logs %d %s", rec.Code, rec.Body.String())
	}
	if hookCount.Load() != 0 {
		t.Fatalf("index list decoded %d segments", hookCount.Load())
	}
	var idxPage struct {
		Events []struct {
			p.Event
			Summary     string `json:"summary"`
			TextOmitted bool   `json:"text_omitted"`
		} `json:"events"`
		Complete bool `json:"complete"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &idxPage); err != nil {
		t.Fatal(err)
	}
	if !idxPage.Complete || len(idxPage.Events) != 2 {
		t.Fatalf("index page: complete=%v n=%d", idxPage.Complete, len(idxPage.Events))
	}
	for _, it := range idxPage.Events {
		if !it.TextOmitted || it.Text != "" {
			t.Fatalf("index list returned text: %+v", it)
		}
	}
	// Legacy export still returns full NDJSON; index export matches same
	// selection/order and expands full bodies.
	rec = get("/api/logs/export?" + q.Encode())
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), big) {
		t.Fatalf("legacy export lost full body: %d len=%d", rec.Code, rec.Body.Len())
	}
	hookCount.Store(0)
	rec = get("/api/logs/export?" + idxQ.Encode())
	if rec.Code != 200 {
		t.Fatalf("index export %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-ClickVibe-Logs-Mode") != "index" || rec.Header().Get("X-ClickVibe-Logs-Complete") != "true" {
		t.Fatalf("index export headers: %v", rec.Header())
	}
	var exportEvents []p.Event
	dec := json.NewDecoder(strings.NewReader(rec.Body.String()))
	for {
		var e p.Event
		if err := dec.Decode(&e); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("export NDJSON: %v", err)
		}
		exportEvents = append(exportEvents, e)
	}
	if len(exportEvents) != 2 || exportEvents[0].ID != archived(claim, "b1") || exportEvents[0].Text != big {
		t.Fatalf("index export selection/body mismatch: %d", len(exportEvents))
	}
	// Expansion returns only the needed segment body.
	hookCount.Store(0)
	rec = get("/api/logs/event?" + url.Values{"project": {project}, "issue": {issue}, "id": {archived(claim, "b1")}}.Encode())
	if rec.Code != 200 {
		t.Fatalf("event expand %d %s", rec.Code, rec.Body.String())
	}
	var loc p.LogOriginal
	if err := json.Unmarshal(rec.Body.Bytes(), &loc); err != nil {
		t.Fatal(err)
	}
	if loc.Event.Text != big || loc.Origin.Storage != "segment" || hookCount.Load() != 1 {
		t.Fatalf("event expand: storage=%s len=%d decodes=%d", loc.Origin.Storage, len(loc.Event.Text), hookCount.Load())
	}
}

// Regression: identifier filters (call/provider/model/result/pr) must
// restrict inside SQL before LIMIT. With the pre-fix behavior the newest
// limit rows were pre-selected without the identifier restriction, so
// newer non-matching events silently crowded matching ones out of the
// page (and out of the next-cursor probe), reporting complete=true.
func TestIdx639IdentifierFiltersPaginatePastLimit(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	project, issue := pr.Name, j.Issue.ID
	claim := j.Claim
	base := time.Date(2025, 4, 2, 9, 0, 0, 0, time.UTC)
	// Three matching events older than six non-matching ones.
	for i := 0; i < 3; i++ {
		idx639Log(t, s, claim, p.Event{ID: fmt.Sprintf("m%d", i),
			Time: base.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano),
			Kind: "command", Text: fmt.Sprintf("match %d", i),
			Call: "call-x", Provider: "prov-x", Model: "model-x", Result: "ok-x", PR: "org/repo#9"})
	}
	for i := 0; i < 6; i++ {
		idx639Log(t, s, claim, p.Event{ID: fmt.Sprintf("n%d", i),
			Time: base.Add(time.Minute + time.Duration(i)*time.Second).Format(time.RFC3339Nano),
			Kind: "note", Text: fmt.Sprintf("noise %d", i)})
	}
	want := []string{archived(claim, "m0"), archived(claim, "m1"), archived(claim, "m2")}
	filters := []struct {
		name  string
		apply func(*p.LogQuery)
	}{
		{"call", func(q *p.LogQuery) { q.Call = "call-x" }},
		{"provider", func(q *p.LogQuery) { q.Provider = "prov-x" }},
		{"model", func(q *p.LogQuery) { q.Model = "model-x" }},
		{"result", func(q *p.LogQuery) { q.Result = "ok-x" }},
		{"pr", func(q *p.LogQuery) { q.PR = "org/repo#9" }},
	}
	for _, f := range filters {
		t.Run(f.name, func(t *testing.T) {
			q := p.LogQuery{Project: project, Issue: issue, Limit: 2}
			f.apply(&q)
			var got []string
			pages := 0
			for {
				pg := idx639MustPage(t, s, q)
				pages++
				if !pg.Complete {
					t.Fatalf("%s: page incomplete: %+v", f.name, pg.Incomplete)
				}
				for _, it := range pg.Events {
					got = append(got, it.ID)
				}
				if pg.NextCursor == "" {
					break
				}
				q.Cursor = pg.NextCursor
				if pages > 10 {
					t.Fatalf("%s: cursor loop", f.name)
				}
			}
			if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
				t.Fatalf("%s: paged ids %v, want %v", f.name, got, want)
			}
			// Export with the same filters (no limit/cursor) stays consistent
			// with the paged union.
			q.Cursor = ""
			q.Limit = 0
			exp, err := s.ExportLogs(context.Background(), q)
			if err != nil {
				t.Fatalf("%s: export: %v", f.name, err)
			}
			if !exp.Complete || len(exp.Events) != len(want) {
				t.Fatalf("%s: export complete=%v n=%d", f.name, exp.Complete, len(exp.Events))
			}
			for i, e := range exp.Events {
				if e.ID != want[i] {
					t.Fatalf("%s: export id[%d]=%s want %s", f.name, i, e.ID, want[i])
				}
			}
		})
	}
}
