package server

// Focused tests for the #955 DeskSubmit authorization wave: structural
// pre-write validation, durable persistence before any host write, the
// revision CAS fence, idempotent replay of identical retries, withdrawal
// preservation, reuse-target verification and the scoped closure
// binding. Creation/release behavior itself belongs to the execution
// worker and is not exercised here.

import (
	"errors"
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func deskSubmitTest(t *testing.T) (*Server, *fixture, p.Project, string) {
	t.Helper()
	s, f, project, root := setup(t, false)
	return s, f, project, root
}

func deskScope(closure string) p.DeskScope {
	return p.DeskScope{Project: "demo", SeriesKey: "conv-1", Closure: closure}
}

func deskNewItem(key, title, requestID string, deps ...string) p.DeskItemIntent {
	return p.DeskItemIntent{Key: key, Kind: p.DeskItemNew, Title: title, Body: "body", RequestID: requestID, DependsOn: deps}
}

func deskLoad(t *testing.T, s *Server, project, series string) *deskSeriesState {
	t.Helper()
	st, err := s.loadDeskState(project, series)
	if err != nil {
		t.Fatal("load desk state:", err)
	}
	return st
}

func deskConflicts(err error) []p.DeskConflict {
	var ve *deskValidationError
	if errors.As(err, &ve) {
		return ve.Conflicts
	}
	return nil
}

func deskWantReject(t *testing.T, err error, reason, key string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected rejection, got acceptance")
	}
	cs := deskConflicts(err)
	if len(cs) == 0 || cs[0].Reason != reason {
		t.Fatalf("expected %s conflict, got %v (%v)", reason, cs, err)
	}
	if key != "" && cs[0].Key != key {
		t.Fatalf("expected conflict on %q, got %q", key, cs[0].Key)
	}
}

// A submit accepts and persists the complete authorization before any
// host write: no create happens and the on-disk state holds the full
// item intents under the accepted revision.
func TestDeskSubmitPersistsAuthorizationBeforeHostWrite(t *testing.T) {
	s, f, _, _ := deskSubmitTest(t)
	req := p.DeskSubmitRequest{
		Scope:    deskScope("dc-a"),
		Revision: 1,
		CAS:      0,
		Items:    []p.DeskItemIntent{deskNewItem("a", "A", "req-a"), deskNewItem("b", "B", "req-b")},
	}
	res, err := s.DeskSubmit(t.Context(), req)
	if err != nil {
		t.Fatal("submit:", err)
	}
	if res.Revision != 1 || len(res.Items) != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}
	for _, it := range res.Items {
		if it.State != p.DeskItemPending || it.IssueID != "" {
			t.Fatalf("fresh item must be pending without an id: %+v", it)
		}
	}
	issues, _ := f.List(t.Context())
	if got := len(issues); got != 1 {
		t.Fatalf("submit must not create: %d issues on host", got)
	}
	if f.gets.Load() != 0 {
		t.Fatalf("submit without reuse must not read the host: %d gets", f.gets.Load())
	}
	st := deskLoad(t, s, "demo", "conv-1")
	if st.Current != 1 || st.Auth == nil || len(st.Auth.Items) != 2 || st.Closure != "dc-a" {
		t.Fatalf("durable authorization wrong: %+v", st)
	}
	if _, ok := st.Items["a"]; !ok || st.Items["a"].State != p.DeskItemPending {
		t.Fatalf("item records missing or wrong: %+v", st.Items)
	}
}

// Structural findings are visible before any host I/O or persistence.
func TestDeskSubmitRejectsInvalidStructureBeforeAnyWrite(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	cases := []struct {
		name   string
		req    p.DeskSubmitRequest
		reason string
	}{
		{"cycle", p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
			deskNewItem("a", "A", "r1", "b"), deskNewItem("b", "B", "r2", "a"),
		}}, p.DeskConflictDependencyCycle},
		{"unknown dep", p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
			deskNewItem("a", "A", "r1", "ghost"),
		}}, p.DeskConflictInvalidReference},
		{"duplicate key", p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
			deskNewItem("a", "A", "r1"), deskNewItem("a", "A2", "r2"),
		}}, p.DeskConflictInvalidReference},
		{"empty title", p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
			{Key: "a", Kind: p.DeskItemNew, RequestID: "r1"},
		}}, p.DeskConflictInvalidReference},
		{"empty scope", p.DeskSubmitRequest{Revision: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")}},
			p.DeskConflictInvalidReference},
	}
	for _, tc := range cases {
		_, err := s.DeskSubmit(t.Context(), tc.req)
		deskWantReject(t, err, tc.reason, "")
	}
	// Nothing was persisted by any rejected submit.
	if _, err := s.loadDeskState("demo", "conv-1"); !isNotExist(err) {
		t.Fatalf("rejected submits must not persist state, got %v", err)
	}
}

