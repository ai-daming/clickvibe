package connector

// Regression coverage for #954's Web-side skip of a pending action card that
// lives on a reused topic binding: with Feishu continuation chat on, the
// reused binding legitimately hosts the issue's card (cardConvLocked and
// topicTargetLocked both accept it), so captureActionCard must fold it too —
// by the target issue's actual card ownership, never by binding shape alone.
// With the capability off the old non-reused-only rule stays in force, and
// when an original and a reused binding both claim the issue, the original
// binding wins deterministically.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A reused binding under continuation chat receives the issue's pending
// action card; the Web action must fold exactly that card, not skip it.
func TestWebFoldFoldsReusedBindingCard954(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	// Legacy reuse state: the topic owner is d1, the conversation was marked
	// reused, and under continuation chat it also associated d2, whose card
	// is pending here.
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", true)
	h.feishu.eng.mu.Lock()
	h.feishu.eng.cfg.FeishuDiscussion = true
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	conv.associateIssue("d2", "", time.Time{})
	h.feishu.eng.mu.Unlock()

	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d2"}, Status: "paused"})
	it, err := desk.Item(t.Context(), "demo", "d2")
	if err != nil {
		t.Fatalf("item d2: %v", err)
	}
	if _, err := h.feishu.sendActions(t.Context(), "om_root1", "key-reuse-a", it); err != nil {
		t.Fatalf("sendActions d2: %v", err)
	}
	msg := waitChan(t, fake.cards)

	h.feishu.eng.mu.Lock()
	slot, proven := conv.actionCardFor("d2")
	h.feishu.eng.mu.Unlock()
	if !proven || slot.ID != msg.msgID {
		t.Fatalf("d2 slot on reused binding: %+v ok=%v want %s", slot, proven, msg.msgID)
	}

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d2", "action": "resume", "request_id": "r-reuse-1"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != http.StatusOK {
		t.Fatalf("web resume d2: %d %s", res.StatusCode, raw)
	}
	if got := fake.waitPatch(t, msg.msgID); !strings.Contains(got, "恢复执行") {
		t.Fatalf("d2 fold card on reused binding: %s", got)
	}
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("receipt must land in the reused binding's own topic, got %s", root)
	}
	if got := waitChan(t, fake.replies); !strings.Contains(got, "已由 Web Console 处理") {
		t.Fatalf("receipt text: %s", got)
	}
	h.feishu.eng.mu.Lock()
	done := conv.ActionCards["d2"].ID == fsActionCardSentinel
	h.feishu.eng.mu.Unlock()
	if !done {
		t.Fatal("d2 slot on the reused binding must be consumed to the folded sentinel")
	}
}

// With continuation chat off, a reused binding keeps the legacy rule: no
// fold, no receipt, and the desk action itself still succeeds.
func TestWebFoldReusedBindingSkippedWhenDiscussionOff954(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", true)
	h.feishu.eng.mu.Lock()
	h.feishu.eng.cfg.FeishuDiscussion = true
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	conv.associateIssue("d2", "", time.Time{})
	h.feishu.eng.mu.Unlock()

	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d2"}, Status: "paused"})
	it, err := desk.Item(t.Context(), "demo", "d2")
	if err != nil {
		t.Fatalf("item d2: %v", err)
	}
	if _, err := h.feishu.sendActions(t.Context(), "om_root1", "key-reuse-off", it); err != nil {
		t.Fatalf("sendActions d2: %v", err)
	}
	msg := waitChan(t, fake.cards)

	// The capability turns off after the card was sent: the old rule stays
	// in force — no fold, no receipt.
	h.feishu.eng.mu.Lock()
	h.feishu.eng.cfg.FeishuDiscussion = false
	h.feishu.eng.mu.Unlock()

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d2", "action": "resume", "request_id": "r-reuse-off"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != http.StatusOK {
		t.Fatalf("web resume d2: %d %s", res.StatusCode, raw)
	}
	time.Sleep(150 * time.Millisecond)
	select {
	case p := <-fake.patches:
		t.Fatalf("reused binding must not fold with discussion off: %+v", p)
	default:
	}
	select {
	case r := <-fake.replies:
		t.Fatalf("reused binding must not receipt with discussion off: %+v", r)
	default:
	}
	h.feishu.eng.mu.Lock()
	slot, _ := conv.actionCardFor("d2")
	h.feishu.eng.mu.Unlock()
	if slot.ID != msg.msgID {
		t.Fatalf("d2 slot must stay untouched, got %+v", slot)
	}
}

