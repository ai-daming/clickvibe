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
	"path/filepath"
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
	if !st.Items["c"].Withdrawn || st.Items["c"].Intent.Title != "C" || st.Items["c"].IssueID != "" ||
		st.Items["c"].State != p.DeskItemPending {
		t.Fatalf("unattempted withdrawn C must persist withdrawn-only, got %+v", st.Items["c"])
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

// A withdrawn never-attempted prerequisite never rejects the new
// revision and never lets the old write through: the dependent survives
// (accepted), the edge is preserved and the dependent is reported as
// blocked — whether the new payload still names the edge or omits it.
func TestDeskSubmitWithdrawnNeverAttemptedPrerequisiteDoesNotRejectRevision(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	req := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
		deskNewItem("c", "C", "r3"), deskNewItem("b", "B", "r2", "c"),
	}}
	if _, err := s.DeskSubmit(t.Context(), req); err != nil {
		t.Fatal("submit:", err)
	}

	// Withdraw the never-attempted C; the new payload of B still names it.
	req2 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 2, CAS: 1, Items: []p.DeskItemIntent{
		deskNewItem("b", "B", "r2", "c"),
	}}
	res, err := s.DeskSubmit(t.Context(), req2)
	if err != nil {
		t.Fatalf("withdrawn never-attempted prerequisite must not reject the revision: %v", err)
	}
	st := deskLoad(t, s, "demo", "conv-1")
	if !st.Items["c"].Withdrawn || st.Items["c"].IssueID != "" {
		t.Fatalf("withdrawn C must persist withdrawn without facts: %+v", st.Items["c"])
	}
	if b := st.Items["b"]; len(b.DependsOn) != 1 || b.DependsOn[0] != "c" || !contains(b.Warnings[0], "c") {
		t.Fatalf("edge to withdrawn C must be preserved with warning: %+v", b)
	}
	if len(res.Items) != 1 || res.Items[0].Key != "b" {
		t.Fatalf("result must report only surviving items: %+v", res.Items)
	}

	// Same again, but the new payload of B omits the edge entirely: the
	// removed prerequisite stays necessary from prior facts, so the edge
	// and the block survive the omission.
	req3 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 3, CAS: 2, Items: []p.DeskItemIntent{
		deskNewItem("b", "B2", "r2"),
	}}
	if _, err := s.DeskSubmit(t.Context(), req3); err != nil {
		t.Fatalf("omitting a withdrawn necessary prerequisite edge must not silently unblock: %v", err)
	}
	st = deskLoad(t, s, "demo", "conv-1")
	b := st.Items["b"]
	if len(b.DependsOn) != 1 || b.DependsOn[0] != "c" {
		t.Fatalf("omitted edge to withdrawn necessary prerequisite must be preserved: %+v", b)
	}
	var preserved bool
	for _, w := range b.Warnings {
		if contains(w, "withdrawn") && contains(w, "remains necessary") {
			preserved = true
		}
	}
	if !preserved {
		t.Fatalf("preserved omitted edge must warn explicitly: %+v", b.Warnings)
	}
}

// A preserved withdrawn-prerequisite edge that closes a cycle —
// including through the frozen edges of the withdrawn record — is a
// dependency-cycle conflict, visible before any write.
func TestDeskSubmitPreservedEdgesReceiveCycleValidation(t *testing.T) {
	s2, _, _, _ := deskSubmitTest(t)
	base := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
		deskNewItem("x", "X", "r1"), deskNewItem("y", "Y", "r2", "x"),
	}}
	if _, err := s2.DeskSubmit(t.Context(), base); err != nil {
		t.Fatal("submit:", err)
	}
	// Withdraw the never-attempted y and make the surviving x depend on
	// it: the preserved x->y edge plus y's frozen y->x edge form a cycle
	// the new payload alone would not show.
	req3 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 2, CAS: 1, Items: []p.DeskItemIntent{
		deskNewItem("x", "X", "r1", "y"),
	}}
	_, err := s2.DeskSubmit(t.Context(), req3)
	if err == nil {
		t.Fatal("expected dependency-cycle rejection from preserved x->y edge plus frozen y->x")
	}
	deskWantReject(t, err, p.DeskConflictDependencyCycle, "")
	st, err := s2.loadDeskState("demo", "conv-1")
	if err != nil {
		t.Fatal("load:", err)
	}
	if st.Current != 1 {
		t.Fatalf("rejected cycle submit must not advance the revision: %d", st.Current)
	}
}

