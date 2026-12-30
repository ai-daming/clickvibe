package connector

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// #1106: the closed-and-merged Server approval receipt must be idempotent on
// the Feishu side: one durable attempt claim spans the in-place patch and its
// fallback topic notice, so a replay — the same receipt redelivered after the
// Server's own reconciliation, a connector restart, or a replay past the
// Feishu uuid dedup window — neither patches the card again nor sends a
// second fallback notice. Only this terminal path is claimed; ordinary card
// callbacks and other deferred outcomes keep their best-effort semantics.

func receipt1106Done() protocol.Item {
	return protocol.Item{
		Project: "demo",
		Issue:   protocol.Issue{ID: "1106", Closed: true},
		Status:  "closed",
		PR:      protocol.PR{Head: "h1106", Merged: true, URL: "https://example.test/pull/1106"},
	}
}

func seedReceiptClick(t *testing.T, h *feishuHub, id string) {
	t.Helper()
	h.eng.mu.Lock()
	h.eng.st.st.Events[fsDedupMid+id] = eventRecord{At: time.Now()}
	if err := h.eng.st.save(); err != nil {
		t.Fatalf("seed click event: %v", err)
	}
	h.eng.mu.Unlock()
}

func receipt1106Comment() protocol.Comment {
	return protocol.Comment{Role: "server", ID: "om_card1106", Text: "已完成", At: time.Now()}
}

func assertNoMoreFeishuWrites(t *testing.T, f *cardFake, what string) {
	t.Helper()
	select {
	case p := <-f.patches:
		t.Fatalf("%s patched again: %s", what, clipRunes(p.cardRaw, 80))
	default:
	}
	select {
	case r := <-f.replies:
		t.Fatalf("%s sent a second notice: %s", what, clipRunes(r, 80))
	default:
	}
}

func sentCount1106(f *cardFake) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent
}

func claimStatus1106(t *testing.T, h *feishuHub, msgID string) (string, bool) {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	rec, ok := h.eng.st.st.Events[fsDedupMid+msgID]
	return rec.Status, ok && rec.Terminal
}

func auditHas1106(t *testing.T, desk *mockDesk, entry, outcome, reason string) bool {
	t.Helper()
	desk.mu.Lock()
	defer desk.mu.Unlock()
	for _, e := range desk.audits {
		if e.Audit == nil || e.Audit.Entry != entry || e.Audit.Outcome != outcome {
			continue
		}
		if reason == "" || strings.Contains(e.Audit.Reason, reason) || strings.Contains(e.Audit.Effect, reason) {
			return true
		}
	}
	return false
}

func auditFact1106(t *testing.T, desk *mockDesk, entry, outcome string) *protocol.Audit {
	t.Helper()
	desk.mu.Lock()
	defer desk.mu.Unlock()
	for i := range desk.audits {
		e := desk.audits[i]
		if e.Audit != nil && e.Audit.Entry == entry && e.Audit.Outcome == outcome {
			return e.Audit
		}
	}
	return nil
}

// The same terminal receipt delivered twice patches the card exactly once;
// the replay is suppressed by the single durable claim.
func TestCardTerminalReceiptReplay1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	fake.waitPatch(t, "om_card1106")
	if st, ok := claimStatus1106(t, h, "om_card1106"); !ok || st != "" {
		t.Fatalf("terminal receipt claim after confirmed patch: ok=%v status=%q", ok, st)
	}

	// A replay of the same receipt — same c.ID — must stay fully silent.
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "in-process replay")
	if !auditHas1106(t, desk, auditEntryCardPatch, auditDedup, "terminal_receipt_already_attempted") {
		t.Fatalf("replay suppression must be audited")
	}

	// A restarted connector reads the same durable claim: the replay of the
	// same receipt after a restart stays silent too.
	fake2 := newCardFake()
	h2, _ := newCardHub(t, fake2, dir)
	h2.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake2, "post-restart replay")
}