// An original and a reused binding both carry proven pending cards for the
// same issue: the fold targets the original binding's card only — one patch,
// one receipt in the original topic, nothing sent to the reused topic.
func TestWebFoldPrefersOriginalOverReusedBinding954(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	h.feishu.eng.cfg.FeishuDiscussion = true
	reused := fsOwnedConv(h.feishu.eng, fsIdentity(fsChatGrp, "oc_g", "om_root2", "ou_a"), h.feishu.cfg.Project, "oc_g")
	reused.Root, reused.IssueID, reused.Reused = "om_root2", "d2", true
	reused.associateIssue("d1", "", time.Time{})
	h.feishu.eng.mu.Unlock()

	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"})
	it, err := desk.Item(t.Context(), "demo", "d1")
	if err != nil {
		t.Fatalf("item d1: %v", err)
	}
	if _, err := h.feishu.sendActions(t.Context(), "om_root1", "key-orig", it); err != nil {
		t.Fatalf("sendActions original: %v", err)
	}
	msgA := waitChan(t, fake.cards)
	if _, err := h.feishu.sendActions(t.Context(), "om_root2", "key-reuse", it); err != nil {
		t.Fatalf("sendActions reused: %v", err)
	}
	msgB := waitChan(t, fake.cards)
	if msgA.msgID == msgB.msgID {
		t.Fatalf("two bindings must hold distinct cards, both %s", msgA.msgID)
	}

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "resume", "request_id": "r-orig-pref"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != http.StatusOK {
		t.Fatalf("web resume d1: %d %s", res.StatusCode, raw)
	}
	if got := fake.waitPatch(t, msgA.msgID); !strings.Contains(got, "恢复执行") {
		t.Fatalf("original binding's card must fold: %s", got)
	}
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("receipt must go to the original topic only, got %s", root)
	}
	time.Sleep(150 * time.Millisecond)
	select {
	case p := <-fake.patches:
		t.Fatalf("reused binding's card must not be folded for the same issue: %+v", p)
	default:
	}
	select {
	case r := <-fake.replyRoots:
		t.Fatalf("no extra receipt may reach another conversation: %+v", r)
	default:
	}
}

