package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// logsQueryEvents records one issue's mixed history through the archive:
// the current run's events carry the claim-derived marker, one event is
// legacy (no marker), and the clocks are fixed so since and limit have
// exact boundaries.
func logsQueryEvents(t *testing.T, s *Server, claim string) (t0, t1, t2, t3 time.Time) {
	t.Helper()
	session := p.RunSession(claim)
	t0 = time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	t1 = t0.Add(time.Second)
	t2 = t0.Add(2 * time.Second)
	t3 = t0.Add(3 * time.Second)
	log := func(at time.Time, e p.Event) {
		e.Time = at.UTC().Format(time.RFC3339Nano)
		if err := s.Log(t.Context(), claim, e); err != nil {
			t.Fatal(err)
		}
	}
	log(t0, p.Event{ID: "a", Agent: "dev", Role: "worker", Kind: "command", Session: session})
	log(t1, p.Event{ID: "b", Agent: "lead", Role: "lead", Kind: "model_in", Session: session})
	log(t2, p.Event{ID: "c", Agent: "dev", Role: "worker", Kind: "command"}) // legacy: no marker
	log(t3, p.Event{ID: "d", Agent: "review", Role: "reviewer", Kind: "note", Session: session})
	return t0, t1, t2, t3
}

// archived maps one event's submitted ID to the ID the Server files it
// under: every archived event is re-keyed to hash(claim, id).
func archived(claim, id string) string { return hash(claim, id) }

func queryIDs(t *testing.T, got []p.Event, want ...string) {
	t.Helper()
	ids := make([]string, 0, len(got))
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("query returned %v, want %v", ids, want)
	}
}

// TestLogsQueryFilters: the archive read serves the one shared filter —
// exact kind/agent/session matches, since inclusive, limit keeping the
// newest entries in ascending order — while the plain Logs read keeps its
// unfiltered behavior for every existing caller.
func TestLogsQueryFilters(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	t0, _, _, _ := logsQueryEvents(t, s, j.Claim)
	claim := j.Claim

	all, err := s.Logs(t.Context(), pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	queryIDs(t, all, archived(claim, "a"), archived(claim, "b"), archived(claim, "c"), archived(claim, "d")) // plain read unchanged, time-ascending

	project, issue := pr.Name, j.Issue.ID
	q := func(f p.LogQuery) []p.Event {
		f.Project, f.Issue = project, issue
		es, err := s.LogsQuery(t.Context(), f)
		if err != nil {
			t.Fatal(err)
		}
		return es
	}
	allIDs := []string{archived(claim, "a"), archived(claim, "b"), archived(claim, "c"), archived(claim, "d")}
	queryIDs(t, q(p.LogQuery{}), allIDs...)
	queryIDs(t, q(p.LogQuery{Kind: "command"}), allIDs[0], allIDs[2])
	queryIDs(t, q(p.LogQuery{Agent: "dev"}), allIDs[0], allIDs[2])
	queryIDs(t, q(p.LogQuery{Session: p.RunSession(j.Claim)}), allIDs[0], allIDs[1], allIDs[3])
	queryIDs(t, q(p.LogQuery{Since: t0}), allIDs...)                          // boundary inclusive
	queryIDs(t, q(p.LogQuery{Since: t0.Add(time.Nanosecond)}), allIDs[1:]...) // one nanosecond past it
	queryIDs(t, q(p.LogQuery{Limit: 2}), allIDs[2:]...)                       // newest two, ascending
	queryIDs(t, q(p.LogQuery{Limit: 1}), allIDs[3])
	queryIDs(t, q(p.LogQuery{Limit: 0}), allIDs...)                  // zero is unlimited
	queryIDs(t, q(p.LogQuery{Kind: "command", Limit: 1}), allIDs[2]) // combined: newest matching
	queryIDs(t, q(p.LogQuery{Kind: "command", Session: p.RunSession(j.Claim)}), allIDs[0])
	queryIDs(t, q(p.LogQuery{Profile: "unset"})) // no recorded profile matches
}

// TestLogsQueryScopes: the query honors the same project/issue scoping as
// the plain read — an unknown project is an error, a whole-project query
// returns every visible event, and a foreign issue matches nothing.
func TestLogsQueryScopes(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	logsQueryEvents(t, s, j.Claim)

	if _, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "nope", Issue: j.Issue.ID}); err == nil {
		t.Fatal("an unknown project must fail the query")
	}
	es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: pr.Name})
	if err != nil {
		t.Fatal(err)
	}
	claim := j.Claim
	queryIDs(t, es, archived(claim, "a"), archived(claim, "b"), archived(claim, "c"), archived(claim, "d"))
	es, err = s.LogsQuery(t.Context(), p.LogQuery{Project: pr.Name, Issue: "other-issue"})
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 0 {
		t.Fatalf("a foreign issue matches nothing, got %v", es)
	}
}

