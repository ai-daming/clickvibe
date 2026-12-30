package server

// The terminal-residue convergence of #1106. A decision that reached
// Hold "closed" with no pending receipt proved its merge, its issue
// closure and the read-back at the afterMerge transition itself, and that
// transition hands the approval receipt off under its stable identifier
// and saves the record already converged — so the live approve, lane,
// queue and resume paths deliver the actual merge receipt exactly once.
// A record persisted in the terminal shape that still carries an approval
// identifier or an unsettled approval notice is pre-#1106 residue: it
// converges silently with zero receipt emits on the first scan, every
// later pass and every restart, and without any remote read. The
// FinishNotice completion replay (#624) keeps its own semantics,
// independent of the residue, and the approval-hold replay (#783) is
// untouched.

import (
	"context"
	"strings"
	"sync/atomic"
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

// assertTerminalSilence runs duplicate passes and a restart over the record
// and requires the scan to stay fully silent: no emits, no remote reads.
func assertTerminalSilence(t *testing.T, ctx context.Context, s *Server, pr p.Project, id string, ch chan p.Comment, h *silentHost) {
	t.Helper()
	silence := func(t *testing.T, s *Server) {
		t.Helper()
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		if rest := drainCommentChannel(ch); len(rest) != 0 {
			t.Fatalf("the converged terminal never emits again: %+v", rest)
		}
		if h != nil && (h.gets != 0 || h.lookups != 0) {
			t.Fatalf("the converged terminal never reads the remote: gets=%d lookups=%d", h.gets, h.lookups)
		}
	}
	silence(t, s)
	silence(t, s)
	s2 := restart(t, s, pr)
	ch2 := collectServerComments(s2, pr, id)
	if _, err := s2.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if rest := drainCommentChannel(ch2); len(rest) != 0 {
		t.Fatalf("a restart stays silent on the converged record: %+v", rest)
	}
	if h != nil && (h.gets != 0 || h.lookups != 0) {
		t.Fatalf("a restart never reads the converged record's remote: gets=%d lookups=%d", h.gets, h.lookups)
	}
}

// A record persisted in the terminal shape with a residual approval_notice
// and approval receipt — the exact shape observed in production before
// #1106 — converges silently: the first scan emits nothing, touches no
// remote read, settles the residue onto the record, and every duplicate
// pass and restart stays fully silent. Zero receipt emits from a persisted
// closed record with nothing pending and no owed notice is the acceptance.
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
	// The first scan against the persisted residue: zero receipt emits.
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if got := drainCommentChannel(ch); len(got) != 0 {
		t.Fatalf("the first scan emits nothing for the persisted residue: %+v", got)
	}
	if h.gets != 0 || h.lookups != 0 {
		t.Fatalf("the settled terminal never reads the remote: gets=%d lookups=%d", h.gets, h.lookups)
	}
	d = waitForTerminalResidueSettled(t, ctx, pr, "opaque")
	if d.Hold != "closed" {
		t.Fatalf("the record stays terminal: %+v", d)
	}
	assertTerminalSilence(t, ctx, s, pr, "opaque", ch, h)
}

// A crash window between the afterMerge terminal save and the receipt
// emission leaves the identifier armed beside the durable TerminalReceipt
// marker: the first scan announces the owed receipt exactly once under its
// stable identifier, converges the record, and every later pass and restart
// stays silent — the legitimate recovering receipt is preserved, and it is
// never doubled.
func TestCrashWindowReceipt1106EmitsOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &silentHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Hold: "closed", Detail: "已完成。已合并到 " + pr.Base,
		Delivery: &delivery{Issue: "opaque", Summary: "已完成。已合并到 " + pr.Base,
			PR: p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}}}
	d.Delivery.ApprovalMessage = "req-approval"
	d.Delivery.TerminalReceipt = true
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	ch := collectServerComments(s, pr, "opaque")
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	got := drainCommentChannel(ch)
	if len(got) != 1 || got[0].ID != "req-approval" {
		t.Fatalf("exactly one owed approval receipt under its stable id: %+v", got)
	}
	if !strings.Contains(got[0].Text, "已完成") {
		t.Fatalf("the receipt names the merged terminal fact: %q", got[0].Text)
	}
	if h.gets != 0 || h.lookups != 0 {
		t.Fatalf("the settled terminal never reads the remote: gets=%d lookups=%d", h.gets, h.lookups)
	}
	d = waitForTerminalResidueSettled(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Delivery.TerminalReceipt {
		t.Fatalf("the record stays terminal and converged: %+v", d)
	}
	assertTerminalSilence(t, ctx, s, pr, "opaque", ch, h)
}