// The same operation is replayed through the real Web entry after it already
// folded one binding: the delivered request id (persisted WebFoldedReqs)
// must stop the replay on every applicable binding — no second patch, no
// second receipt, and the other binding's pending card stays untouched.
func TestWebFoldReplayNeverDeliversOnOtherBinding954(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	h.feishu.eng.cfg.FeishuDiscussion = true
	reused := fsOwnedConv(h.feishu.eng, fsIdentity(fsChatGrp, "oc_g", "om_root2", "ou_a"), h.feishu.cfg.Project, "oc_g")
	reused.Root, reused.IssueID, reused.Reused = "om_root2", "d1", true
	h.feishu.eng.mu.Unlock()

	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"})
	it, err := desk.Item(t.Context(), "demo", "d1")
	if err != nil {
		t.Fatalf("item d1: %v", err)
	}
	if _, err := h.feishu.sendActions(t.Context(), "om_root1", "key-a", it); err != nil {
		t.Fatalf("sendActions original: %v", err)
	}
	msgA := waitChan(t, fake.cards)
	if _, err := h.feishu.sendActions(t.Context(), "om_root2", "key-b", it); err != nil {
		t.Fatalf("sendActions reused: %v", err)
	}
	msgB := waitChan(t, fake.cards)

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "resume", "request_id": "r-replay"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != http.StatusOK {
		t.Fatalf("web resume d1: %d %s", res.StatusCode, raw)
	}
	if got := fake.waitPatch(t, msgA.msgID); !strings.Contains(got, "恢复执行") {
		t.Fatalf("first delivery must fold the original binding's card: %s", got)
	}
	firstReceipt := waitChan(t, fake.replyRoots)
	if firstReceipt != "om_root1" {
		t.Fatalf("first receipt must go to the original topic, got %s", firstReceipt)
	}
	// Wait until the claim is durably marked before replaying, so this test
	// exercises the replay path, not the in-flight race (covered below).
	h.feishu.eng.mu.Lock()
	orig := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	marked := len(orig.WebFoldedReqs) == 1
	h.feishu.eng.mu.Unlock()
	if !marked {
		t.Fatal("first request must be marked on the delivered conversation")
	}

	// Idempotent replay of the same operation through the same Web entry.
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != http.StatusOK {
		t.Fatalf("replayed web resume d1: %d %s", res.StatusCode, raw)
	}
	time.Sleep(150 * time.Millisecond)
	select {
	case p := <-fake.patches:
		t.Fatalf("replay must not patch the other binding's card: msgB=%s %+v", msgB.msgID, p)
	default:
	}
	select {
	case r := <-fake.replyRoots:
		t.Fatalf("replay must not receipt a second topic: %+v", r)
	default:
	}
	h.feishu.eng.mu.Lock()
	slot, _ := h.eng.st.st.Convs[reused.ID].actionCardFor("d1")
	h.feishu.eng.mu.Unlock()
	if slot.ID != msgB.msgID {
		t.Fatalf("other binding's slot must stay pending, got %+v", slot)
	}
}

// Narrow race case: a stale ref captured before another delivery claimed the
// request reaches webActionFold after the claim. The lock-time claim must
// cover the whole applicable set, so the stale ref folds nothing and sends
// no receipt; a fresh request still folds the remaining card normally.
func TestWebFoldStaleRefCannotDeliverOnOtherBinding954(t *testing.T) {
	fake := newCardFake()
	h, desk, _ := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	h.feishu.eng.cfg.FeishuDiscussion = true
	reused := fsOwnedConv(h.feishu.eng, fsIdentity(fsChatGrp, "oc_g", "om_root2", "ou_a"), h.feishu.cfg.Project, "oc_g")
	reused.Root, reused.IssueID, reused.Reused = "om_root2", "d1", true
	h.feishu.eng.mu.Unlock()

	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"})
	it, err := desk.Item(t.Context(), "demo", "d1")
	if err != nil {
		t.Fatalf("item d1: %v", err)
	}
	if _, err := h.feishu.sendActions(t.Context(), "om_root1", "key-a", it); err != nil {
		t.Fatalf("sendActions original: %v", err)
	}
	msgA := waitChan(t, fake.cards)
	if _, err := h.feishu.sendActions(t.Context(), "om_root2", "key-b", it); err != nil {
		t.Fatalf("sendActions reused: %v", err)
	}
	msgB := waitChan(t, fake.cards)

	a := protocol.Action{Project: "demo", Issue: "d1", Action: "resume", RequestID: "r-race", Source: "web", Actor: "alice"}
	h.feishu.eng.mu.Lock()
	slotB, proven := reused.actionCardFor("d1")
	h.feishu.eng.mu.Unlock()
	if !proven || slotB.ID != msgB.msgID {
		t.Fatalf("reused binding slot: %+v ok=%v", slotB, proven)
	}
	// Simulate the concurrent trigger that captured the reused binding
	// before the original's fold claimed under the lock: a stale ref that
	// still points at the other binding's pending card.
	stale := &actionCardRef{convID: reused.ID, cardID: slotB.ID, key: slotB.Key, root: reused.Root, issue: "d1"}

	h.feishu.webActionFold(h.feishu.captureActionCard("demo", "d1", "r-race"), a)
	if got := fake.waitPatch(t, msgA.msgID); !strings.Contains(got, "恢复执行") {
		t.Fatalf("first delivery must fold the original binding's card: %s", got)
	}
	waitChan(t, fake.replyRoots)

	// The stale ref must not deliver: no second patch, no second receipt.
	h.feishu.webActionFold(stale, a)
	time.Sleep(150 * time.Millisecond)
	select {
	case p := <-fake.patches:
		t.Fatalf("stale ref must not fold the other binding's card: %+v", p)
	default:
	}
	select {
	case r := <-fake.replyRoots:
		t.Fatalf("stale ref must not receipt a second topic: %+v", r)
	default:
	}
	h.feishu.eng.mu.Lock()
	slotB2, _ := reused.actionCardFor("d1")
	h.feishu.eng.mu.Unlock()
	if slotB2.ID != msgB.msgID {
		t.Fatalf("other binding's slot must stay pending, got %+v", slotB2)
	}

	// A fresh request on the same issue still folds the remaining card.
	a2 := a
	a2.RequestID = "r-race-fresh"
	h.feishu.webActionFold(h.feishu.captureActionCard("demo", "d1", "r-race-fresh"), a2)
	if got := fake.waitPatch(t, msgB.msgID); !strings.Contains(got, "恢复执行") {
		t.Fatalf("fresh request must fold the reused binding's card: %s", got)
	}
	if root := waitChan(t, fake.replyRoots); root != "om_root2" {
		t.Fatalf("fresh receipt must go to the reused topic, got %s", root)
	}
}