// A definite patchCard failure falls back to exactly one topic notice; a
// replay of the same receipt neither patches nor notices again, and the
// audit trail keeps the bounded redacted failure, the fallback and the
// suppression reasons.
func TestCardPatchFailureFallbackDedup1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	fake.setPatchFailID("om_card1106", true)
	fake.patchStatus = 400 // a definite rejection, not an unknown outcome

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches // the failed PATCH attempt
	if n := len(fake.replies); n != 1 {
		t.Fatalf("fallback notices after definite patch failure: %d, want 1", n)
	}
	<-fake.replies // drain the delivered notice before later assertions
	if st, ok := claimStatus1106(t, h, "om_card1106"); !ok || st != "" {
		t.Fatalf("terminal receipt claim after delivered fallback: ok=%v status=%q", ok, st)
	}

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "replay after delivered fallback")
	fake2 := newCardFake()
	h2, _ := newCardHub(t, fake2, dir)
	h2.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake2, "post-restart replay after delivered fallback")

	patchFailed := auditFact1106(t, desk, auditEntryCardPatch, auditFailed)
	if patchFailed == nil || !strings.Contains(patchFailed.Reason, "http 400") {
		t.Fatalf("audit must record the bounded patch failure: %+v", patchFailed)
	}
	fallback := auditFact1106(t, desk, auditEntryCardNotice, auditSent)
	if fallback == nil || !strings.Contains(fallback.Effect, "fallback for card patch failed") {
		t.Fatalf("audit must record the fallback notice separately: %+v", fallback)
	}
	if !auditHas1106(t, desk, auditEntryCardPatch, auditDedup, "terminal_receipt_already_attempted") {
		t.Fatalf("audit must record the replay suppression")
	}
	// Bounded redaction: no audit reason ever carries the result text.
	desk.mu.Lock()
	for _, e := range desk.audits {
		if e.Audit != nil && strings.Contains(e.Audit.Reason, "已完成") {
			desk.mu.Unlock()
			t.Fatalf("audit reason leaked result text: %q", e.Audit.Reason)
		}
	}
	desk.mu.Unlock()
}

// An unknown patch outcome (the provider may have applied the patch) still
// falls back exactly once and keeps the single claim: a replay after the
// Feishu uuid window has expired never re-sends the notice or retries the
// patch.
func TestCardPatchUnknownOutcomeFallbackOnce1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	fake.setPatchFailID("om_card1106", true)
	fake.patchStatus = 503 // the outcome is unknown

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches
	if n := len(fake.replies); n != 1 {
		t.Fatalf("fallback notices after unknown patch: %d, want 1", n)
	}
	<-fake.replies // drain the delivered notice before later assertions
	if st, ok := claimStatus1106(t, h, "om_card1106"); !ok || st != "" {
		t.Fatalf("terminal receipt claim must stay after unknown patch: ok=%v status=%q", ok, st)
	}
	patchUnconfirmed := auditFact1106(t, desk, auditEntryCardPatch, auditUnconfirmed)
	if patchUnconfirmed == nil || !strings.Contains(patchUnconfirmed.Reason, "http 503") {
		t.Fatalf("audit must record the unconfirmed patch outcome: %+v", patchUnconfirmed)
	}
	fallback := auditFact1106(t, desk, auditEntryCardNotice, auditSent)
	if fallback == nil || !strings.Contains(fallback.Effect, "fallback for card patch unconfirmed") {
		t.Fatalf("audit must record the fallback outcome separately: %+v", fallback)
	}
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "replay after unknown patch")
}

// When both the patch and the fallback notice definitely never reached the
// provider, the claim is released so a later replay of the same receipt may
// retry both still-missing legs.
func TestCardPatchAndNoticeDefiniteFailureRetry1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, _ := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	fake.setPatchFailID("om_card1106", true)
	fake.patchStatus = 400 // patch: definite rejection
	fake.setFail(true)
	fake.failStatus = 400 // notice: definite rejection too

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches
	// The reply POST failed at the fixture, so count attempts via the fake's
	// delivered-message counter (every POST increments it, success or not).
	if n := sentCount1106(fake); n != 1 {
		t.Fatalf("fallback attempts: %d, want 1", n)
	}
	if _, ok := claimStatus1106(t, h, "om_card1106"); ok {
		t.Fatalf("terminal receipt claim must be released after total definite failure")
	}

	// The replay retries both legs: one more PATCH and one more notice.
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches
	if n := sentCount1106(fake); n != 2 {
		t.Fatalf("fallback attempts after retry: %d, want 2", n)
	}
}

