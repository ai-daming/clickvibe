package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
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
	t.Parallel()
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

// The Web Console approval route (/api/actions, wrapped by the parent
// Server's BasicAuth) returns the same success for both queue-entry branches
// and reads the parked exact candidate back through /api/items — no error
// response, no failure audit, and no merge write.
func TestWebConsoleApproveQueueRoute664(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j1, r1 := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	advance(t, f, pr, "base0", "0")
	j2, r2 := readyFor(t, s, "2", "two.txt")
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}

	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	web := s.Handler("exec-secret", "admin", "pass", ui)
	post := func(issue, head, requestID string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"project": pr.Name, "issue": issue, "action": "approve",
			"head": head, "request_id": requestID,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/actions", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth("admin", "pass")
		rec := httptest.NewRecorder()
		web.ServeHTTP(rec, req)
		return rec
	}
	items := func() []p.Item {
		req := httptest.NewRequest(http.MethodGet, "/api/items?project="+pr.Name, nil)
		req.SetBasicAuth("admin", "pass")
		rec := httptest.NewRecorder()
		web.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Web Console items must succeed: %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Items []p.Item `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("Web Console items must decode: %v %s", err, rec.Body.String())
		}
		return out.Items
	}

	for _, tc := range []struct{ issue, head, reqID, detail string }{
		{"opaque", r1.Head, "req-route-q1", "已进入合并队列：合入前目标分支已推进，候选需要按序重验。"},
		{"2", r2.Head, "req-route-q2", "已进入合并队列：等待前序候选按序合入。"},
	} {
		rec := post(tc.issue, tc.head, tc.reqID)
		if rec.Code != http.StatusOK {
			t.Fatalf("Web Console approve for %s must succeed: %d %s", tc.issue, rec.Code, rec.Body.String())
		}
		var resp struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.OK || resp.Error != "" {
			t.Fatalf("Web Console approve for %s must answer ok: %s %v", tc.issue, rec.Body.String(), err)
		}
		it, err := s.Item(ctx, pr.Name, tc.issue)
		if err != nil || it.Status != "queue" || it.PR.Head != tc.head || it.PR.Merged ||
			!strings.Contains(it.Detail, tc.detail) {
			t.Fatalf("Web Console queue readback for %s lost the parked candidate: %+v %v", tc.issue, it, err)
		}
		found := false
		for _, cardItem := range items() {
			if cardItem.Issue.ID == tc.issue && cardItem.Status == "queue" &&
				cardItem.PR.Head == tc.head && !cardItem.PR.Merged &&
				strings.Contains(cardItem.Detail, tc.detail) {
				found = true
			}
		}
		if !found {
			t.Fatalf("Web Console /api/items for %s must show the queued exact candidate: %+v", tc.issue, items())
		}
		es := manualAuditLogs(t, s, pr.Name, tc.issue, "approve")
		if len(es) != 1 || es[0].Audit == nil || es[0].Audit.Outcome != "accepted" ||
			es[0].Audit.Source != "web" || es[0].Audit.Actor != "web:basic:admin" ||
			es[0].Audit.RequestID != tc.reqID || es[0].Candidate != tc.head {
			t.Fatalf("Web Console queue entry audit for %s must stay accepted and candidate-bound: %+v", tc.issue, es)
		}
	}
	if f.merges != 0 {
		t.Fatalf("a Web Console queue entry must not merge anything: %+v", f)
	}
}

// An approval whose round is returned to the Lead inside the merge gate
// (the reviewed issue version drifted) is a real failure, not a queue
// entry: Act reports the returned round, the decision holds a Lead handoff
// instead of any lane position, and the delivery audit records the refusal.
func TestApproveReturnToLeadStillFails664(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// The reviewed issue version drifts before the human approves.
	f.issues[0].Body += "\nupdated requirement"
	err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-return"})
	if err == nil || !strings.Contains(err.Error(), "Issue 已更新") {
		t.Fatalf("a returned round must surface its return reason: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "" || d.Delivery != nil || d.Lane != nil || d.Handoff == nil {
		t.Fatalf("the round must return to the Lead with its handoff, no queue position: %+v", d)
	}
	es := deliveryAuditEvents(t, s, pr, "opaque")
	ref := findAudit(es, "return/refused")
	if ref == nil || ref.Audit == nil || ref.Audit.Outcome != "refused" ||
		!strings.Contains(ref.Audit.Reason, "退回 Lead") || !strings.Contains(ref.Audit.Reason, "Issue 已更新") {
		t.Fatalf("the return must be a delivery-audit refusal with its reason: %+v", ref)
	}
	if findAudit(es, "lane/noted") != nil {
		t.Fatalf("a returned round must never record a queue entry: %+v", es)
	}
	// The human's approval instruction remains recorded as accepted, while
	// the delivery chain records its refused effect.
	approve := manualAuditLogs(t, s, pr.Name, "opaque", "approve")
	if len(approve) != 1 || approve[0].Audit == nil || approve[0].Audit.Outcome != "accepted" ||
		approve[0].Audit.RequestID != "req-return" {
		t.Fatalf("the human instruction audit must remain one accepted bound record: %+v", approve)
	}
}

// An external merge write that fails for real reports the failure: no
// queue wording, an explicit unconfirmed stop, and no accepted-queue
// readback for the channel to render green.
func TestApproveMergeFailureStillFails664(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	f.failMerge = true
	err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-fail"})
	if err == nil || !strings.Contains(err.Error(), "merge") {
		t.Fatalf("a failed external merge must surface its failure: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || d.Lane != nil || d.Delivery == nil || d.Delivery.Pending != "merge" ||
		d.Delivery.PR.Merged {
		t.Fatalf("a failed merge must stop unconfirmed without a queue position: %+v", d)
	}
	es := deliveryAuditEvents(t, s, pr, "opaque")
	unconfirmed := findAudit(es, "merge/unconfirmed")
	if unconfirmed == nil || unconfirmed.Audit == nil || unconfirmed.Audit.Outcome != "unconfirmed" ||
		!strings.Contains(unconfirmed.Audit.Reason, "merge unknown") {
		t.Fatalf("the failed merge must record an unconfirmed delivery audit with its cause: %+v", unconfirmed)
	}
	if findAudit(es, "lane/noted") != nil {
		t.Fatalf("a failed merge must never record a queue entry: %+v", es)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "needs_input" || it.WaitKind != "" || it.WaitText != "" || it.PR.Head != r.Head || it.PR.Merged ||
		strings.Contains(it.Detail, "已进入合并队列") || !strings.Contains(it.Detail, "merge not confirmed") {
		t.Fatalf("the failed merge readback must not claim a queued/merged candidate: %+v %v", it, err)
	}
}

// nthGetFailHost fails exactly the nth Get, so a test can let Act's own
// initial read succeed and lose the read inside the merge gate.
type nthGetFailHost struct {
	*fixture
	calls  atomic.Int64
	failAt int64
}

func (h *nthGetFailHost) Get(ctx context.Context, id string) (p.Issue, error) {
	if h.calls.Add(1) == h.failAt {
		return p.Issue{}, errors.New("read lost")
	}
	return h.fixture.Get(ctx, id)
}

// The failure paths keep their errors: a changed candidate is refused with a
// rejected audit, and a lost read during the merge gate reports the failure
// instead of any queue wording.
func TestApproveFailuresStillReport664(t *testing.T) {
	t.Parallel()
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
	// Lost read inside the merge gate (Act's own initial read succeeds):
	// the approval reports the failure.
	s.hosts[pr.Name] = &nthGetFailHost{fixture: f, failAt: 2}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-lost"}); err == nil ||
		!strings.Contains(err.Error(), "read lost") {
		t.Fatalf("a lost gate read must surface its cause: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || d.Lane != nil || d.Delivery == nil || d.Delivery.Pending != "merge" ||
		!d.Delivery.PreMerge || !strings.Contains(d.Detail, "read lost") {
		t.Fatalf("a failed gate must stop visibly with a resumable breakpoint and no queue position: %+v", d)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "needs_input" || it.PR.Head != r.Head || it.PR.Merged ||
		strings.Contains(it.Detail, "已进入合并队列") {
		t.Fatalf("the failed gate readback must stay unconfirmed: %+v %v", it, err)
	}
	if findAudit(deliveryAuditEvents(t, s, pr, "opaque"), "lane/noted") != nil {
		t.Fatal("a failed gate read must never record a queue entry")
	}
}

// The queue readback of the parked PR is scoped to the queue hold: a lane
// slot reached through any other phase must not start presenting a PR as if
// it were queued or mergeable.
func TestDisplayItemQueueReadbackScopedToQueue664(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, true)
	issue := p.Issue{ID: "opaque", Title: "work", Body: "goal"}
	lane := &laneSlot{Stage: laneChecks, Issue: "opaque", Head: "lanehead", Branch: "cv/queue", Base: "base",
		PriorPR: p.PR{ID: "pr", Head: "priorhead", Branch: "cv/prior", Base: "prior"}}
	d := decision{Hold: "needs_input", Lane: lane}
	it := s.displayItem(pr.Name, issue, d, lease{})
	if it.PR != (p.PR{}) || it.TargetBranch != "" {
		t.Fatalf("a non-queue lane phase must not expose a PR: %+v", it)
	}
	d.Hold = "queue"
	it = s.displayItem(pr.Name, issue, d, lease{})
	if it.Status != "queue" || it.PR.Head != "lanehead" || it.PR.Branch != "cv/queue" ||
		it.PR.Base != "base" || it.PR.Merged || it.PR.Closed || it.TargetBranch != pr.Base {
		t.Fatalf("the queue hold must expose the parked exact PR: %+v", it)
	}
}