// TestLogsQueryLimitWindows: a positive limit keeps exactly the newest N
// matching events in ascending order even when the scan crosses several
// window compactions, archived clocks that disagree with filename order
// never reorder the answer, and a limit of zero stays the full ascending
// read every existing caller makes.
func TestLogsQueryLimitWindows(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	claim, session := j.Claim, p.RunSession(j.Claim)
	// Nine matching events whose clocks run opposite to their submission
	// order: the newest-N window must survive shuffled arrival.
	base := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	for i, off := range []int{7, 2, 9, 4, 1, 8, 3, 6, 5} {
		e := p.Event{ID: fmt.Sprintf("e%d", i), Agent: "dev", Role: "worker", Kind: "command", Session: session}
		e.Time = base.Add(time.Duration(off) * time.Second).UTC().Format(time.RFC3339Nano)
		if err := s.Log(t.Context(), claim, e); err != nil {
			t.Fatal(err)
		}
	}
	project, issue := pr.Name, j.Issue.ID
	query := func(limit int) []p.Event {
		es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: project, Issue: issue, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		return es
	}
	at := func(e p.Event) time.Time {
		out, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	wantClocks := func(es []p.Event, offs ...int) {
		t.Helper()
		if len(es) != len(offs) {
			t.Fatalf("got %d events, want %d (%v)", len(es), len(offs), offs)
		}
		prev := time.Time{}
		for i, e := range es {
			gotAt := at(e)
			if !gotAt.After(prev) {
				t.Fatalf("answer must ascend at position %d: %s after %s", i, gotAt, prev)
			}
			prev = gotAt
			want := base.Add(time.Duration(offs[i]) * time.Second)
			if !gotAt.Equal(want) {
				t.Fatalf("position %d: got %s, want %s", i, gotAt, want)
			}
		}
	}
	all := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
	wantClocks(query(0), all...)     // zero is the unlimited read
	wantClocks(query(9), all...)     // a limit equal to the length keeps all
	wantClocks(query(5), all[4:]...) // newest five across one compaction
	wantClocks(query(2), all[7:]...) // newest two across several compactions
	wantClocks(query(1), all[8])
	wantClocks(query(99), all...)                     // a limit over the length keeps all
	plain, err := s.Logs(t.Context(), project, issue) // the convenience read keeps its behavior
	if err != nil {
		t.Fatal(err)
	}
	wantClocks(plain, all...)
}

// A limit trim during the online scan must not leave the dedup index
// pointing past the trimmed slice: residue left after an interrupted
// source reclaim then dedupes against the correct record — the archived
// original wins — never a panic, a wrong replacement or a duplicate.
func TestLogsQueryLimitTrimResidueOrder(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "first result", seed.head)
	logEvent(t, s, j.Claim, "e2", "note", "second result", seed.head)
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	stored, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil || len(authoredEvents(stored.Events)) != 2 {
		t.Fatalf("pack: %v %d", err, len(stored.Events))
	}
	// Both events restored online: the interrupted-reclaim residue.
	for _, e := range stored.Events {
		writeOnline(t, s, "demo", "opaque", e)
	}
	logs, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque", Limit: 1})
	if err != nil {
		t.Fatalf("limit query over residue: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("limit window: %d events", len(logs))
	}
	var second string
	for _, e := range stored.Events {
		if e.Text == "second result" {
			second = e.ID
		}
	}
	if second == "" {
		t.Fatal("second event missing from the archive")
	}
	if logs[0].ID != second || logs[0].Text != "second result" {
		t.Fatalf("wrong record served: %+v", logs[0])
	}
}

// #599: an interrupted source reclaim can leave one event online while
// its peers stayed archived. The filtered console read and the NDJSON
// export must then serve exactly the record set — the two distinct
// artifacts, never a residue substitution by the restored done event —
// an absent kind answers empty without a panic, and a positive limit
// agrees with the same query's newest answer.
func TestLogsQueryArtifactExportResidue(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	d1 := putArtifact(t, s, "demo", "opaque", "temporary/a.png", "shot bytes")
	d2 := putArtifact(t, s, "demo", "opaque", "delivery/b.pdf", "report bytes")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(d1, "temporary/a.png")); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(d2, "delivery/b.pdf")); err != nil {
		t.Fatal(err)
	}
	logEvent(t, s, j.Claim, "e-done", "done", "the result", seed.head)

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil || len(authoredEvents(a.Events)) != 3 {
		t.Fatalf("pack: %v %d", err, len(a.Events))
	}
	var done p.Event
	for _, e := range a.Events {
		if e.Kind == "done" {
			done = e
		}
	}
	if done.Kind != "done" {
		t.Fatal("done event missing from the archive")
	}
	// Only the done event restored online: the interrupted-reclaim residue.
	writeOnline(t, s, "demo", "opaque", done)

	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	h := s.Handler("exec", "admin", "pw", conn)
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth("admin", "pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	ndjson := func(rec *httptest.ResponseRecorder, path string) []p.Event {
		t.Helper()
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		var out []p.Event
		dec := json.NewDecoder(strings.NewReader(rec.Body.String()))
		for {
			var e p.Event
			if err := dec.Decode(&e); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s: bad NDJSON: %v", path, err)
			}
			out = append(out, e)
		}
		return out
	}
	jsonEvents := func(rec *httptest.ResponseRecorder, path string) []p.Event {
		t.Helper()
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		var body struct {
			Events []p.Event `json:"events"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return body.Events
	}
	for _, path := range []string{
		"/api/logs/export?project=demo&issue=opaque&kind=artifact",
		"/api/logs?project=demo&issue=opaque&kind=artifact",
	} {
		var es []p.Event
		if strings.HasPrefix(path, "/api/logs/export") {
			es = ndjson(get(path), path)
		} else {
			es = jsonEvents(get(path), path)
		}
		if len(es) != 2 {
			t.Fatalf("%s: %d events, want exactly the two artifacts", path, len(es))
		}
		seen := map[string]bool{}
		for _, e := range es {
			if e.Kind != "artifact" {
				t.Fatalf("%s: non-artifact served: %+v", path, e)
			}
			if seen[e.To] {
				t.Fatalf("%s: duplicate digest %s", path, e.To)
			}
			seen[e.To] = true
		}
		if !seen[d1] || !seen[d2] {
			t.Fatalf("%s: digests %v, want %s and %s", path, seen, d1, d2)
		}
	}

	// An absent kind answers empty — never a panic.
	if es := ndjson(get("/api/logs/export?project=demo&issue=opaque&kind=chat"), "export chat"); len(es) != 0 {
		t.Fatalf("export of an absent kind: %+v", es)
	}
	if es := jsonEvents(get("/api/logs?project=demo&issue=opaque&kind=chat"), "logs chat"); len(es) != 0 {
		t.Fatalf("read of an absent kind: %+v", es)
	}

	// A positive limit agrees with the aggregate query's newest answer.
	es := ndjson(get("/api/logs/export?project=demo&issue=opaque&kind=artifact&limit=1"), "export limit")
	all, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque", Kind: "artifact", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 1 || len(all) != 1 || es[0].To != all[0].To || es[0].ID != all[0].ID {
		t.Fatalf("limit=1 export %+v disagrees with query %+v", es, all)
	}
}

// #599 dedupe semantics over an ended issue: an identical authored
// residue appearing online after the archive carries the original is
// deduped — its body or command never duplicates — while the same ID
// with different content is still a conflict, in the query and in a
// replay alike.
func TestCompactionResidueNoResurrect(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	cmd := logEvent(t, s, j.Claim, "c1", "command", "rm -rf build")
	logEvent(t, s, j.Claim, "e1", "done", "result", seed.head)
	m1 := p.Event{ID: "m1", Agent: "w", Role: "worker", Kind: "model_in", To: "1/2", Text: "secret prompt body", Session: p.RunSession(j.Claim)}
	if err := s.Log(t.Context(), j.Claim, m1); err != nil {
		t.Fatal(err)
	}

	base := s.now()
	s.now = func() time.Time { return base.Add(211 * day) }
	s.sweepIssueArchives(context.Background())
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	if a.Phase != "compressed" {
		t.Fatalf("phase: %q", a.Phase)
	}
	// Identical authored residues: the model_in with its original body
	// and the byte-identical command.
	mres := m1
	mres.ID = archived(j.Claim, "m1")
	mres.Project, mres.Issue = "demo", "opaque"
	writeOnline(t, s, "demo", "opaque", mres)
	cres := cmd
	cres.ID = archived(j.Claim, "c1")
	cres.Project, cres.Issue = "demo", "opaque"
	writeOnline(t, s, "demo", "opaque", cres)

	logs, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"})
	if err != nil {
		t.Fatalf("query over identical residues: %v", err)
	}
	// #636 keeps originals permanently: an identical residue dedupes, so
	// the model body and the command appear exactly once — from the
	// archive's own full record — never from the online copy.
	counts := map[string]int{}
	for _, e := range logs {
		if e.Kind == "model_in" || e.Kind == "model_out" {
			if e.Text == "" {
				t.Fatalf("residue read lost a model body: %+v", e)
			}
		}
		if e.Kind == "model_in" || e.Kind == "model_out" || e.Kind == "command" {
			counts[e.Kind]++
		}
	}
	if counts["model_in"] != 1 || counts["model_out"] != 0 || counts["command"] != 1 {
		t.Fatalf("residue dedupe counts: %v", counts)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "c1", Agent: "w", Role: "worker", Kind: "command", Text: "rm -rf build"}); err != nil {
		t.Fatalf("identical command replay after compaction: %v", err)
	}

	// The same IDs with different authored content stay conflicts.
	writeOnline(t, s, "demo", "opaque", p.Event{ID: cres.ID, Project: "demo", Issue: "opaque", Agent: "w", Role: "worker", Kind: "command", Text: "rewritten", Session: cres.Session})
	if _, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflicting command residue not reported: %v", err)
	}
	if err := os.Remove(filepath.Join(s.logdir("demo", "opaque"), cres.ID+".json")); err != nil {
		t.Fatal(err)
	}
	mconf := mres
	mconf.Text = "another body"
	writeOnline(t, s, "demo", "opaque", mconf)
	if _, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflicting model_in residue not reported: %v", err)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "c1", Agent: "w", Role: "worker", Kind: "command", Text: "rewritten"}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflicting command replay not reported: %v", err)
	}
}