// An unknown patch outcome must never be released/retried merely because the
// fallback notice was definitely rejected: the patch may have landed, so the
// claim stays and replays remain silent.
func TestCardUnknownPatchAndDefiniteNoticeFailureNeverRetries1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	fake.setPatchFailID("om_card1106", true)
	fake.patchStatus = 503 // patch outcome unknown
	fake.setFail(true)
	fake.failStatus = 400 // fallback notice definitely rejected

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches
	if n := sentCount1106(fake); n != 1 {
		t.Fatalf("fallback attempts: %d, want 1", n)
	}
	if st, ok := claimStatus1106(t, h, "om_card1106"); !ok || st != "" {
		t.Fatalf("claim must stay when the patch outcome is unknown: ok=%v status=%q", ok, st)
	}
	patchUnconfirmed := auditFact1106(t, desk, auditEntryCardPatch, auditUnconfirmed)
	if patchUnconfirmed == nil || !strings.Contains(patchUnconfirmed.Reason, "http 503") {
		t.Fatalf("audit must record the unconfirmed patch separately: %+v", patchUnconfirmed)
	}
	noticeFailed := auditFact1106(t, desk, auditEntryCardNotice, auditFailed)
	if noticeFailed == nil || !strings.Contains(noticeFailed.Reason, "http 400") {
		t.Fatalf("audit must record the definite notice failure separately: %+v", noticeFailed)
	}
	// The replay after the uuid window must not retry either leg.
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "replay after unknown patch and definite notice failure")
	if n := sentCount1106(fake); n != 1 {
		t.Fatalf("replay after unknown patch retried the notice: attempts=%d", n)
	}
	fake2 := newCardFake()
	h2, _ := newCardHub(t, fake2, dir)
	h2.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake2, "post-restart replay after unknown patch")
}

// A persistence failure while acquiring the terminal claim fails closed
// before any provider I/O, with bounded redacted phase/reason in the audit
// and log; once persistence recovers a replay acquires the claim and sends
// exactly once, and later replays/restarts stay silent.
func TestCardTerminalReceiptClaimPersistenceFailureRecovery1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")

	var logMu sync.Mutex
	var logs []string
	h.logf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	good := filepath.Join(dir, "connector-state.json")
	// A missing directory makes the claim's atomic commit fail while leaving
	// the good state file (and its seeded click receipt) intact.
	h.eng.mu.Lock()
	h.eng.st.path = filepath.Join(dir, "missing-card-secret", "connector-state.json")
	h.eng.mu.Unlock()

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "claim persistence failure must fail closed")
	if n := sentCount1106(fake); n != 0 {
		t.Fatalf("claim persistence failure performed provider POSTs: %d", n)
	}
	failed := auditFact1106(t, desk, auditEntryCardPatch, auditFailed)
	if failed == nil || failed.Reason == "" || !strings.Contains(failed.Effect, "phase=claim") {
		t.Fatalf("audit must carry bounded phase/reason for the failed claim: %+v", failed)
	}
	if strings.Contains(failed.Reason, "card-secret") {
		t.Fatalf("audit reason leaked the configured secret: %q", failed.Reason)
	}
	logMu.Lock()
	foundLog := false
	for _, line := range logs {
		if strings.Contains(line, "phase=claim") && strings.Contains(line, "reason=") {
			foundLog = true
			if strings.Contains(line, "card-secret") {
				logMu.Unlock()
				t.Fatalf("log leaked the configured secret: %q", line)
			}
			if len([]rune(line)) > 500 {
				logMu.Unlock()
				t.Fatalf("claim failure log is not bounded: %d runes", len([]rune(line)))
			}
		}
	}
	logMu.Unlock()
	if !foundLog {
		t.Fatalf("log must carry bounded phase/reason for the failed claim: %v", logs)
	}
	if _, ok := claimStatus1106(t, h, "om_card1106"); ok {
		t.Fatalf("failed claim must not remain in memory")
	}

	// Recovery: the same receipt replayed with a working store acquires the
	// claim and performs exactly one PATCH; replay and restart stay silent.
	h.eng.mu.Lock()
	h.eng.st.path = good
	h.eng.mu.Unlock()
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	fake.waitPatch(t, "om_card1106")
	if st, ok := claimStatus1106(t, h, "om_card1106"); !ok || st != "" {
		t.Fatalf("claim must persist after recovery: ok=%v status=%q", ok, st)
	}
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "replay after recovered claim")
	fake2 := newCardFake()
	h2, _ := newCardHub(t, fake2, dir)
	h2.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake2, "post-restart replay after recovered claim")
}