// Re-authorizing a withdrawn item reuses its known issue number instead
// of creating a duplicate, and a created item keeps its original
// attempted intent immutably across re-authorization.
func TestDeskSubmitReauthorizationReusesIssueAndKeepsOriginalIntent(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	}); err != nil {
		t.Fatal("submit:", err)
	}
	st := deskLoad(t, s, "demo", "conv-1")
	rec := st.Items["a"]
	rec.State, rec.IssueID = p.DeskItemCreated, "955-a"
	st.Items["a"] = rec
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("seed:", err)
	}

	// Withdraw A, then re-authorize it with changed content.
	req2 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 2, CAS: 1, Items: []p.DeskItemIntent{}}
	if _, err := s.DeskSubmit(t.Context(), req2); err != nil {
		t.Fatal("withdraw:", err)
	}
	req3 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 3, CAS: 2, Items: []p.DeskItemIntent{
		deskNewItem("a", "A-rewritten", "r1-new"),
	}}
	if _, err := s.DeskSubmit(t.Context(), req3); err != nil {
		t.Fatal("reauthorize:", err)
	}
	st = deskLoad(t, s, "demo", "conv-1")
	a := st.Items["a"]
	if a.IssueID != "955-a" || a.State != p.DeskItemCreated {
		t.Fatalf("re-authorized created item must reuse its known issue, no duplicate: %+v", a)
	}
	if a.Intent.Title != "A" {
		t.Fatalf("original attempted intent must stay immutable across re-authorization: %+v", a.Intent)
	}
	var rewrote, reauth bool
	for _, w := range a.Warnings {
		if contains(w, "original write stays authoritative") {
			rewrote = true
		}
		if contains(w, "re-authorized") {
			reauth = true
		}
	}
	if !rewrote || !reauth {
		t.Fatalf("must warn about changed content and re-authorization: %+v", a.Warnings)
	}
}

// The new replacement semantics survive a restart: preserved edges,
// withdrawal markers and immutable intents all reload from disk and the
// next submit continues from them.
func TestDeskSubmitReplacementSemanticsSurviveRestart(t *testing.T) {
	s, _, project, root := deskSubmitTest(t)
	req := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
		deskNewItem("c", "C", "r3"), deskNewItem("b", "B", "r2", "c"),
	}}
	if _, err := s.DeskSubmit(t.Context(), req); err != nil {
		t.Fatal("submit:", err)
	}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": &fixture{base: seed.base}}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	// After restart, withdraw the never-attempted C with B omitting the
	// edge: the preserved-edge rule must still apply from durable facts.
	req2 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 2, CAS: 1, Items: []p.DeskItemIntent{
		deskNewItem("b", "B2", "r2"),
	}}
	if _, err := s2.DeskSubmit(t.Context(), req2); err != nil {
		t.Fatal("post-restart submit:", err)
	}
	st := deskLoad(t, s2, "demo", "conv-1")
	if !st.Items["c"].Withdrawn {
		t.Fatalf("withdrawn marker must persist across restart: %+v", st.Items["c"])
	}
	if b := st.Items["b"]; len(b.DependsOn) != 1 || b.DependsOn[0] != "c" {
		t.Fatalf("preserved edge must survive restart: %+v", b)
	}
}

