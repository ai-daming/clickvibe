package server

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #664: a human approval that ends in the merge queue — either because
// the target branch advanced past the candidate's baseline (mechanical
// re-verification) or because an older candidate still holds the lane (FIFO
// wait) — is a normal accepted outcome. Act("approve") returns nil, the
// audit records the accepted decision (never a failure), and the Item
// readback still exposes the exact approved candidate so the connector and
// the Web Console can confirm the queue entry against the head they acted
// on.
func TestApproveQueueParkIsAcceptedOutcome664(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j1, r1 := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	// The target advances after the first candidate's publication: its
	// approval parks it for a mechanical re-verification (verifyNext=true).
	advance(t, f, pr, "base0", "0")
	// The second candidate publishes on the advanced tip, so its approval
	// keeps a valid baseline and parks only on the FIFO wait behind the
	// first candidate (verifyNext=false).
	j2, r2 := readyFor(t, s, "2", "two.txt")
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}

	// Branch 1: target moved → re-verification park, reported as success.
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r1.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-q1"}); err != nil {
		t.Fatalf("approving into the re-verification queue must succeed: %v", err)
	}
	d1 := readDecisionOr(t, ctx, pr, "opaque")
	if d1.Hold != "queue" || d1.Lane == nil || d1.Lane.Head != r1.Head || d1.Delivery != nil {
		t.Fatalf("the approved candidate must park with its exact head: %+v", d1)
	}
	if !strings.Contains(d1.Detail, "已进入合并队列") {
		t.Fatalf("the queue detail must name the entry: %+v", d1.Detail)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "queue" || it.PR.Head != r1.Head || it.PR.Merged {
		t.Fatalf("the queue readback must expose the parked exact candidate: %+v %v", it, err)
	}

	// Branch 2: FIFO wait behind the lane head, delivery record intact.
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "2", Head: r2.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-q2"}); err != nil {
		t.Fatalf("approving behind the lane head must succeed: %v", err)
	}
	d2 := readDecisionOr(t, ctx, pr, "2")
	if d2.Hold != "queue" || d2.Lane == nil || d2.Delivery == nil || d2.Delivery.Pending != "lane" ||
		d2.Delivery.PR.Head != r2.Head {
		t.Fatalf("the FIFO-waiting candidate must keep its delivery record in the lane: %+v", d2)
	}
	if !strings.Contains(d2.Detail, "等待前序候选按序合入") {
		t.Fatalf("the FIFO wait detail must name the wait: %+v", d2.Detail)
	}
	it2, err := s.Item(ctx, pr.Name, "2")
	if err != nil || it2.Status != "queue" || it2.PR.Head != r2.Head {
		t.Fatalf("the FIFO readback must expose the standing candidate: %+v %v", it2, err)
	}
	if f.merges != 0 {
		t.Fatalf("a queue entry must not merge anything: %+v", f)
	}

	// Both approvals audit as accepted human decisions, never as failures.
	for _, tc := range []struct{ issue, req, head string }{
		{"opaque", "req-q1", r1.Head}, {"2", "req-q2", r2.Head},
	} {
		es := manualAuditLogs(t, s, pr.Name, tc.issue, "approve")
		if len(es) != 1 || es[0].Audit == nil || es[0].Audit.Outcome != "accepted" {
			t.Fatalf("queue entry audit must be one accepted record (%s): %+v", tc.issue, es)
		}
		if es[0].Audit.RequestID != tc.req || es[0].Candidate != tc.head {
			t.Fatalf("the accepted audit stays bound to the exact request and candidate: %+v", es[0].Audit)
		}
	}
}

// The failure paths keep their errors: a changed candidate is refused with a
// rejected audit, and a lost read during the merge gate reports the failure
// instead of any queue wording.
func TestApproveFailuresStillReport664(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// Candidate changed: the signed head no longer matches.
	stale := p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: "otherhead",
		Source: "web", Actor: "web:basic:alice", RequestID: "req-stale"}
	if err := s.Act(ctx, stale); err == nil {
		t.Fatal("a changed candidate must be refused")
	}
	es := manualAuditLogs(t, s, pr.Name, "opaque", "approve")
	if len(es) != 1 || es[0].Audit == nil || es[0].Audit.Outcome != "rejected" {
		t.Fatalf("the stale approval must audit as rejected: %+v", es)
	}
	// Lost read inside the merge gate: the approval reports the failure.
	f.failGet = 1
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head}); err == nil {
		t.Fatal("a lost gate read must not read as a successful queue entry")
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold == "queue" || d.Lane != nil {
		t.Fatalf("a failed gate must not present a queue position: %+v", d)
	}
}