// The durable barrier is scoped to the actual closed+merged terminal receipt:
// an ordinary card update keeps its best-effort behavior even when the store
// cannot persist a claim, and a non-terminal deferred outcome is not claimed.
func TestCardUpdateScopeAndOrdinarySemantics1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, _ := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	good := filepath.Join(dir, "connector-state.json")
	h.eng.mu.Lock()
	h.eng.st.path = filepath.Join(dir, "missing", "connector-state.json")
	h.eng.mu.Unlock()
	// An ordinary callback display must still patch and report confirmed even
	// though a terminal receipt claim could not be persisted right now.
	outcome := h.updateCard(cardBind{Root: "om_root", Issue: "1106", Head: "h1106", Action: "approve"},
		"om_ordinary", "ev-ordinary", cardResult{title: "#1106 已受理", body: "正在处理", color: "blue"})
	if outcome != auditConfirmed {
		t.Fatalf("ordinary updateCard outcome = %q, want %q", outcome, auditConfirmed)
	}
	fake.waitPatch(t, "om_ordinary")
	if len(fake.patches) != 0 || len(fake.replies) != 0 {
		t.Fatalf("ordinary updateCard left unexpected provider traffic")
	}
	h.eng.mu.Lock()
	h.eng.st.path = good
	h.eng.mu.Unlock()

	// A deferred outcome that is not closed+merged stays on the ordinary
	// best-effort path and creates no terminal claim.
	partial := receipt1106Done()
	partial.Issue.Closed = false
	partial.Status = "closed"
	seedReceiptClick(t, h, "om_card1106")
	h.notifyIssue(partial, receipt1106Comment())
	fake.waitPatch(t, "om_card1106")
	h.notifyIssue(partial, receipt1106Comment())
	fake.waitPatch(t, "om_card1106")
	if _, ok := claimStatus1106(t, h, "om_card1106"); ok {
		t.Fatalf("non-terminal deferred outcome must not create a terminal claim")
	}
}

// The terminal marker shares the origin event record's exact lifetime: a
// replay long past the Feishu uuid window is silent while the aged origin
// remains routable, and once the origin evicts under the existing table
// pressure rule no replay routes at all — zero provider I/O either way.
func TestCardTerminalReceiptOriginLifetime1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	fake.waitPatch(t, "om_card1106")

	// Age the origin record past both the Feishu uuid window and the
	// event-keep window without evicting it: the route still exists and the
	// marker alone suppresses the replay.
	h.eng.mu.Lock()
	rec := h.eng.st.st.Events[fsDedupMid+"om_card1106"]
	rec.At = time.Now().Add(-30 * time.Hour)
	h.eng.st.st.Events[fsDedupMid+"om_card1106"] = rec
	h.eng.mu.Unlock()

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "aged replay with marker present")

	// Table pressure: a flood of fresh receipts forces the existing eviction
	// round past the table capacity, and the oldest record — the aged origin
	// — leaves the table first.
	h.eng.mu.Lock()
	for i := 0; i < 2*maxEventRecords; i++ {
		h.eng.st.st.Events[fmt.Sprintf("mid:pressure-%d", i)] = eventRecord{At: time.Now()}
	}
	h.eng.mu.Unlock()
	h.eng.st.evict()
	h.eng.mu.Lock()
	_, originGone := h.eng.st.st.Events[fsDedupMid+"om_card1106"]
	h.eng.mu.Unlock()
	if originGone {
		t.Fatalf("origin event should have been evicted under table pressure")
	}

	// With the origin gone, the routing gate itself stops the replay before
	// any provider I/O: no PATCH, no notice, and no terminal claim audit —
	// the untracked deferred receipt simply has no update target left.
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "replay after origin eviction")
	if n := sentCount1106(fake); n != 0 {
		t.Fatalf("provider POSTs after origin eviction: %d, want 0", n)
	}
	if auditFact1106(t, desk, auditEntryCardPatch, auditDedup) == nil ||
		auditFact1106(t, desk, auditEntryCardPatch, auditFailed) != nil {
		t.Fatalf("replay after eviction must neither re-attempt nor fail closed on the terminal path")
	}
	if !auditHas1106(t, desk, auditEntryCardPatch, auditDedup, "terminal_receipt_already_attempted") {
		t.Fatalf("aged replay before eviction must have been suppressed by the marker")
	}
}

