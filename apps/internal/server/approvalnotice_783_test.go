package server

// The approval notice of #783: a candidate that first rests behind the
// hosted-CI gate (Hold "blocked", Pending "gate") owes no approval notice —
// no card, no @. When the gate passes and the recovery path moves the exact
// candidate into Hold "approval", the Server emits the approval notice under
// the stable identifier the decision armed, bound to the candidate's head,
// and settles the identifier only on the channels' NoticeReceipt class:
// confirmed clears it, not_sent or unknown keep it armed for the replay,
// which carries the very same id so the channels never double the card or
// the @ round. A legacy record resting in approval without the armed
// identifier never owes a notice, and the fallback ordinary emit reaches
// the channels that only subscribed the ordinary route.

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// approvalSubscriber records the approval notices it received and answers
// with a configurable receipt class.
type approvalSubscriber struct {
	mu     sync.Mutex
	got    []p.Comment
	status p.NoticeReceiptStatus
}

func (a *approvalSubscriber) register(s *Server) {
	s.OnApprovalNotice(func(it p.Item, c p.Comment) p.NoticeReceipt {
		a.mu.Lock()
		a.got = append(a.got, c)
		status := a.status
		a.mu.Unlock()
		return p.NoticeReceipt{Notice: c.RequestID, Status: status}
	})
}

// snapshot returns a safe copy of the notices received so far; every
// assertion reads through it instead of touching the slice live.
func (a *approvalSubscriber) snapshot() []p.Comment {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]p.Comment(nil), a.got...)
}

// setStatus changes the receipt class the subscriber answers with; the
// callback reads it under the same lock, so a mid-flight switch is safe.
func (a *approvalSubscriber) setStatus(st p.NoticeReceiptStatus) {
	a.mu.Lock()
	a.status = st
	a.mu.Unlock()
}

