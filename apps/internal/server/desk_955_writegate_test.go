package server

// Focused tests for the desk write-time authorization checkpoint (#955):
// the Server-backed gate's judgement against the durable series state.
// The host-side placement is covered by the host package tests.

import (
	"errors"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskGateSubmit accepts one authorization with the given items.
func deskGateSubmit(t *testing.T, s *Server, revision p.DeskRevision, cas p.DeskRevision, items []p.DeskItemIntent) {
	t.Helper()
	_, err := s.DeskSubmit(t.Context(), p.DeskSubmitRequest{
		Scope: deskScope("dc-a"), Revision: revision, CAS: cas, Items: items,
	})
	if err != nil {
		t.Fatal("submit:", err)
	}
}

func deskGateRefusal(t *testing.T, err error) p.DeskError {
	t.Helper()
	if err == nil {
		t.Fatal("expected a refusal, got nil error")
	}
	var de *p.DeskError
	if !errors.As(err, &de) {
		t.Fatalf("refusal must be a structured DeskError: %T %v", err, err)
	}
	if !errors.Is(err, p.ErrDeskWriteRefused) {
		t.Fatalf("refusal must unwrap to ErrDeskWriteRefused: %v", err)
	}
	return *de
}

func TestDeskGate955AllowsFreshPendingCreate(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	deskGateSubmit(t, s, 1, 0, []p.DeskItemIntent{deskNewItem("a", "A", "req-a")})
	gate := s.DeskWriteGateFor("demo", "conv-1", 1, 0)
	if err := gate.AllowWrite(p.DeskWriteCreate, "req-a"); err != nil {
		t.Fatalf("a pending item of the current revision must write: %v", err)
	}
	if err := gate.AllowWrite(p.DeskWriteRelease, "req-a"); err != nil {
		t.Fatalf("the release checkpoint of a fresh item is not refused: %v", err)
	}
}

func TestDeskGate955RejectsWriteAfterNewerAuthorizationLands(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	deskGateSubmit(t, s, 1, 0, []p.DeskItemIntent{deskNewItem("a", "A", "req-a")})
	// The operation was prepared under revision 1; while it was running a
	// newer authorization (revision 2, without the item) is accepted.
	deskGateSubmit(t, s, 2, 1, []p.DeskItemIntent{deskNewItem("b", "B", "req-b")})
	gate := s.DeskWriteGateFor("demo", "conv-1", 1, 0)
	de := deskGateRefusal(t, gate.AllowWrite(p.DeskWriteCreate, "req-a"))
	if de.Conflicts[0].Reason != p.DeskConflictStaleRevision {
		t.Fatalf("expected stale-revision, got %+v", de.Conflicts)
	}
}

func TestDeskGate955RejectsWithdrawnItem(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	deskGateSubmit(t, s, 1, 0, []p.DeskItemIntent{deskNewItem("a", "A", "req-a")})
	deskGateSubmit(t, s, 2, 1, []p.DeskItemIntent{deskNewItem("b", "B", "req-b")})
	// The gate names the current revision; the item itself was withdrawn
	// by it, so nothing may write.
	gate := s.DeskWriteGateFor("demo", "conv-1", 2, 0)
	for _, op := range []p.DeskWriteOp{p.DeskWriteCreate, p.DeskWriteRelease} {
		de := deskGateRefusal(t, gate.AllowWrite(op, "req-a"))
		if de.Conflicts[0].Reason != p.DeskConflictInvalidReference {
			t.Fatalf("%s: expected invalid-reference, got %+v", op, de.Conflicts)
		}
	}
}

func TestDeskGate955RejectsCreateOfConfirmedIssue(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	deskGateSubmit(t, s, 1, 0, []p.DeskItemIntent{deskNewItem("a", "A", "req-a")})
	st := deskLoad(t, s, "demo", "conv-1")
	rec := st.Items["a"]
	rec.IssueID = "42"
	rec.State = p.DeskItemCreated
	st.Items["a"] = rec
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("save:", err)
	}
	gate := s.DeskWriteGateFor("demo", "conv-1", 1, 0)
	de := deskGateRefusal(t, gate.AllowWrite(p.DeskWriteCreate, "req-a"))
	if de.Conflicts[0].Key != "a" {
		t.Fatalf("the refusal must name the item: %+v", de.Conflicts)
	}
}