// The fallback topic notice outcome must be as visible in the log as in the
// audit trail: one bounded, redacted line names the outcome class and cause.
func TestCardFallbackOutcomeLogged1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	fake.setPatchFailID("om_card1106", true)
	fake.patchStatus = 400 // definite rejection -> fallback notice fires

	var logMu sync.Mutex
	var logs []string
	h.logf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches
	<-fake.replies
	logMu.Lock()
	found := false
	for _, line := range logs {
		if strings.Contains(line, "card fallback notice: outcome=sent") {
			found = true
			if len([]rune(line)) > 500 {
				logMu.Unlock()
				t.Fatalf("fallback log is not bounded: %d runes", len([]rune(line)))
			}
			if strings.Contains(line, "已完成") || strings.Contains(line, "card-secret") {
				logMu.Unlock()
				t.Fatalf("fallback log leaked result text or secret: %q", line)
			}
		}
	}
	logMu.Unlock()
	if !found {
		t.Fatalf("log must record the fallback outcome: %v", logs)
	}
	if auditFact1106(t, desk, auditEntryCardNotice, auditSent) == nil {
		t.Fatalf("audit must still record the delivered fallback notice")
	}
}

// #1106 combined path: the immediate Feishu approve callback's readback can
// already observe the closed-and-merged terminal state that the deferred
// Server receipt will deliver later. Both legs must route through the same
// durable claim on the origin mid:<msgID> record and the same stable
// "finish-<msgID>" fallback identity, so exactly one patch and at most one
// fallback notice ever reach the card — whichever leg arrives first.

func approval1106Bind() cardBind {
	return cardBind{Project: "demo", Issue: "1106", Root: "om_root",
		Status: "approval", Head: "h1106", Action: "approve"}
}

func approval1106Item() protocol.Item {
	return protocol.Item{Project: "demo",
		Issue:  protocol.Issue{ID: "1106"},
		Status: "approval", PR: protocol.PR{Head: "h1106", Base: "b1106"}}
}

// runApprove1106 performs one synchronous approve callback whose readback
// observes the item the actHook installs after the successful Act — the
// same transition a real Server applies between approval and merge.
func runApprove1106(t *testing.T, h *feishuHub, desk *mockDesk, eventID, msgID string) {
	t.Helper()
	desk.actHook = func(a protocol.Action) {
		if a.Action == "approve" {
			// Runs inside Act with the desk mutex held: use the locked setter.
			desk.setItemLocked(a.Project, receipt1106Done())
		}
	}
	h.runCardAction(approval1106Bind(), "", eventID, msgID, "ou_app", "oc_g")
}