// The delivered request id was recorded on the reused binding, while the
// original binding holds the issue's fresh pending card. The capture must
// consult the whole applicable set before selecting a candidate, so the
// request returns nil no matter which order the map yields the two
// conversations in — and a fresh request still selects the original card.
func TestWebFoldCaptureSilentWhenReusedRecordedRequest954(t *testing.T) {
	fake := newCardFake()
	h, desk, _ := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	h.feishu.eng.cfg.FeishuDiscussion = true
	reused := fsOwnedConv(h.feishu.eng, fsIdentity(fsChatGrp, "oc_g", "om_root2", "ou_a"), h.feishu.cfg.Project, "oc_g")
	reused.Root, reused.IssueID, reused.Reused = "om_root2", "d1", true
	h.feishu.eng.mu.Unlock()

	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"})
	it, err := desk.Item(t.Context(), "demo", "d1")
	if err != nil {
		t.Fatalf("item d1: %v", err)
	}
	if _, err := h.feishu.sendActions(t.Context(), "om_root1", "key-a", it); err != nil {
		t.Fatalf("sendActions original: %v", err)
	}
	msgA := waitChan(t, fake.cards)
	if _, err := h.feishu.sendActions(t.Context(), "om_root2", "key-b", it); err != nil {
		t.Fatalf("sendActions reused: %v", err)
	}
	msgB := waitChan(t, fake.cards)

	// The request was already delivered on the reused topic.
	h.feishu.eng.mu.Lock()
	reused.markWebFolded("r-order")
	h.feishu.eng.mu.Unlock()

	// The delivered set is checked before any candidate is picked, so the
	// answer must not depend on whether the map reaches the original
	// card-bearing session first or the recorded reused session first.
	for i := 0; i < 200; i++ {
		if ref := h.feishu.captureActionCard("demo", "d1", "r-order"); ref != nil {
			t.Fatalf("capture iteration %d: delivered request must stay silent, got ref %+v", i, ref)
		}
	}

	// The candidate priority rules are untouched: a fresh request still
	// selects the original binding's own card generation.
	ref := h.feishu.captureActionCard("demo", "d1", "r-order-fresh")
	if ref == nil || ref.convID == "" || ref.cardID != msgA.msgID || ref.root != "om_root1" || ref.issue != "d1" {
		t.Fatalf("fresh request must capture the original card: msgA=%s ref=%+v", msgA.msgID, ref)
	}
	_ = msgB
}