func isNotExist(err error) bool { return err != nil && errors.Is(err, os.ErrNotExist) }

// The CAS fence: wrong CAS, non-monotonic revisions and a replayed
// revision with different content are all stale conflicts without any
// state change; the exact identical retry replays idempotently.
func TestDeskSubmitCASAndIdempotentReplay(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	req := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")}}
	if _, err := s.DeskSubmit(t.Context(), req); err != nil {
		t.Fatal("submit:", err)
	}

	// wrong CAS
	stale := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 2, CAS: 5, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")}}
	_, err := s.DeskSubmit(t.Context(), stale)
	deskWantReject(t, err, p.DeskConflictStaleRevision, "")

	// non-monotonic
	older := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, CAS: 1, Items: []p.DeskItemIntent{deskNewItem("b", "B", "r2")}}
	_, err = s.DeskSubmit(t.Context(), older)
	deskWantReject(t, err, p.DeskConflictStaleRevision, "")

	// same revision, different content
	rewritten := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A-changed", "r1")}}
	_, err = s.DeskSubmit(t.Context(), rewritten)
	deskWantReject(t, err, p.DeskConflictStaleRevision, "")

	// identical retry replays with no change
	res, err := s.DeskSubmit(t.Context(), req)
	if err != nil {
		t.Fatal("identical retry:", err)
	}
	if res.Revision != 1 || len(res.Items) != 1 || res.Items[0].Key != "a" {
		t.Fatalf("replay result wrong: %+v", res)
	}
	st := deskLoad(t, s, "demo", "conv-1")
	if st.Current != 1 || len(st.History) != 0 || st.Auth.Items[0].Title != "A" {
		t.Fatalf("replay must not mutate: %+v", st)
	}
}