// An admitted attempt with unknown outcome survives re-authorization of
// the same key — including changed RequestID/content and withdrawal
// followed by re-add — so a lost response can never trigger a second
// create and the original evidence stays on the record.
func TestDeskSubmitUnknownAttemptSurvivesReauthorization(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	}); err != nil {
		t.Fatal("submit:", err)
	}
	// Simulate the execution worker having dispatched the create whose
	// response was lost: admitted unknown attempt with its persisted
	// attempt identity, no issue ID yet.
	st := deskLoad(t, s, "demo", "conv-1")
	rec := st.Items["a"]
	rec.State = p.DeskItemUnknown
	rec.Attempt = 1
	rec.AttemptRevision = 1
	rec.AttemptFacts = &deskAttempt{RequestID: "r1", Title: "A", Body: "body", StartedAt: st.Auth.AcceptedAt}
	st.Items["a"] = rec
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("seed:", err)
	}

	// Re-authorize with changed content and RequestID.
	req2 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 2, CAS: 1, Items: []p.DeskItemIntent{
		deskNewItem("a", "A-changed", "r1-rewritten"),
	}}
	if _, err := s.DeskSubmit(t.Context(), req2); err != nil {
		t.Fatal("reauthorize:", err)
	}
	st = deskLoad(t, s, "demo", "conv-1")
	a := st.Items["a"]
	if a.State != p.DeskItemUnknown || a.IssueID != "" || a.Intent.Title != "A" || a.Intent.RequestID != "r1" {
		t.Fatalf("unknown attempt must survive re-authorization with original evidence: %+v", a)
	}
	if a.Attempt != 1 || a.AttemptRevision != 1 || a.AttemptFacts == nil || a.AttemptFacts.RequestID != "r1" ||
		a.AttemptFacts.Title != "A" || a.AttemptFacts.Body != "body" {
		t.Fatalf("re-authorization must keep the attempt identity and dispatch facts verbatim: %+v", a)
	}
	var unknown bool
	for _, w := range a.Warnings {
		if contains(w, "unknown outcome") {
			unknown = true
		}
	}
	if !unknown {
		t.Fatalf("surviving unknown attempt must warn: %+v", a.Warnings)
	}

	// Withdraw it, then re-add: the unknown attempt still survives.
	req3 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 3, CAS: 2, Items: []p.DeskItemIntent{}}
	if _, err := s.DeskSubmit(t.Context(), req3); err != nil {
		t.Fatal("withdraw:", err)
	}
	req4 := p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 4, CAS: 3, Items: []p.DeskItemIntent{
		deskNewItem("a", "A-again", "r1-third"),
	}}
	if _, err := s.DeskSubmit(t.Context(), req4); err != nil {
		t.Fatal("re-add:", err)
	}
	st = deskLoad(t, s, "demo", "conv-1")
	a = st.Items["a"]
	if a.State != p.DeskItemUnknown || a.Intent.Title != "A" || a.Intent.RequestID != "r1" || a.Withdrawn {
		t.Fatalf("unknown attempt must survive withdrawal and re-add without a second create: %+v", a)
	}
	if a.Attempt != 1 || a.AttemptRevision != 1 || a.AttemptFacts == nil || a.AttemptFacts.RequestID != "r1" ||
		a.AttemptFacts.Title != "A" || a.AttemptFacts.Body != "body" {
		t.Fatalf("withdrawal and re-add must keep the attempt identity and dispatch facts verbatim: %+v", a)
	}
}

// A narrowed authorization keeps the surviving item's admitted attempt
// identity and dispatch facts (withdrawn siblings stay verbatim too),
// and the new revision immediately blocks the older in-flight write
// while the write gate still admits a fresh attempt of the current
// revision.
func TestDeskSubmitNarrowedAuthorizationKeepsAttemptIdentityAndBlocksOldWrites(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 1,
		Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1"), deskNewItem("b", "B", "r2")},
	}); err != nil {
		t.Fatal("submit:", err)
	}
	// Execution dispatches a's create under revision 1; the response is
	// still unknown when the narrowed authorization is accepted.
	st := deskLoad(t, s, "demo", "conv-1")
	rec := st.Items["a"]
	rec.State = p.DeskItemUnknown
	rec.Attempt = 1
	rec.AttemptRevision = 1
	rec.AttemptFacts = &deskAttempt{RequestID: "r1", Title: "A", Body: "body", StartedAt: st.Auth.AcceptedAt}
	st.Items["a"] = rec
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("seed:", err)
	}

	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 2, CAS: 1,
		Items: []p.DeskItemIntent{deskNewItem("a", "A-narrowed", "r1")},
	}); err != nil {
		t.Fatal("narrow:", err)
	}
	st = deskLoad(t, s, "demo", "conv-1")
	a, b := st.Items["a"], st.Items["b"]
	if a.Intent.Title != "A" || a.Intent.RequestID != "r1" {
		t.Fatalf("surviving item must keep the attempted intent frozen: %+v", a)
	}
	if a.State != p.DeskItemUnknown {
		t.Fatalf("surviving item must stay unknown until facts are checked: %+v", a)
	}
	if a.Attempt != 1 || a.AttemptRevision != 1 || a.AttemptFacts == nil || a.AttemptFacts.Body != "body" {
		t.Fatalf("narrowing must keep the attempt identity and facts verbatim: %+v", a)
	}
	if !b.Withdrawn || b.Intent.Title != "B" {
		t.Fatalf("withdrawn sibling record must stay verbatim: %+v", b)
	}

	// The newer authorization immediately refuses the older in-flight
	// write (stale revision), and no unbound or mismatched attempt may
	// rewrite the surviving item either.
	for _, tc := range []struct {
		rev      p.DeskRevision
		attempt  int
		refusing bool
	}{
		{rev: 1, attempt: 1, refusing: true},
		{rev: 2, attempt: 0, refusing: true},
		{rev: 2, attempt: 1, refusing: true}, // persisted AttemptRevision is 1, not 2
	} {
		gate := s.DeskWriteGateFor("demo", "conv-1", tc.rev, tc.attempt)
		err := gate.AllowWrite(p.DeskWriteCreate, "r1")
		if !tc.refusing || err == nil {
			t.Fatalf("gate rev=%d attempt=%d must refuse: %v", tc.rev, tc.attempt, err)
		}
	}

	// A fresh attempt of the current revision (execution re-admits) is
	// the only write that passes.
	st = deskLoad(t, s, "demo", "conv-1")
	rec = st.Items["a"]
	rec.Attempt, rec.AttemptRevision = 2, 2
	st.Items["a"] = rec
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("reseed:", err)
	}
	gate := s.DeskWriteGateFor("demo", "conv-1", 2, 2)
	if err := gate.AllowWrite(p.DeskWriteCreate, "r1"); err != nil {
		t.Fatalf("current attempt must pass the gate: %v", err)
	}
}