// The end-to-end flow: an approval notice that never settled (its channel
// receipt stayed unknown) when the human approves, merges and closes. The
// afterMerge transition itself hands the approval receipt off — exactly
// once, under the human's stable identifier — together with the completion
// notice, and saves the record already converged. The first scan and a
// restart replay nothing: the merge receipt is emitted at the transition,
// never duplicated by a later pass.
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
	ch := collectServerComments(s, pr, j.Issue.ID)
	// The human approves the candidate that still owes its approval notice:
	// the receipt is handed off inside the afterMerge transition itself.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head, RequestID: "human-req-1"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the approval merges and closes: %+v", f)
	}
	// The transition delivered the actual merge receipt exactly once,
	// alongside the completion notice — no scan needed, no duplicate.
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
		t.Fatalf("exactly one merge receipt and one completion notice at the transition: %+v", got)
	}
	// The record was saved already converged: no residue survives the
	// terminal save, so no pass or restart can find a receipt to replay.
	d = waitForTerminalResidueSettled(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" {
		t.Fatalf("the record stays terminal: %+v", d)
	}
	assertTerminalSilence(t, ctx, s, pr, j.Issue.ID, ch, nil)
}

// A record that rests in approval still owing its approval receipt — the
// crash window between the approve save and the land that drives afterMerge
// — while the candidate has meanwhile been merged and the issue closed
// externally recovers through the recovery chain into afterMerge. The
// transition itself hands the receipt off and emits it exactly once under
// its stable identifier; the recovery's own completion must never announce
// it a second time. The closed convergence, the marker and the direct
// approve flow keep their own tests above and in the delivery tests.
func TestRecoveryCloseReceipt1106EmitsExactlyOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &silentHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	// The external truth: the candidate was merged and the issue closed
	// after the approve save but before the transition could run.
	f.mu.Lock()
	f.pr = p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
	f.issues = []p.Issue{{ID: "opaque", Title: "work", Body: "goal", Closed: true}}
	f.mu.Unlock()
	d := decision{Hold: "approval", Detail: "已批准，等待合入",
		Delivery: &delivery{Issue: "opaque", Authorized: true, Summary: "已完成。已合并到 " + pr.Base,
			PR: p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	d.Delivery.ApprovalMessage = "req-crash-approval"
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	ch := collectServerComments(s, pr, "opaque")
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	got := drainCommentChannel(ch)
	var receipts, finishes int
	finishID := hash(pr.Name + "/" + "opaque", "finish")
	for _, c := range got {
		id := c.ID
		if id == "" {
			id = c.RequestID
		}
		switch id {
		case "req-crash-approval":
			receipts++
		case finishID:
			finishes++
		default:
			t.Fatalf("an unexpected server comment: %+v", c)
		}
	}
	if receipts != 1 || finishes != 1 {
		t.Fatalf("the recovering transition emits the receipt exactly once beside one completion notice: %+v", got)
	}
	if !strings.Contains(got[0].Text, "已完成") {
		t.Fatalf("the receipt names the merged terminal fact: %q", got[0].Text)
	}
	d = waitForTerminalResidueSettled(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Delivery.TerminalReceipt {
		t.Fatalf("the record settles terminal and converged: %+v", d)
	}
	// The recovery reads above were the transition's own; only the passes
	// after convergence must stay silent.
	h.gets, h.lookups = 0, 0
	assertTerminalSilence(t, ctx, s, pr, "opaque", ch, h)
}

// A closed legacy record whose only residue is the approval message — its
// approval notice and completion notice already settled, nothing pending,
// no TerminalReceipt marker — converges silently on the first scan: zero
// emits, zero remote reads, the residue settles onto the record, and every
// later pass and restart stays fully silent.
func TestClosedApprovalMessageOnlyResidue1106Converges(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &silentHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Hold: "closed", Detail: "已完成。已合并到 " + pr.Base,
		Delivery: &delivery{Issue: "opaque", Summary: "已完成。已合并到 " + pr.Base,
			PR: p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}}}
	d.Delivery.ApprovalMessage = "req-legacy"
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	ch := collectServerComments(s, pr, "opaque")
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if got := drainCommentChannel(ch); len(got) != 0 {
		t.Fatalf("the message-only residue emits nothing: %+v", got)
	}
	if h.gets != 0 || h.lookups != 0 {
		t.Fatalf("the message-only residue never reads the remote: gets=%d lookups=%d", h.gets, h.lookups)
	}
	d = waitForTerminalResidueSettled(t, ctx, pr, "opaque")
	if d.Hold != "closed" {
		t.Fatalf("the record stays terminal: %+v", d)
	}
	assertTerminalSilence(t, ctx, s, pr, "opaque", ch, h)
}