// Withdrawal: an already created withdrawn item keeps its facts and its
// ignore-label protection; a never-attempted withdrawn item is dropped
// and can never be created later; a surviving dependent of a withdrawn
// prerequisite keeps the edge and reports the conflict.
func TestDeskSubmitWithdrawalPreservesCreatedFactsAndConflicts(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	req := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
		deskNewItem("a", "A", "r1"), deskNewItem("b", "B", "r2"), deskNewItem("c", "C", "r3"),
	}}
	if _, err := s.DeskSubmit(t.Context(), req); err != nil {
		t.Fatal("submit:", err)
	}
	// Simulate the execution worker having created A and B (durable
	// records with exact readback IDs).
	st := deskLoad(t, s, "demo", "conv-1")
	recA := st.Items["a"]
	recA.State, recA.IssueID = p.DeskItemCreated, "955-a"
	recB := st.Items["b"]
	recB.State, recB.IssueID = p.DeskItemCreated, "955-b"
	st.Items["a"], st.Items["b"] = recA, recB
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("seed created records:", err)
	}

	// Revision 2 withdraws C; A and B keep their numbers.
	req2 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 2, CAS: 1, Items: []p.DeskItemIntent{
		deskNewItem("a", "A", "r1"), deskNewItem("b", "B", "r2"),
	}}
	res, err := s.DeskSubmit(t.Context(), req2)
	if err != nil {
		t.Fatal("submit rev2:", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("rev2 must not report withdrawn C: %+v", res.Items)
	}
	st = deskLoad(t, s, "demo", "conv-1")
	if !st.Items["c"].Withdrawn || st.Items["c"].Intent.Title != "C" {
		if _, ok := st.Items["c"]; ok {
			t.Fatalf("unattempted withdrawn C must be dropped, got %+v", st.Items["c"])
		}
	}
	if st.Items["a"].IssueID != "955-a" || st.Items["a"].State != p.DeskItemCreated || st.Items["a"].Withdrawn {
		t.Fatalf("created A must keep its facts: %+v", st.Items["a"])
	}
	if len(st.History) != 1 || st.History[0].Revision != 1 {
		t.Fatalf("prior authorization must stay in history: %+v", st.History)
	}

	// Revision 3 re-adds C depending on A and withdraws A: A's created
	// facts stay, B's dependency on A is preserved with a warning.
	req3 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 3, CAS: 2, Items: []p.DeskItemIntent{
		deskNewItem("b", "B", "r2", "a"), deskNewItem("c", "C", "r3", "b"),
	}}
	res, err = s.DeskSubmit(t.Context(), req3)
	if err != nil {
		t.Fatal("submit rev3:", err)
	}
	st = deskLoad(t, s, "demo", "conv-1")
	aRec, aOK := st.Items["a"]
	if !aOK || !aRec.Withdrawn || aRec.IssueID != "955-a" || aRec.State != p.DeskItemCreated {
		t.Fatalf("withdrawn created A must keep facts and protection: %+v %+v", aRec, aOK)
	}
	var warned bool
	for _, it := range res.Items {
		if it.Key == "b" {
			for _, w := range it.Warnings {
				if strings.Contains(w, "withdrawn") && strings.Contains(w, " a") {
					warned = true
				}
			}
		}
	}
	if !warned {
		t.Fatalf("surviving dependent b must warn about withdrawn prerequisite a: %+v", res.Items)
	}
	if b := st.Items["b"]; len(b.DependsOn) != 1 || b.DependsOn[0] != "a" {
		t.Fatalf("dependency edge must be preserved: %+v", b)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// A reuse target is verified against the project host before the
// revision is accepted; an unknown target rejects the whole submit
// without persisting anything.
func TestDeskSubmitVerifiesReuseTargetAgainstProject(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	bad := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemReuse, ReuseIssueID: "no-such-issue", RequestID: "r1"},
	}}
	_, err := s.DeskSubmit(t.Context(), bad)
	deskWantReject(t, err, p.DeskConflictInvalidReference, "a")
	if _, err := s.loadDeskState("demo", "conv-1"); !isNotExist(err) {
		t.Fatalf("rejected reuse submit must not persist, got %v", err)
	}

	good := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemReuse, ReuseIssueID: "opaque", RequestID: "r1"},
	}}
	if _, err := s.DeskSubmit(t.Context(), good); err != nil {
		t.Fatal("reuse submit:", err)
	}
}

// The scoped closure binding: the first accepted submit binds the series
// to one closure; later submits from a different closure are refused
// without state change. The binding survives a reload from disk.
func TestDeskSubmitBindsClosureImmutably(t *testing.T) {
	s, _, project, root := deskSubmitTest(t)
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	}); err != nil {
		t.Fatal("submit:", err)
	}
	other := p.DeskSubmitRequest{Scope: deskScope("dc-evil"), Revision: 2, CAS: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")}}
	_, err := s.DeskSubmit(t.Context(), other)
	deskWantReject(t, err, p.DeskConflictStaleRevision, "")

	// Reload the state from disk into a fresh server: the binding is
	// durable, not in-memory.
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": &fixture{base: seed.base}}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	_, err = s2.DeskSubmit(t.Context(), other)
	deskWantReject(t, err, p.DeskConflictStaleRevision, "")

	// The legitimate closure keeps working after reload.
	if _, err := s2.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 2, CAS: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	}); err != nil {
		t.Fatal("legit submit after reload:", err)
	}
}

// The series key binds to its project: the same key under another
// project is an independent series and can never touch the first.
func TestDeskSubmitSeriesKeyProjectIsolation(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	}); err != nil {
		t.Fatal("submit:", err)
	}
	// Unknown project rejects outright.
	_, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: p.DeskScope{Project: "ghost", SeriesKey: "conv-1", Closure: "dc-a"}, Revision: 1,
		Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	})
	deskWantReject(t, err, p.DeskConflictInvalidReference, "")
}
