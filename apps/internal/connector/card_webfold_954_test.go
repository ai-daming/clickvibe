package connector

// Regression coverage for #954's cross-issue card folding: a topic hosting
// two started issues keeps one pending action card per issue (the per-issue
// ActionCards map with provenance; the legacy ActionCardID field stays the
// primary issue's slot). A Web Console action on one issue folds exactly
// that issue's card in place; the other issue's card stays live and can
// still be handled afterwards. An old state file whose shared legacy slot
// cannot prove which issue its card belongs to degrades to the receipt-only
// path and never folds another issue's card.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Both pending cards actually sent into one multi-issue topic: acting on
// issue d1 from the Web folds d1's card and only d1's card; d2's card stays
// pending and a second Web action folds it in turn.
func TestWebFoldTargetsOwnerIssueCard954(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	h.feishu.eng.cfg.FeishuDiscussion = true
	h.feishu.cardConvLocked("", "om_root1", "demo", "d1").associateIssue("d2", "", time.Time{})
	h.feishu.eng.mu.Unlock()
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"})
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d2"}, Status: "paused"})

	it1, err := desk.Item(t.Context(), "demo", "d1")
	if err != nil {
		t.Fatalf("item d1: %v", err)
	}
	if _, err := h.feishu.sendActions(t.Context(), "om_root1", "key-954-a", it1); err != nil {
		t.Fatalf("sendActions d1: %v", err)
	}
	msgA := waitChan(t, fake.cards)
	it2, err := desk.Item(t.Context(), "demo", "d2")
	if err != nil {
		t.Fatalf("item d2: %v", err)
	}
	if _, err := h.feishu.sendActions(t.Context(), "om_root1", "key-954-b", it2); err != nil {
		t.Fatalf("sendActions d2: %v", err)
	}
	msgB := waitChan(t, fake.cards)
	if msgA.msgID == msgB.msgID {
		t.Fatalf("two cards must be distinct provider messages, both %s", msgA.msgID)
	}

	// Both slots recorded per issue; the second send never took over the
	// first issue's slot (the #954 defect wrote both to the shared field).
	h.feishu.eng.mu.Lock()
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	s1, ok1 := conv.actionCardFor("d1")
	s2, ok2 := conv.actionCardFor("d2")
	h.feishu.eng.mu.Unlock()
	if !ok1 || s1.ID != msgA.msgID || s1.Key != "key-954-a" {
		t.Fatalf("d1 slot: %+v ok=%v", s1, ok1)
	}
	if !ok2 || s2.ID != msgB.msgID || s2.Key != "key-954-b" {
		t.Fatalf("d2 slot must hold d2's own card, got %+v ok=%v (want %s)", s2, ok2, msgB.msgID)
	}

	// Web resolves d1: exactly d1's card is folded in place, one receipt.
	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "resume", "request_id": "r-954-1"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != http.StatusOK {
		t.Fatalf("web resume d1: %d %s", res.StatusCode, raw)
	}
	if got := fake.waitPatch(t, msgA.msgID); !strings.Contains(got, "恢复执行") {
		t.Fatalf("d1 fold card: %s", got)
	}
	waitChan(t, fake.replyRoots)
	waitChan(t, fake.replies)

	// No stray patch reaches d2's card, and d2's slot stays pending.
	time.Sleep(150 * time.Millisecond)
	select {
	case p := <-fake.patches:
		t.Fatalf("stray patch reached another card: %+v", p)
	default:
	}
	h.feishu.eng.mu.Lock()
	_, d2Proven := conv.actionCardFor("d2")
	h.feishu.eng.mu.Unlock()
	if !d2Proven {
		t.Fatal("d2's slot must survive d1's fold")
	}

	// Web then resolves d2: its own card folds, buttons dead.
	body, _ = json.Marshal(map[string]any{"project": "demo", "issue": "d2", "action": "resume", "request_id": "r-954-2"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != http.StatusOK {
		t.Fatalf("web resume d2: %d %s", res.StatusCode, raw)
	}
	if got := fake.waitPatch(t, msgB.msgID); !strings.Contains(got, "恢复执行") {
		t.Fatalf("d2 fold card: %s", got)
	}
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("d2 receipt must land in the bound topic, got %s", root)
	}
	h.feishu.eng.mu.Lock()
	_, folded2 := conv.actionCardFor("d2")
	d2Done := folded2 && conv.ActionCards["d2"].ID == fsActionCardSentinel
	h.feishu.eng.mu.Unlock()
	if !d2Done {
		t.Fatal("d2's slot must be consumed to the folded sentinel")
	}
}

// Old state without the per-issue map: the shared legacy slot cannot prove
// which issue its card belongs to, so a Web action on either issue must not
// patch that card — both degrade to the existing receipt — while the desk
// operation itself still succeeds.
func TestWebFoldLegacySharedSlotNeverFoldsOtherIssue954(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	h.feishu.eng.cfg.FeishuDiscussion = true
	conv.associateIssue("d2", "", time.Time{})
	// Old-code shared slot: one card id, owner unknown, no per-issue map.
	conv.ActionCardID = "om_card_old"
	h.feishu.eng.mu.Unlock()
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"})
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d2"}, Status: "paused"})

	for _, tc := range []struct{ issue, req string }{{"d2", "r-legacy-2"}, {"d1", "r-legacy-1"}} {
		body, _ := json.Marshal(map[string]any{"project": "demo", "issue": tc.issue, "action": "resume", "request_id": tc.req})
		if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != http.StatusOK {
			t.Fatalf("web resume %s: %d %s", tc.issue, res.StatusCode, raw)
		}
		// The receipt is delivered (the existing fallback entry), but the
		// unproven card is never patched.
		if root := waitChan(t, fake.replyRoots); root != "om_root1" {
			t.Fatalf("%s receipt must land in the bound topic, got %s", tc.issue, root)
		}
		if got := waitChan(t, fake.replies); !strings.Contains(got, "已由 Web Console 处理") {
			t.Fatalf("%s receipt text: %s", tc.issue, got)
		}
	}
	time.Sleep(150 * time.Millisecond)
	select {
	case p := <-fake.patches:
		t.Fatalf("unproven legacy card must never be patched: %+v", p)
	default:
	}
}