// A terminal record that carries the #1106 TerminalReceipt marker with an
// empty message — the marker armed but the identifier never persisted —
// converges on the first scan instead of staying armed forever: zero
// emits, zero remote reads, the marker clears, and the record is settled
// for good.
func TestTerminalMarkerAlone1106Converges(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &silentHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Hold: "closed", Detail: "已完成。已合并到 " + pr.Base,
		Delivery: &delivery{Issue: "opaque", Summary: "已完成。已合并到 " + pr.Base,
			PR: p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}}}
	d.Delivery.TerminalReceipt = true
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	ch := collectServerComments(s, pr, "opaque")
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if got := drainCommentChannel(ch); len(got) != 0 {
		t.Fatalf("the marker alone emits nothing: %+v", got)
	}
	if h.gets != 0 || h.lookups != 0 {
		t.Fatalf("the marker alone never reads the remote: gets=%d lookups=%d", h.gets, h.lookups)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		d = readDecisionOr(t, ctx, pr, "opaque")
		if !d.Delivery.TerminalReceipt {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the unarmed marker never converged: %+v", d.Delivery)
		}
		time.Sleep(5 * time.Millisecond)
	}
	assertTerminalSilence(t, ctx, s, pr, "opaque", ch, h)
}
// The #624 completion replay keeps its own semantics, independent of the
// #1106 residue: a terminal record that still owes its finish notice — and
// carries no approval residue — replays the notice on the first scan under
// its stable identifier, emits no receipt, and stays silent afterwards.
func TestFinishNotice1106ReplayStaysIndependent(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &silentHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Hold: "closed", Detail: "已完成。已合并到 " + pr.Base, FinishNotice: hash(pr.Name+"/opaque", "finish"),
		Delivery: &delivery{Issue: "opaque", Summary: "已完成。已合并到 " + pr.Base,
			PR: p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	ch := collectServerComments(s, pr, "opaque")
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	got := drainCommentChannel(ch)
	finishID := hash(pr.Name + "/opaque", "finish")
	if len(got) != 1 || got[0].ID != "" || got[0].RequestID != finishID {
		t.Fatalf("exactly the owed completion notice replays, no receipt: %+v", got)
	}
	if h.gets != 0 || h.lookups != 0 {
		t.Fatalf("the settled terminal never reads the remote: gets=%d lookups=%d", h.gets, h.lookups)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		d = readDecisionOr(t, ctx, pr, "opaque")
		if d.FinishNotice == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the completion notice never settled: %+v", d.FinishNotice)
		}
		time.Sleep(5 * time.Millisecond)
	}
	assertTerminalSilence(t, ctx, s, pr, "opaque", ch, h)
}

// An approval that went out with an empty RequestID arms the #783 notice
// but leaves no receipt identifier behind. The afterMerge terminal save
// clears the obsolete notice atomically with the transition — no scan, no
// restart and no lane predicate ever finds a settled terminal record that
// still owes an approval reminder, and the #624 completion notice beside it
// keeps its own semantics.
func TestEmptyRequestIDApprove1106ClearsNoticeAtTerminal(t *testing.T) {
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
	if d.ApprovalNotice == "" {
		t.Fatalf("the unknown receipt keeps the identifier armed: %+v", d)
	}
	ch := collectServerComments(s, pr, j.Issue.ID)
	// The human approves with no RequestID: no receipt identifier exists,
	// yet the approval notice must still converge at the terminal save.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the approval merges and closes: %+v", f)
	}
	got := drainCommentChannel(ch)
	var finishes int
	finishID := hash(pr.Name + "/" + j.Issue.ID, "finish")
	for _, c := range got {
		if c.ID == "" && c.RequestID == finishID {
			finishes++
			continue
		}
		if c.ID != "" {
			t.Fatalf("no receipt identifier exists for an empty RequestID: %+v", c)
		}
	}
	if finishes != 1 {
		t.Fatalf("exactly one completion notice at the transition: %+v", got)
	}
	d = waitForTerminalResidueSettled(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Delivery.TerminalReceipt {
		t.Fatalf("the record settles terminal and converged: %+v", d)
	}
	assertTerminalSilence(t, ctx, s, pr, j.Issue.ID, ch, nil)
}