func TestDeskGate955RejectsCreateOfUnknownAttempt(t *testing.T) {
	// An admitted attempt with an unknown outcome must never rewrite:
	// only read-only fact reconciliation is allowed — including a gate
	// bound to an attempt ordinal the record does not carry.
	s, _, _, _ := deskSubmitTest(t)
	deskGateSubmit(t, s, 1, 0, []p.DeskItemIntent{deskNewItem("a", "A", "req-a")})
	st := deskLoad(t, s, "demo", "conv-1")
	rec := st.Items["a"]
	rec.State = p.DeskItemUnknown
	st.Items["a"] = rec
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("save:", err)
	}
	gate := s.DeskWriteGateFor("demo", "conv-1", 1, 0)
	de := deskGateRefusal(t, gate.AllowWrite(p.DeskWriteCreate, "req-a"))
	if de.Conflicts[0].Key != "a" {
		t.Fatalf("the refusal must name the item: %+v", de.Conflicts)
	}
	bound := s.DeskWriteGateFor("demo", "conv-1", 1, 3)
	deskGateRefusal(t, bound.AllowWrite(p.DeskWriteCreate, "req-a"))
}

func TestDeskGate955AllowsOwnAttemptWriteWhileUnknown(t *testing.T) {
	// The minimal attempt contract: a gate built for the exact attempt
	// ordinal and revision the durable record marks in-flight is that
	// write's own authorization, so it passes while the outcome is still
	// unknown; any other identity refuses.
	s, _, _, _ := deskSubmitTest(t)
	deskGateSubmit(t, s, 1, 0, []p.DeskItemIntent{deskNewItem("a", "A", "req-a")})
	st := deskLoad(t, s, "demo", "conv-1")
	rec := st.Items["a"]
	rec.State = p.DeskItemUnknown
	rec.Attempt = 3
	rec.AttemptRevision = 1
	st.Items["a"] = rec
	if err := s.saveDeskState(st); err != nil {
		t.Fatal("save:", err)
	}
	own := s.DeskWriteGateFor("demo", "conv-1", 1, 3)
	if err := own.AllowWrite(p.DeskWriteCreate, "req-a"); err != nil {
		t.Fatalf("the attempt's own write must pass the unknown state: %v", err)
	}
	older := s.DeskWriteGateFor("demo", "conv-1", 1, 2)
	deskGateRefusal(t, older.AllowWrite(p.DeskWriteCreate, "req-a"))
}

func TestDeskGate955RejectsUnacceptedAndUnknownSeries(t *testing.T) {
	s, _, _, _ := deskSubmitTest(t)
	// No accepted revision at all.
	gate := s.DeskWriteGateFor("demo", "conv-1", 1, 0)
	if err := gate.AllowWrite(p.DeskWriteCreate, "req-a"); err == nil {
		t.Fatal("a series without authorization must refuse every write")
	}
	deskGateSubmit(t, s, 1, 0, []p.DeskItemIntent{deskNewItem("a", "A", "req-a")})
	// A revision beyond the accepted one was never authorized.
	future := s.DeskWriteGateFor("demo", "conv-1", 2, 0)
	de := deskGateRefusal(t, future.AllowWrite(p.DeskWriteCreate, "req-a"))
	if de.Conflicts[0].Reason != p.DeskConflictInvalidReference {
		t.Fatalf("expected invalid-reference, got %+v", de.Conflicts)
	}
	// A request identity no item carries is refused.
	de = deskGateRefusal(t, gate.AllowWrite(p.DeskWriteCreate, "req-other"))
	if de.Conflicts[0].Reason != p.DeskConflictInvalidReference {
		t.Fatalf("expected invalid-reference, got %+v", de.Conflicts)
	}
}