// Create request identities stay owned by their item: a different key
// (including a historical withdrawn one) must not reuse another item's
// RequestID within the series or across series of the same project,
// while the SAME key reusing its own historical identity stays
// compatible.
func TestDeskSubmitRejectsRequestIdReuseByDifferentItem(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 1,
		Items: []p.DeskItemIntent{deskNewItem("a", "A", "r1"), deskNewItem("b", "B", "r2")},
	}); err != nil {
		t.Fatal("submit:", err)
	}
	// a is dispatched, then withdrawn; b stays.
	st := deskLoad(t, s, "demo", "conv-1")
	rec := st.Items["a"]
	rec.AttemptFacts = &deskAttempt{RequestID: "r1", Title: "A", Body: "body", StartedAt: st.Auth.AcceptedAt}
	st.Items["a"] = rec
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("seed:", err)
	}
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 2, CAS: 1,
		Items: []p.DeskItemIntent{deskNewItem("b", "B", "r2")},
	}); err != nil {
		t.Fatal("withdraw:", err)
	}

	// A different item must not take over the withdrawn item's identity.
	_, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 3, CAS: 2,
		Items: []p.DeskItemIntent{deskNewItem("b", "B", "r2"), deskNewItem("c", "C", "r1")},
	})
	deskWantReject(t, err, p.DeskConflictInvalidReference, "c")
	st = deskLoad(t, s, "demo", "conv-1")
	if st.Current != 2 {
		t.Fatalf("a rejected submit must leave no state change: current=%d", st.Current)
	}

	// The same item re-added with its own historical identity stays
	// compatible.
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 3, CAS: 2,
		Items: []p.DeskItemIntent{deskNewItem("b", "B", "r2"), deskNewItem("a", "A-again", "r1")},
	}); err != nil {
		t.Fatal("re-add with own request id:", err)
	}

	// Another series of the same project owning the identity is also
	// rejected: the host create marker and receipt path carry no series
	// component.
	scope2 := p.DeskScope{Project: "demo", SeriesKey: "conv-2", Closure: "dc-b"}
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: scope2, Revision: 1,
		Items: []p.DeskItemIntent{deskNewItem("x", "X", "r9")},
	}); err != nil {
		t.Fatal("second series:", err)
	}
	_, err = s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: 4, CAS: 3,
		Items: []p.DeskItemIntent{deskNewItem("b", "B", "r2"), deskNewItem("a", "A-again", "r9")},
	})
	deskWantReject(t, err, p.DeskConflictInvalidReference, "a")
	st = deskLoad(t, s, "demo", "conv-1")
	if st.Current != 3 {
		t.Fatalf("a cross-series collision must leave no state change: current=%d", st.Current)
	}
}

// Prewrite validation per review: whitespace-only titles and duplicate
// create request identities within one authorization are rejected
// before any I/O or persistence.
func TestDeskSubmitRejectsBlankTitlesAndDuplicateRequestIdentities(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	cases := []struct {
		name string
		req  p.DeskSubmitRequest
		key  string
	}{
		{"space title", p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
			{Key: "a", Kind: p.DeskItemNew, Title: "   ", RequestID: "r1"},
		}}, "a"},
		{"tab title", p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
			{Key: "a", Kind: p.DeskItemNew, Title: "\t", RequestID: "r1"},
		}}, "a"},
		{"duplicate request id", p.DeskSubmitRequest{Scope: deskScope("dc-a"), Revision: 1, Items: []p.DeskItemIntent{
			deskNewItem("a", "A", "r1"), deskNewItem("b", "B", "r1"),
		}}, "b"},
	}
	for _, tc := range cases {
		_, err := s.DeskSubmit(t.Context(), tc.req)
		deskWantReject(t, err, p.DeskConflictInvalidReference, tc.key)
	}
	if _, err := s.loadDeskState("demo", "conv-1"); !isNotExist(err) {
		t.Fatalf("rejected submits must not persist state, got %v", err)
	}
}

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