// A blocked deferred sink holds the receipt owed: the identifier and the
// TerminalReceipt marker persist while the connector callback is still in
// flight, duplicate passes enqueue nothing a second time, and a restart
// over the still-armed record replays the very same identifier exactly
// once. Once the callbacks return, the record converges and stays silent.
func TestTerminalReceipt1106HoldsAcrossBlockedDeferredSink(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &silentHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Hold: "closed", Detail: "已完成。已合并到 " + pr.Base,
		Delivery: &delivery{Issue: "opaque", Summary: "已完成。已合并到 " + pr.Base,
			PR: p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}}}
	d.Delivery.ApprovalMessage = "req-approval"
	d.Delivery.TerminalReceipt = true
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var enqueues atomic.Int32
	s.OnIssueMessageDeferred(func(it p.Item, c p.Comment) {
		if c.ID != "req-approval" {
			return
		}
		enqueues.Add(1)
		<-release
	})
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for enqueues.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the blocked deferred sink never received the receipt")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Delivery.ApprovalMessage != "req-approval" || !d.Delivery.TerminalReceipt {
		t.Fatalf("the receipt stays owed while the deferred callback is in flight: %+v", d.Delivery)
	}
	// Duplicate passes while the emission is pending: no second enqueue,
	// no second in-process callback, the record stays armed.
	for i := 0; i < 2; i++ {
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if enqueues.Load() != 1 {
		t.Fatalf("a pending emission is never enqueued twice: %d", enqueues.Load())
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Delivery.ApprovalMessage != "req-approval" || !d.Delivery.TerminalReceipt {
		t.Fatalf("the receipt stays owed across the duplicate passes: %+v", d.Delivery)
	}
	// Restart over the still-armed record: the same stable identifier
	// replays exactly once to the new process's channels.
	s2 := restart(t, s, pr)
	release2 := make(chan struct{})
	var enqueues2 atomic.Int32
	s2.OnIssueMessageDeferred(func(it p.Item, c p.Comment) {
		if c.ID != "req-approval" {
			return
		}
		enqueues2.Add(1)
		<-release2
	})
	ch2 := collectServerComments(s2, pr, "opaque")
	if _, err := s2.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for enqueues2.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the restarted process never replayed the owed receipt")
		}
		time.Sleep(5 * time.Millisecond)
	}
	got := drainCommentChannel(ch2)
	if len(got) != 1 || got[0].ID != "req-approval" {
		t.Fatalf("the restart replays the owed receipt exactly once: %+v", got)
	}
	// The callbacks return: the record converges only now, once, and every
	// later pass and restart stays fully silent.
	close(release)
	close(release2)
	d = waitForTerminalResidueSettled(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Delivery.TerminalReceipt {
		t.Fatalf("the record settles terminal and converged after the callbacks: %+v", d)
	}
	assertTerminalSilence(t, ctx, s2, pr, "opaque", ch2, h)
}

// A pure legacy cleanup is a revision-only change: it settles the residue
// onto the record with zero progress posts, zero decision events and zero
// server comments — no channel or connector callback of any kind fires.
func TestClosedResidue1106CleanupStaysSilent(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &silentHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Hold: "closed", Detail: "已完成。已合并到 " + pr.Base,
		Delivery: &delivery{Issue: "opaque", Summary: "已完成。已合并到 " + pr.Base,
			PR: p.PR{ID: "pr1", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}}}
	d.Delivery.ApprovalMessage = "req-legacy"
	d.ApprovalNotice = approvalNoticeID(pr.Name, "opaque", seed.head)
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	var progress, events atomic.Int32
	s.OnProgress(func(string, string, p.ProgressSummary, bool) { progress.Add(1) })
	s.OnDecisionEvent(func(string, string) { events.Add(1) })
	ch := collectServerComments(s, pr, "opaque")
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if got := drainCommentChannel(ch); len(got) != 0 {
		t.Fatalf("the pure cleanup emits no comment: %+v", got)
	}
	d = waitForTerminalResidueSettled(t, ctx, pr, "opaque")
	if d.Hold != "closed" {
		t.Fatalf("the record stays terminal: %+v", d)
	}
	// Give any wrongly woken asynchronous sink a bounded window to surface.
	time.Sleep(100 * time.Millisecond)
	if progress.Load() != 0 || events.Load() != 0 {
		t.Fatalf("the pure legacy cleanup wakes no progress or decision sink: progress=%d events=%d", progress.Load(), events.Load())
	}
	assertTerminalSilence(t, ctx, s, pr, "opaque", ch, h)
}