// Immediate callback first: the callback claims the terminal marker and
// patches; the later deferred Server receipt of the same closure is fully
// suppressed in-process and after a restart.
func TestApproveCallbackTerminalClaimSuppressesReceipt1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	desk.addItem("demo", approval1106Item())

	runApprove1106(t, h, desk, "ev-cb1", "om_card1106")
	fake.waitPatch(t, "om_card1106")
	if st, ok := claimStatus1106(t, h, "om_card1106"); !ok || st != "" {
		t.Fatalf("callback must hold the terminal claim after its patch: ok=%v status=%q", ok, st)
	}
	if n := len(fake.replies); n != 0 {
		t.Fatalf("confirmed patch must not fall back: %d notices", n)
	}

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "deferred receipt after callback claim")
	if !auditHas1106(t, desk, auditEntryCardPatch, auditDedup, "terminal_receipt_already_attempted") {
		t.Fatalf("deferred receipt replay must be audited as suppressed")
	}

	fake2 := newCardFake()
	h2, _ := newCardHub(t, fake2, dir)
	h2.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake2, "post-restart deferred receipt")
}

// Deferred Server receipt first: the receipt claims the marker and patches;
// the later immediate callback whose readback sees the same closure is
// suppressed by the claim — no second patch, no second fallback identity.
func TestReceiptTerminalClaimSuppressesApproveCallback1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	desk.addItem("demo", approval1106Item())

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	fake.waitPatch(t, "om_card1106")

	runApprove1106(t, h, desk, "ev-cb2", "om_card1106")
	assertNoMoreFeishuWrites(t, fake, "callback after receipt claim")
	if !auditHas1106(t, desk, auditEntryCardPatch, auditDedup, "terminal_receipt_already_attempted") {
		t.Fatalf("suppressed callback must be audited on the terminal path")
	}
}

// Definite patch failure on the immediate callback falls back exactly once
// with the stable finish-<msgID> identity; the later deferred receipt of the
// same closure is fully suppressed, and a restart replay stays silent too.
func TestApproveCallbackPatchFailureFallbackOnce1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	desk.addItem("demo", approval1106Item())
	fake.setPatchFailID("om_card1106", true)
	fake.patchStatus = 400 // definite rejection -> fallback notice fires

	runApprove1106(t, h, desk, "ev-cb3", "om_card1106")
	<-fake.patches
	if n := len(fake.replies); n != 1 {
		t.Fatalf("fallback notices after callback patch failure: %d, want 1", n)
	}
	<-fake.replies
	if st, ok := claimStatus1106(t, h, "om_card1106"); !ok || st != "" {
		t.Fatalf("terminal claim after delivered fallback: ok=%v status=%q", ok, st)
	}

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "deferred receipt after callback fallback")
	if n := sentCount1106(fake); n != 1 {
		t.Fatalf("provider POSTs across both legs: %d, want 1", n)
	}

	fake2 := newCardFake()
	h2, _ := newCardHub(t, fake2, dir)
	h2.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake2, "post-restart deferred receipt")
}

// A merged-but-not-yet-closed readback is not the terminal state: the
// callback keeps the ordinary best-effort updateCard semantics, creates no
// terminal claim, and the deferred terminal receipt still delivers its own
// patch through a fresh claim.
func TestApproveCallbackNonTerminalKeepsBestEffort1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	attnAutoBind(t, h, "om_root")
	seedReceiptClick(t, h, "om_card1106")
	desk.addItem("demo", approval1106Item())
	desk.actHook = func(a protocol.Action) {
		if a.Action == "approve" {
			merging := approval1106Item()
			merging.Status = "merging"
			merging.PR.Merged = true               // merged but not yet closed: non-terminal
			desk.setItemLocked(a.Project, merging) // runs inside Act, mutex held
		}
	}

	h.runCardAction(approval1106Bind(), "", "ev-cb4", "om_card1106", "ou_app", "oc_g")
	fake.waitPatch(t, "om_card1106")
	if _, ok := claimStatus1106(t, h, "om_card1106"); ok {
		t.Fatalf("non-terminal callback readback must not create a terminal claim")
	}

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	fake.waitPatch(t, "om_card1106")
	if st, ok := claimStatus1106(t, h, "om_card1106"); !ok || st != "" {
		t.Fatalf("deferred terminal receipt must claim on its own path: ok=%v status=%q", ok, st)
	}
}