// waitForApprovalSettle polls until the owed identifier reaches the wanted
// state, failing the test past the deadline.
func waitForApprovalSettle(t *testing.T, ctx context.Context, s *Server, pr p.Project, id string, owed bool) decision {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		d := readDecisionOr(t, ctx, pr, id)
		if (d.ApprovalNotice != "") == owed {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("the approval identifier never settled to owed=%v: %+v", owed, d)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// testClock is a race-free simulated clock: the Server keeps one stable
// closure for its whole life and the tests move the offset atomically, so
// a live settlement goroutine reading s.now never races the simulated
// time's advance the way swapping the s.now field itself would.
type testClock struct {
	real func() time.Time
	off  atomic.Int64 // nanoseconds ahead of real time
}

func (c *testClock) Now() time.Time          { return c.real().Add(time.Duration(c.off.Load())) }
func (c *testClock) advance(d time.Duration) { c.off.Add(int64(d)) }

// armClock installs a testClock on the server before any goroutine runs.
func armClock(s *Server) *testClock {
	c := &testClock{real: time.Now}
	s.now = c.Now
	return c
}

// dueReconcile783 is the local shape of dueReconcile: it moves the
// testClock past the armed wait and re-drives the interrupted step with no
// live claim, without ever touching the s.now field.
func dueReconcile783(t *testing.T, s *Server, clk *testClock, n int) {
	t.Helper()
	clk.advance(waitBackoff(n, "checks") + time.Minute)
	if job, err := s.Claim(t.Context()); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
}

// gatePassToApproval moves the candidate past the pending hosted-CI gate on
// the due re-drive and returns the decision resting in the approval hold
// with its armed identifier.
func gatePassToApproval(t *testing.T, ctx context.Context, s *Server, h *gateHost, clk *testClock, pr p.Project, id string) decision {
	t.Helper()
	h.verdict = ""
	dueReconcile783(t, s, clk, 1)
	d := readDecisionOr(t, ctx, pr, id)
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Pending != "" {
		t.Fatalf("the gate pass opened the approval hold: %+v", d)
	}
	return d
}

func TestApprovalNotice783EmitsOnceAfterGatePasses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	clk := armClock(s)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	sub := approvalSubscriber{status: p.ReceiptConfirmed}
	sub.register(s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "blocked" || d.Delivery.Pending != "gate" || d.ApprovalNotice != "" {
		t.Fatalf("the blocked gate owes no approval notice: %+v", d)
	}
	if len(sub.snapshot()) != 0 {
		t.Fatalf("no approval notice while the gate is pending, got %d", len(sub.snapshot()))
	}
	// The gate passes on the due re-drive: the recovery path opens the
	// approval hold and emits exactly one notice bound to the head.
	d = gatePassToApproval(t, ctx, s, h, clk, pr, j.Issue.ID)
	want := approvalNoticeID(pr.Name, j.Issue.ID, d.Delivery.PR.Head)
	got := sub.snapshot()
	if len(got) != 1 {
		t.Fatalf("exactly one approval notice after the gate pass, got %d: %+v", len(got), got)
	}
	if got[0].RequestID != want {
		t.Fatalf("the notice carries the stable identifier %q: %+v", want, got[0])
	}
	if !strings.Contains(got[0].Text, d.Delivery.PR.Head) || !strings.Contains(got[0].Text, "等待批准") {
		t.Fatalf("the notice binds the candidate head: %q", got[0].Text)
	}
	// The confirmed receipt settles the identifier.
	d = waitForApprovalSettle(t, ctx, s, pr, j.Issue.ID, false)
	if d.Hold != "approval" {
		t.Fatalf("the candidate still rests in approval: %+v", d)
	}

	// A duplicate reconciliation pass of the settled record owes nothing.
	dueReconcile783(t, s, clk, 2)
	if len(sub.snapshot()) != 1 {
		t.Fatalf("a duplicate pass re-announces nothing, got %d", len(sub.snapshot()))
	}
}

func TestApprovalNotice783ReplaysSameIDAfterRestartAndUnconfirmedReceipts(t *testing.T) {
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
	want := approvalNoticeID(pr.Name, j.Issue.ID, d.Delivery.PR.Head)
	if got := sub.snapshot(); len(got) != 1 || got[0].RequestID != want {
		t.Fatalf("the unknown receipt still received the notice once: %+v", got)
	}
	d = waitForApprovalSettle(t, ctx, s, pr, j.Issue.ID, true)
	if d.ApprovalNotice != want {
		t.Fatalf("the unknown receipt keeps the same identifier armed: %+v", d)
	}
	es := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	deadline := time.Now().Add(3 * time.Second)
	for {
		es = deliveryAuditEvents(t, s, pr, j.Issue.ID)
		if e := findAudit(es, "notify/noted"); e != nil && strings.Contains(e.Text, "不重复") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the unknown receipt records its fail-safe audit: %+v", es)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A restarted Server over the same records replays the very same
	// identifier; the not_sent receipt keeps it owed with its own audit.
	s2 := restart(t, s, pr)
	s2.now = clk.Now
	sub2 := approvalSubscriber{status: p.ReceiptNotSent}
	sub2.register(s2)
	// Each reconciliation pass is an at-least-once replay attempt; the
	// pass scheduling may defer one, so drive until the replay lands.
	for n := 1; len(sub2.snapshot()) == 0 && n <= 4; n++ {
		dueReconcile783(t, s2, clk, n)
	}
	// A pass may reach the replay through both the lane head and the
	// receipt scan: every replay carries the very same stable id and the
	// channels dedupe on it.
	got := sub2.snapshot()
	if len(got) == 0 {
		t.Fatal("the restart never replayed the owed notice")
	}
	for _, c := range got {
		if c.RequestID != want {
			t.Fatalf("the restart replays the same stable id: %+v", got)
		}
	}
	waitForApprovalSettle(t, ctx, s2, pr, j.Issue.ID, true)
	notSent := false
	deadline = time.Now().Add(3 * time.Second)
	for {
		es = deliveryAuditEvents(t, s2, pr, j.Issue.ID)
		for _, e := range es {
			if e.To == "notify/noted" && strings.Contains(e.Text, "未送达") {
				notSent = true
			}
		}
		if notSent || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !notSent {
		t.Fatalf("the not_sent receipt records its replayable audit: %+v", es)
	}

	// The definite failure releases the channel's own claim on its side;
	// here the replay finally confirms and the identifier settles.
	sub2.setStatus(p.ReceiptConfirmed)
	for n := 5; n <= 8; n++ {
		if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.ApprovalNotice == "" {
			break
		}
		dueReconcile783(t, s2, clk, n)
		if got := sub2.snapshot(); len(got) > 1 && got[len(got)-1].RequestID != want {
			t.Fatalf("the replay carries the same stable id again: %+v", got)
		}
	}
	waitForApprovalSettle(t, ctx, s2, pr, j.Issue.ID, false)
}

func TestApprovalNotice783LegacyRecordOwesNothing(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	clk := armClock(s)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	sub := approvalSubscriber{status: p.ReceiptConfirmed}
	sub.register(s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	gatePassToApproval(t, ctx, s, h, clk, pr, j.Issue.ID)
	waitForApprovalSettle(t, ctx, s, pr, j.Issue.ID, false)
	if len(sub.snapshot()) != 1 {
		t.Fatalf("the live transition emits once: %+v", sub.snapshot())
	}

	// A legacy record resting in approval never carried the armed
	// identifier: an upgrade alone must not manufacture a notice.
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	d.ApprovalNotice = ""
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	dueReconcile783(t, s, clk, 1)
	if len(sub.snapshot()) != 1 {
		t.Fatalf("a legacy approval record never re-announces, got %d", len(sub.snapshot()))
	}
}

func TestApprovalNotice783FallbackOrdinaryEmitSettles(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	clk := armClock(s)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	// No OnApprovalNotice channel: only the ordinary route is registered,
	// so the notice falls back and nothing stays owed for later passes.
	ordinary := make(chan p.Comment, 4)
	s.OnIssueMessage(func(it p.Item, c p.Comment) {
		if c.Role == "server" && strings.Contains(c.Text, "等待批准合并") {
			ordinary <- c
		}
	})
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	gatePassToApproval(t, ctx, s, h, clk, pr, j.Issue.ID)
	select {
	case c := <-ordinary:
		if !strings.Contains(c.Text, "等待批准合并") {
			t.Fatalf("unexpected ordinary line: %q", c.Text)
		}
		d := waitForApprovalSettle(t, ctx, s, pr, j.Issue.ID, false)
		if d.Hold != "approval" {
			t.Fatalf("the fallback leaves the approval hold intact: %+v", d)
		}
	default:
		t.Fatal("the fallback ordinary emit never carried the approval line")
	}
	// The settled fallback owes nothing on the duplicate pass.
	dueReconcile783(t, s, clk, 2)
	if len(ordinary) != 0 {
		t.Fatalf("the fallback announces once: %+v", ordinary)
	}
}

// A receipt that does not name the owed identifier — missing fields, an
// empty identifier or an identifier belonging to another notice — carries
// no evidence about this notice: the settlement never treats it as
// confirmed, so the identifier stays armed and a later replay with real
// evidence settles it exactly once.
func TestApprovalNotice783DefectiveReceiptsNeverSettle(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	clk := armClock(s)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	// Channel one answers with a confirmed receipt naming another notice;
	// channel two answers with a zero receipt (no identifier, no status).
	mismatch := make(chan p.Comment, 8)
	zero := make(chan p.Comment, 8)
	s.OnApprovalNotice(func(it p.Item, c p.Comment) p.NoticeReceipt {
		mismatch <- c
		return p.NoticeReceipt{Notice: "approval:other", Status: p.ReceiptConfirmed}
	})
	s.OnApprovalNotice(func(it p.Item, c p.Comment) p.NoticeReceipt {
		zero <- c
		return p.NoticeReceipt{}
	})
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := gatePassToApproval(t, ctx, s, h, clk, pr, j.Issue.ID)
	want := approvalNoticeID(pr.Name, j.Issue.ID, d.Delivery.PR.Head)
	if len(mismatch) != 1 || len(zero) != 1 {
		t.Fatalf("both channels received the notice once: %+v / %+v", mismatch, zero)
	}
	// Neither defective receipt settles: the identifier stays armed for
	// the replay, which carries the very same stable id.
	d = waitForApprovalSettle(t, ctx, s, pr, j.Issue.ID, true)
	if d.ApprovalNotice != want {
		t.Fatalf("defective receipts keep the same identifier armed: %+v", d)
	}
	if d.Hold != "approval" {
		t.Fatalf("the candidate still rests in approval: %+v", d)
	}

	// The replay carries the same id; with genuine evidence from both
	// channels the identifier settles exactly once.
	s2 := restart(t, s, pr)
	s2.now = clk.Now
	sub := approvalSubscriber{status: p.ReceiptConfirmed}
	sub.register(s2)
	for n := 1; len(sub.snapshot()) == 0 && n <= 4; n++ {
		dueReconcile783(t, s2, clk, n)
	}
	if got := sub.snapshot(); len(got) == 0 || got[0].RequestID != want {
		t.Fatalf("the replay carries the stable id with genuine evidence: %+v", got)
	}
	d = waitForApprovalSettle(t, ctx, s2, pr, j.Issue.ID, false)
	if d.Hold != "approval" {
		t.Fatalf("the settled candidate still rests in approval: %+v", d)
	}
	for n := 1; n <= 2; n++ {
		dueReconcile783(t, s2, clk, n)
	}
	if len(sub.snapshot()) != 1 {
		t.Fatalf("the settled notice never re-announces, got %d", len(sub.snapshot()))
	}
}

// A stored identifier that does not strictly belong to the candidate head
// the record carries right now owns no notice: the reconciliation never
// replays it and never clears it — the recovery judges the candidate on
// its external facts, and a stale or foreign identifier is never reminded.
func TestApprovalNotice783ForeignIdentifierNeverReplays(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	clk := armClock(s)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	sub := approvalSubscriber{status: p.ReceiptConfirmed}
	sub.register(s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := gatePassToApproval(t, ctx, s, h, clk, pr, j.Issue.ID)
	waitForApprovalSettle(t, ctx, s, pr, j.Issue.ID, false)
	if len(sub.snapshot()) != 1 {
		t.Fatalf("the live transition emits once: %+v", sub.snapshot())
	}
	// Overwrite the record with a foreign identifier — a stock value left
	// over from an earlier candidate head. Re-read first: the settlement
	// may have cleared the identifier after the earlier snapshot.
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	d.ApprovalNotice = approvalNoticeID(pr.Name, j.Issue.ID, "stalehead0000")
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 3; n++ {
		dueReconcile783(t, s, clk, n)
	}
	if len(sub.snapshot()) != 1 {
		t.Fatalf("a foreign identifier never replays a notice, got %d", len(sub.snapshot()))
	}
	cur := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if cur.ApprovalNotice != d.ApprovalNotice {
		t.Fatalf("the foreign identifier is left untouched: %+v", cur)
	}
	if cur.Hold != "approval" {
		t.Fatalf("the candidate still rests in approval: %+v", cur)
	}
}

// Each receipt phase of the same notice keeps its own audit record: the
// emission, the unconfirmed settlement and the later confirmed settlement
// carry distinct event identities, so the history shows every phase — the
// same notice id never folds them into one record.
func TestApprovalNotice783AuditPhasesStayDistinct(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	clk := armClock(s)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	sub := approvalSubscriber{status: p.ReceiptNotSent}
	sub.register(s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := gatePassToApproval(t, ctx, s, h, clk, pr, j.Issue.ID)
	want := approvalNoticeID(pr.Name, j.Issue.ID, d.Delivery.PR.Head)
	waitForApprovalSettle(t, ctx, s, pr, j.Issue.ID, true)

	// The not_sent phase recorded the emission and its not-delivered fact.
	var emitID, notSentID string
	deadline := time.Now().Add(3 * time.Second)
	for {
		es := deliveryAuditEvents(t, s, pr, j.Issue.ID)
		if e := findAudit(es, "notify/attempt"); e != nil && strings.Contains(e.Text, want) {
			emitID = e.ID
		}
		if e := findAudit(es, "notify/noted"); e != nil && strings.Contains(e.Text, "未送达") {
			notSentID = e.ID
		}
		if emitID != "" && notSentID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the emission and the not-sent phase both have records: %+v", es)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if emitID == notSentID {
		t.Fatalf("the emission and the settlement keep distinct event ids: %q", emitID)
	}

	// The confirmed phase records its own distinct fact beside them.
	s2 := restart(t, s, pr)
	s2.now = clk.Now
	sub2 := approvalSubscriber{status: p.ReceiptConfirmed}
	sub2.register(s2)
	for n := 1; len(sub2.snapshot()) == 0 && n <= 4; n++ {
		dueReconcile783(t, s2, clk, n)
	}
	waitForApprovalSettle(t, ctx, s2, pr, j.Issue.ID, false)
	var confirmedID string
	var es []p.Event
	deadline = time.Now().Add(3 * time.Second)
	for {
		es = deliveryAuditEvents(t, s2, pr, j.Issue.ID)
		for _, e := range es {
			if e.To == "notify/noted" && strings.Contains(e.Text, "回执确认") {
				confirmedID = e.ID
			}
		}
		if confirmedID != "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if confirmedID == "" {
		t.Fatalf("the confirmed phase records its own fact: %+v", es)
	}
	if confirmedID == emitID || confirmedID == notSentID {
		t.Fatalf("each phase keeps its own event id: emit=%q notSent=%q confirmed=%q", emitID, notSentID, confirmedID)
	}
}