// Two concurrent DeskSubmits of DIFFERENT series of the same project
// using the same create RequestID must not both pass the cross-series
// scan and both save: the scan and the durable save are one atomic step
// under the per-project Desk lock, so exactly one submit is admitted and
// the other is rejected as an aliased identity. Different projects stay
// independent and are not exercised here (distinct lock keys).
func TestDeskSubmitConcurrentCrossSeriesRequestIdAdmitsExactlyOne(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	const shared = "shared-r"
	start := make(chan struct{})
	type outcome struct {
		series string
		err    error
	}
	results := make(chan outcome, 2)
	for _, series := range []string{"conv-1", "conv-2"} {
		go func(series string) {
			<-start
			_, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
				Scope:    p.DeskScope{Project: "demo", SeriesKey: series, Closure: "dc-" + series},
				Revision: 1,
				Items:    []p.DeskItemIntent{deskNewItem("x", "X", shared)},
			})
			results <- outcome{series, err}
		}(series)
	}
	close(start)
	admitted, rejected := 0, 0
	for i := 0; i < 2; i++ {
		o := <-results
		if o.err == nil {
			admitted++
		} else {
			rejected++
			if cs := deskConflicts(o.err); len(cs) == 0 || cs[0].Reason != p.DeskConflictInvalidReference {
				t.Fatalf("series %s rejected with unexpected error: %v", o.series, o.err)
			}
		}
	}
	if admitted != 1 || rejected != 1 {
		t.Fatalf("exactly one concurrent cross-series submit must be admitted: admitted=%d rejected=%d", admitted, rejected)
	}
	// The winner's durable state owns the identity; the loser left no
	// state behind (its series never persisted an authorization).
	owners := 0
	for _, series := range []string{"conv-1", "conv-2"} {
		st, err := s.loadDeskState("demo", series)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal("load:", err)
		}
		if st.Current == 1 {
			owners++
		}
	}
	if owners != 1 {
		t.Fatalf("exactly one series may durably own the identity: %d", owners)
	}
}

// An existing but unreadable sibling series state must NOT be treated as
// confirmed absence: the submit fails with an ownership-unconfirmed
// error instead of admitting a possibly aliased identity.
func TestDeskSubmitFailsWhenSiblingStateUnreadable(t *testing.T) {
	s, _, _, root := deskSubmitTest(t)
	// A sibling series directory whose state.json is a directory:
	// reading it fails with an error that is not NotExist.
	dir := filepath.Join(root, "desk", hash("desk", "demo", "conv-2"))
	if err := os.MkdirAll(filepath.Join(dir, "state.json"), 0o700); err != nil {
		t.Fatal("seed:", err)
	}
	_, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope:    deskScope("dc-a"),
		Revision: 1,
		Items:    []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	})
	if err == nil || !strings.Contains(err.Error(), "ownership unconfirmed") {
		t.Fatalf("unreadable sibling state must fail with ownership unconfirmed, got %v", err)
	}
	if st, err := s.loadDeskState("demo", "conv-1"); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			t.Fatal("load:", err)
		}
		if st.Current != 0 {
			t.Fatalf("a failed submit must leave no state change: current=%d", st.Current)
		}
	}
}

// A corrupt sibling state is likewise not confirmed absence.
func TestDeskSubmitFailsWhenSiblingStateCorrupt(t *testing.T) {
	s, _, _, root := deskSubmitTest(t)
	dir := filepath.Join(root, "desk", hash("desk", "demo", "conv-2"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal("seed:", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal("seed:", err)
	}
	_, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope:    deskScope("dc-a"),
		Revision: 1,
		Items:    []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	})
	if err == nil || !strings.Contains(err.Error(), "ownership unconfirmed") {
		t.Fatalf("corrupt sibling state must fail with ownership unconfirmed, got %v", err)
	}
}

// A sibling series directory without a state file — a series that never
// persisted an authorization — is a confirmed no-owner and does not
// block the submit.
func TestDeskSubmitAcceptsSiblingDirWithoutState(t *testing.T) {
	s, _, _, root := deskSubmitTest(t)
	dir := filepath.Join(root, "desk", hash("desk", "demo", "conv-2"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal("seed:", err)
	}
	if _, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope:    deskScope("dc-a"),
		Revision: 1,
		Items:    []p.DeskItemIntent{deskNewItem("a", "A", "r1")},
	}); err != nil {
		t.Fatal("submit:", err)
	}
}
