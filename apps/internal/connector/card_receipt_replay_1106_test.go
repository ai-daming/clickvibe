package connector

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// #1106: a terminal approval receipt (Comment.Role "server" with a non-empty
// ID, the persisted receipt of one clicked card) must be idempotent on the
// Feishu side: a replay — the same receipt redelivered after the Server's
// own reconciliation, a connector restart, or an unknown patch outcome —
// never patches the card again, never falls back to a second topic notice,
// and still leaves a bounded redacted audit trail of the failure, the
// fallback and every suppression.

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

func claimStatus1106(t *testing.T, h *feishuHub, key string) (string, bool) {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	rec, ok := h.eng.st.st.Events[fsDedupOut+key]
	return rec.Status, ok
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

// The same terminal receipt delivered twice patches the card exactly once;
// the replay is suppressed by the durable claim, which settles as done.
func TestCardTerminalReceiptReplay1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, _ := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	seedReceiptClick(t, h, "om_card1106")

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	fake.waitPatch(t, "om_card1106")
	// The claim's mere existence is the durable suppression marker; the
	// confirmed outcome adds no second write on the hot path.
	if st, ok := claimStatus1106(t, h, "cardpatch/finish-om_card1106"); !ok || st != "" {
		t.Fatalf("patch claim after confirmed patch: ok=%v status=%q", ok, st)
	}

	// A replay of the same receipt — same c.ID — must stay fully silent.
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "in-process replay")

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
	seedReceiptClick(t, h, "om_card1106")
	fake.setPatchFailID("om_card1106", true)
	fake.patchStatus = 400 // a definite rejection, not an unknown outcome

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches // the failed PATCH attempt
	if n := len(fake.replies); n != 1 {
		t.Fatalf("fallback notices after definite patch failure: %d, want 1", n)
	}
	<-fake.replies // drain the delivered notice before later assertions
	if st, ok := claimStatus1106(t, h, "cardres/finish-om_card1106"); !ok || st != "" {
		t.Fatalf("fallback claim after confirmed notice: ok=%v status=%q", ok, st)
	}

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "replay after delivered fallback")
	fake2 := newCardFake()
	h2, _ := newCardHub(t, fake2, dir)
	h2.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake2, "post-restart replay after delivered fallback")

	if !auditHas1106(t, desk, auditEntryCardPatch, auditFailed, "http 400") {
		t.Fatalf("audit must record the bounded patch failure")
	}
	if !auditHas1106(t, desk, auditEntryCardNotice, auditSent, "fallback for card patch failed") {
		t.Fatalf("audit must record the fallback notice")
	}
	if !auditHas1106(t, desk, auditEntryCardPatch, auditDedup, "card_patch_already_attempted") {
		t.Fatalf("audit must record the patch replay suppression")
	}
	// The replay is suppressed at the patch claim, so no fallback dedup
	// fact is owed: the suppression trail is exactly one bounded record.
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
// falls back exactly once and settles both claims as unknown: a replay
// after the Feishu uuid window has expired never re-sends the notice.
func TestCardPatchUnknownOutcomeFallbackOnce1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
	seedReceiptClick(t, h, "om_card1106")
	fake.setPatchFailID("om_card1106", true)
	fake.patchStatus = 503 // the outcome is unknown

	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches
	if n := len(fake.replies); n != 1 {
		t.Fatalf("fallback notices after unknown patch: %d, want 1", n)
	}
	<-fake.replies // drain the delivered notice before later assertions
	// Both claims stay after the delivered fallback: the result reached the
	// topic even though the patch stayed unconfirmed, and a replay must
	// never resend either leg.
	for _, key := range []string{"cardpatch/finish-om_card1106", "cardres/finish-om_card1106"} {
		if _, ok := claimStatus1106(t, h, key); !ok {
			t.Fatalf("claim %q must stay after delivered fallback", key)
		}
	}
	if !auditHas1106(t, desk, auditEntryCardPatch, auditUnconfirmed, "http 503") {
		t.Fatalf("audit must record the unconfirmed patch outcome")
	}
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	assertNoMoreFeishuWrites(t, fake, "replay after unknown outcome")
}

// When both the patch and the fallback notice definitely never reached the
// provider, the claims are released so a later replay of the same receipt
// may retry the still-missing result.
func TestCardPatchAndNoticeDefiniteFailureRetry1106(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, _ := newCardHub(t, fake, dir)
	bindConv(t, h, "oc_g", "om_root", "ou_a", "1106", false)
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
	for _, key := range []string{"cardpatch/finish-om_card1106", "cardres/finish-om_card1106"} {
		if _, ok := claimStatus1106(t, h, key); ok {
			t.Fatalf("claim %q must be released after total definite failure", key)
		}
	}

	// The replay retries both legs: one more PATCH and one more notice.
	h.notifyIssue(receipt1106Done(), receipt1106Comment())
	<-fake.patches
	if n := sentCount1106(fake); n != 2 {
		t.Fatalf("fallback attempts after retry: %d, want 2", n)
	}
}
