package server

// The terminal-residue convergence of #1106: a decision that already
// reached Hold "closed" with no pending receipt proved its merge, its issue
// closure and the read-back at the terminal save itself. A residual
// approval_notice or delivery.ApprovalMessage beside that state never
// re-opens the recovery: the pass settles what the terminal state still
// owes — the approval receipt under its stable identifier at most once
// more, the completion notice while it stays owed — converges the residual
// fields onto the record, and every later pass and restart finds a record
// the scan's own filter leaves fully silent. No GitHub Get/Lookup, no
// recover, no further emit — while the approval-hold replay (#783) and the
// FinishNotice completion replay (#624) keep their own semantics.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// silentHost counts the recovery pass's remote reads on top of the fixture.
type silentHost struct {
	*fixture
	gets    int
	lookups int
}

func (h *silentHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.gets++
	return h.fixture.Get(ctx, id)
}

func (h *silentHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	h.lookups++
	return h.fixture.Lookup(ctx, id, branch)
}

// collectServerComments registers an ordinary-route subscriber that records
// the server comments of one issue.
func collectServerComments(s *Server, pr p.Project, id string) chan p.Comment {
	ch := make(chan p.Comment, 16)
	s.OnIssueMessage(func(it p.Item, c p.Comment) {
		if it.Project == pr.Name && it.Issue.ID == id && c.Role == "server" {
			ch <- c
		}
	})
	return ch
}

// drainCommentChannel empties a subscriber channel and returns what it held.
func drainCommentChannel(ch chan p.Comment) []p.Comment {
	var got []p.Comment
	for len(ch) > 0 {
		got = append(got, <-ch)
	}
	return got
}

// waitForTerminalResidueSettled polls until the terminal record carries
// neither an owed notice nor a receipt.
func waitForTerminalResidueSettled(t *testing.T, ctx context.Context, pr p.Project, id string) decision {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		d := readDecisionOr(t, ctx, pr, id)
		if d.Delivery != nil && d.Delivery.ApprovalMessage == "" && d.ApprovalNotice == "" {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("the terminal residue never converged: notice=%q message=%q", d.ApprovalNotice, d.Delivery.ApprovalMessage)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A closed record persisted with a residual approval_notice and approval
// receipt — the exact shape observed in production — converges on the
// first pass without any remote read: one receipt emit under the stable
// identifier, then a record the scan never picks up again, across
// duplicate passes and a restart.
func TestClosedResidue1106ConvergesSilently(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &silentHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	// The production shape: closed, nothing pending, the finish notice
	// settled, the approval fields left behind.
	d := decision{Hold: "closed", Detail: "已完成。已合并到 " + pr.Base,
		Delivery: &delivery{Issue: "opaque", Summary: "已完成。已合并到 " + pr.Base,
			PR: p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}}}
	d.Delivery.ApprovalMessage = "req-approval"
	d.ApprovalNotice = approvalNoticeID(pr.Name, "opaque", seed.head)
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	ch := collectServerComments(s, pr, "opaque")
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	got := drainCommentChannel(ch)
	if len(got) != 1 || got[0].ID != "req-approval" {
		t.Fatalf("exactly one approval receipt under its stable id: %+v", got)
	}
	if !strings.Contains(got[0].Text, "已完成") {
		t.Fatalf("the receipt names the merged terminal fact: %q", got[0].Text)
	}
	if h.gets != 0 || h.lookups != 0 {
		t.Fatalf("the settled terminal never reads the remote: gets=%d lookups=%d", h.gets, h.lookups)
	}
	d = waitForTerminalResidueSettled(t, ctx, pr, "opaque")
	if d.Hold != "closed" {
		t.Fatalf("the record stays terminal: %+v", d)
	}
	// From here on the record is fully silent: no reads, no emits.
	silence := func(t *testing.T, s *Server) {
		t.Helper()
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		if rest := drainCommentChannel(ch); len(rest) != 0 {
			t.Fatalf("the converged terminal never emits again: %+v", rest)
		}
		if h.gets != 0 || h.lookups != 0 {
			t.Fatalf("the converged terminal never reads the remote: gets=%d lookups=%d", h.gets, h.lookups)
		}
	}
	silence(t, s)
	silence(t, s)
	s2 := restart(t, s, pr)
	ch2 := collectServerComments(s2, pr, "opaque")
	if _, err := s2.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if rest := drainCommentChannel(ch2); len(rest) != 0 {
		t.Fatalf("a restart stays silent on the converged record: %+v", rest)
	}
	if h.gets != 0 || h.lookups != 0 {
		t.Fatalf("a restart never reads the converged record's remote: gets=%d lookups=%d", h.gets, h.lookups)
	}
}

// The end-to-end flow: an approval notice that never settled (its channel
// receipt stayed unknown) when the human approves, merges and closes. The
// terminal pass carries both the approval receipt and the completion
// notice exactly once, converges the residual approval_notice and
// ApprovalMessage onto the record, and later passes and a restart replay
// nothing.
func TestApproveMergeClose1106SettlesUnsettledApprovalNotice(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	clk := armClock(s)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	sub := approvalSubscriber{status: p.ReceiptUnknown}
	sub.register(s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := gatePassToApproval(t, ctx, s, h, clk, pr, j.Issue.ID)
	if len(sub.snapshot()) != 1 {
		t.Fatalf("the approval notice went out once: %+v", sub.snapshot())
	}
	if d.ApprovalNotice == "" {
		t.Fatalf("the unknown receipt keeps the identifier armed: %+v", d)
	}
	// The human approves the candidate that still owes its approval notice.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head, RequestID: "human-req-1"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the approval merges and closes: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Delivery.ApprovalMessage != "human-req-1" || d.ApprovalNotice == "" {
		t.Fatalf("the merged terminal carries the unsettled residue: %+v", d)
	}
	ch := collectServerComments(s, pr, j.Issue.ID)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	got := drainCommentChannel(ch)
	var receipts, finishes int
	finishID := hash(pr.Name + "/" + j.Issue.ID, "finish")
	for _, c := range got {
		id := c.ID
		if id == "" {
			// The completion notice carries the stable identifier in its
			// request id; the release lines carry neither.
			id = c.RequestID
		}
		switch id {
		case "human-req-1":
			receipts++
		case finishID:
			finishes++
		default:
			t.Fatalf("an unexpected server comment: %+v", c)
		}
	}
	if receipts != 1 || finishes != 1 {
		t.Fatalf("exactly one receipt and one completion notice: %+v", got)
	}
	// The residue converged; the terminal stays silent afterwards.
	d = waitForTerminalResidueSettled(t, ctx, pr, j.Issue.ID)
	if d.FinishNotice != "" {
		t.Fatalf("the completion notice settled with the residue: %+v", d)
	}
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if rest := drainCommentChannel(ch); len(rest) != 0 {
		t.Fatalf("the settled terminal never re-announces: %+v", rest)
	}
	s2 := restart(t, s, pr)
	ch2 := collectServerComments(s2, pr, j.Issue.ID)
	if _, err := s2.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if rest := drainCommentChannel(ch2); len(rest) != 0 {
		t.Fatalf("a restart stays silent on the settled terminal: %+v", rest)
	}
}
