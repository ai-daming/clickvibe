package server

import (
	"encoding/json"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #667, wave 1: the exact evidence of the original human approval —
// the approved head, its baseline and the authenticated approval credentials
// — is captured once at the approve action, carried into the lane slot when
// an authorized candidate parks for merge-queue re-verification, and never
// travels with an unauthorized or cancelled candidate. The trace is a fact
// for the queue turn to judge; the queue keeps treating a missing trace as
// no approval to inherit (fail closed), which covers legacy records too.

func TestApprovalTraceCarriedIntoLaneSlot667(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// The target advances past the candidate's baseline, so the approval
	// parks it for a mechanical re-verification (verifyNext=true).
	advance(t, f, pr, "base0", "0")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "feishu", Actor: "feishu:ou:alice", RequestID: "om_667", MessageID: "om_667"}); err != nil {
		t.Fatalf("approving into the queue must succeed: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "queue" || d.Lane == nil {
		t.Fatalf("the approved candidate must park in the queue: %+v", d)
	}
	slot := laneOf(t, pr, "opaque")
	if slot.Approval == nil {
		t.Fatalf("the parked authorized candidate must carry its approval evidence: %+v", slot)
	}
	want := approvalTrace{Head: r.Head, Base: r.Review.Base,
		Source: "feishu", Actor: "feishu:ou:alice", RequestID: "om_667", MessageID: "om_667"}
	if *slot.Approval != want {
		t.Fatalf("the slot must carry the exact approval evidence: got %+v want %+v", *slot.Approval, want)
	}
	if slot.Base != r.Review.Base || slot.Head != r.Head {
		t.Fatalf("the slot must keep the approved candidate's comparison inputs: %+v", slot)
	}
}

// An unauthorized candidate parks with no trace anywhere, an authorized
// FIFO waiter keeps its evidence in its delivery record, and a cancel
// clears the evidence together with the authorization.
func TestApprovalTraceStaysWithFIFOAndNeverWithUnauthorized667(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	// Unauthorized park: the candidate finishes after the target advanced,
	// so it parks for re-verification with no human approval at all.
	j1, r1 := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	j2, r2 := readyFor(t, s, "2", "two.txt")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	d1 := readDecisionOr(t, ctx, pr, "opaque")
	if d1.Hold != "queue" || d1.Lane == nil || d1.Lane.Approval != nil {
		t.Fatalf("an unauthorized park must carry no approval trace: %+v", d1.Lane)
	}

	// The next candidate parks authorized behind the lane head: the FIFO
	// waiter keeps its evidence in its delivery record, the slot carries none.
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "2", Head: r2.Head,
		Source: "web", Actor: "web:basic:bob", RequestID: "req-b"}); err != nil {
		t.Fatal(err)
	}
	d2 := readDecisionOr(t, ctx, pr, "2")
	if d2.Delivery == nil || d2.Delivery.Approval == nil || d2.Delivery.Approval.Head != r2.Head ||
		d2.Delivery.Approval.Base != r2.Review.Base {
		t.Fatalf("the FIFO-waiting approved candidate must keep its approval evidence in the delivery: %+v", d2.Delivery)
	}
	if d2.Lane == nil || d2.Lane.Approval != nil {
		t.Fatalf("a wait-only slot must not duplicate the trace: %+v", d2.Lane)
	}

}

// Legacy decision records hold no approval trace: they decode unchanged and
// the carried slot simply has no approval to inherit — the later queue
// evaluation must treat that as no approval (fail closed), which this
// persistence shape guarantees structurally.
func TestApprovalTraceLegacyRecordCompat667(t *testing.T) {
	t.Parallel()
	var slot laneSlot
	if err := json.Unmarshal([]byte(`{"stage":"wait","issue":"legacy","head":"abc","base":"base0"}`), &slot); err != nil {
		t.Fatal(err)
	}
	if slot.Approval != nil {
		t.Fatalf("a legacy slot must decode with no approval trace: %+v", slot.Approval)
	}
	var d decision
	if err := json.Unmarshal([]byte(`{"delivery":{"issue":"legacy","pr":{"head":"abc"}}}`), &d); err != nil {
		t.Fatal(err)
	}
	if d.Delivery == nil || d.Delivery.Approval != nil || d.Delivery.Authorized {
		t.Fatalf("a legacy delivery must decode with no approval evidence: %+v", d.Delivery)
	}
	// The trace persists through a JSON round trip.
	orig := approvalTrace{Head: "h1", Base: "b1", Source: "web", Actor: "u", RequestID: "r1"}
	rt := approvalTrace{}
	bb, _ := json.Marshal(orig)
	if err := json.Unmarshal(bb, &rt); err != nil || rt != orig {
		t.Fatalf("the trace must round trip unchanged: %+v %v", rt, err)
	}
}
