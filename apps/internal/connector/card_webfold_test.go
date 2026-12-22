// Regression tests for #744: a Web Console desk action closes the pending
// Feishu action card in place (buttons removed) and posts one deduped topic
// receipt. Covered: the main resume flow through POST /api/actions, replay
// idempotency, patch/receipt failure paths, the legacy no-card-id degrade,
// and generation isolation against a newer action card.
package connector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// newWebFoldHub builds a full Handler with a live Feishu hub backed by the
// card fake, plus a paused item to act on.
func newWebFoldHub(t *testing.T, fake *cardFake) (*Handler, *mockDesk, *client) {
	t.Helper()
	desk := newMockDesk()
	desk.projects = []string{"demo"}
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "修复登录超时"},
		Status: "paused", Detail: "等待人工确认"})
	var cfg Config
	cfg.DataDir = t.TempDir()
	cfg.Feishu = FeishuConfig{
		BaseURL: fake.server(t).URL, AppID: "cli_card", AppSecret: "card-secret", VerificationToken: "vtok-card",
		Project: "demo", AllowedUsers: []string{"ou_a", "ou_b", "ou_app"}, Approvers: []string{"ou_app"},
	}
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	c := newClient(t, srv)
	return h, desk, c
}

func waitConvFolded(t *testing.T, h *feishuHub) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.eng.mu.Lock()
		folded := false
		for _, c := range h.eng.st.st.Convs {
			if c.IssueID == "d1" && c.ActionCardID == fsActionCardSentinel {
				folded = true
			}
		}
		h.eng.mu.Unlock()
		if folded {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the action card fold claim")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The main path: a paused action card is live in the topic, the user resumes
// from the Web Console, and the same card is patched to a read-only terminal
// state while the topic receives one receipt — with the id persisted, so a
// restart cannot fold twice.
func TestWebActionFoldsActionCardAndReceipts744(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"})
	if err := h.feishu.sendActions(context.Background(), "om_root1", "card-key-1", item); err != nil {
		t.Fatalf("sendActions: %v", err)
	}
	sent := waitChan(t, fake.cards)
	h.feishu.eng.mu.Lock()
	haveID := false
	for _, cv := range h.feishu.eng.st.st.Convs {
		if cv.IssueID == "d1" && cv.ActionCardID == sent.msgID && cv.ActionCardKey == "card-key-1" {
			haveID = true
		}
	}
	h.feishu.eng.mu.Unlock()
	if !haveID {
		t.Fatalf("sent action card id %s must be recorded on the binding", sent.msgID)
	}

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "resume"})
	res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("web resume must succeed: %d %s", res.StatusCode, raw)
	}

	// The exact card generation is folded in place, buttons gone.
	patched := fake.waitPatch(t, sent.msgID)
	checkReadOnlyCard(t, patched)
	if !strings.Contains(patched, "恢复执行") || !strings.Contains(patched, "Web 端已处理") {
		t.Fatalf("terminal card must name the web-processed result: %s", patched)
	}
	// One visible topic receipt, anchored in the bound topic.
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("receipt must land in the bound topic, got %s", root)
	}
	if receipt := waitChan(t, fake.replies); !strings.Contains(receipt, "已由 Web Console 处理：恢复执行") {
		t.Fatalf("receipt text: %s", receipt)
	}
	waitConvFolded(t, h.feishu)
	// The fold claim is persisted, so a restart cannot fold or receipt again.
	rawState, err := os.ReadFile(filepath.Join(h.cfg.DataDir, "connector-state.json"))
	if err != nil {
		t.Fatalf("state read: %v", err)
	}
	if !strings.Contains(string(rawState), `"action_card_id":"-"`) {
		t.Fatalf("folded sentinel must persist: %s", rawState)
	}
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "card_patch" &&
			strings.Contains(e.Audit.Effect, "web fold") && e.Audit.Outcome == "confirmed"
	})
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "topic_reply" &&
			strings.HasPrefix(e.Audit.RequestID, "webfold-") && e.Audit.Outcome == "sent"
	})
	// No stray second card or receipt.
	if len(fake.patches) != 0 || len(fake.replies) != 0 {
		t.Fatalf("exactly one patch and one receipt expected, got %d/%d", len(fake.patches), len(fake.replies))
	}
	fake.assertNoCard(t)
}

// Repeated triggers never fold or receipt twice: after the first fold the
// sentinel claim makes every later capture a silent skip.
func TestWebActionFoldIdempotent744(t *testing.T) {
	fake := newCardFake()
	h, _, _ := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	conv.ActionCardID, conv.ActionCardKey = "om_card1", "card-key-1"
	h.feishu.eng.mu.Unlock()
	ref := h.feishu.captureActionCard("demo", "d1")
	h.feishu.webActionFold(ref, protocol.Action{Project: "demo", Issue: "d1", Action: "resume", RequestID: "r1"})
	fake.waitPatch(t, "om_card1")
	waitChan(t, fake.replies)

	// A second trigger (replayed request or a sibling action) finds only the
	// sentinel: nothing is patched, nothing is receipted, nothing errors.
	ref2 := h.feishu.captureActionCard("demo", "d1")
	h.feishu.webActionFold(ref2, protocol.Action{Project: "demo", Issue: "d1", Action: "resume", RequestID: "r1"})
	h.feishu.webActionFold(ref2, protocol.Action{Project: "demo", Issue: "d1", Action: "cancel", RequestID: "r2"})
	time.Sleep(120 * time.Millisecond)
	if len(fake.patches) != 0 || len(fake.replies) != 0 {
		t.Fatalf("replayed fold must be a no-op, got %d patches / %d replies", len(fake.patches), len(fake.replies))
	}
}

// Failure path: the card patch fails against the provider, yet the topic
// still receives the receipt and both outcomes land as bounded audits — the
// web action itself is never involved.
func TestWebActionFoldPatchFailureStillReceipts744(t *testing.T) {
	fake := newCardFake()
	h, desk, _ := newWebFoldHub(t, fake)
	fake.mu.Lock()
	fake.patchFail = true
	fake.mu.Unlock()
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	conv.ActionCardID, conv.ActionCardKey = "om_card1", "card-key-1"
	h.feishu.eng.mu.Unlock()
	ref := h.feishu.captureActionCard("demo", "d1")
	h.feishu.webActionFold(ref, protocol.Action{Project: "demo", Issue: "d1", Action: "approve", RequestID: "r1"})
	// The receipt still follows as the patch's fallback.
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("fallback receipt topic: %s", root)
	}
	if receipt := waitChan(t, fake.replies); strings.Contains(receipt, "按钮") {
		t.Fatalf("receipt must not claim the buttons are dead after a failed patch: %s", receipt)
	}
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "card_patch" &&
			strings.Contains(e.Audit.Effect, "card patch failed") && e.Audit.Outcome == "unconfirmed"
	})
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "topic_reply" && e.Audit.Outcome == "sent"
	})
	// The consumed claim must never read as an unfound card again.
	h.feishu.eng.mu.Lock()
	conv = h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	folded := conv.ActionCardID == fsActionCardSentinel
	h.feishu.eng.mu.Unlock()
	if !folded {
		t.Fatal("fold claim must persist even after a failed patch")
	}
}

// A receipt delivery failure is audited as failed with its redacted cause —
// never faked as synced.
func TestWebActionFoldReceiptFailureAudited744(t *testing.T) {
	fake := newCardFake()
	h, desk, _ := newWebFoldHub(t, fake)
	fake.setFail(true) // every message POST fails
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	h.feishu.eng.mu.Lock()
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	conv.ActionCardID, conv.ActionCardKey = "om_card1", "card-key-1"
	h.feishu.eng.mu.Unlock()
	ref := h.feishu.captureActionCard("demo", "d1")
	h.feishu.webActionFold(ref, protocol.Action{Project: "demo", Issue: "d1", Action: "resume", RequestID: "r1"})
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "topic_reply" && e.Audit.Outcome == "unconfirmed" && e.Audit.Reason != ""
	})
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "card_patch" && e.Audit.Outcome == "confirmed"
	})
}

// Legacy bindings carry no action-card id: nothing is patched, but the
// bound topic still receives one idempotent receipt — bounded, no error.
func TestWebActionFoldLegacyBindingDegrades744(t *testing.T) {
	fake := newCardFake()
	h, desk, _ := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	ref := h.feishu.captureActionCard("demo", "d1")
	if ref == nil || ref.cardID != "" {
		t.Fatalf("legacy binding must degrade with an empty card id: %+v", ref)
	}
	h.feishu.webActionFold(ref, protocol.Action{Project: "demo", Issue: "d1", Action: "resume", RequestID: "r1"})
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "card_patch" &&
			e.Audit.Outcome == "skipped" && e.Audit.Reason == "no_pending_action_card"
	})
	fake.assertNoCard(t)
	if len(fake.patches) != 0 {
		t.Fatal("legacy degrade must not patch anything")
	}
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("legacy receipt must land in the bound topic, got %s", root)
	}
	if receipt := waitChan(t, fake.replies); !strings.Contains(receipt, "已由 Web Console 处理：恢复执行") {
		t.Fatalf("legacy receipt text: %s", receipt)
	}
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "topic_reply" &&
			e.Audit.RequestID == "webfold-r1" && e.Audit.Outcome == "sent"
	})
	// A replayed trigger with the same request id rides on the same
	// "webfold-r1" provider uuid, so the real platform dedups it inside its
	// uuid window; the fake has no dedup window, so dedup itself is not
	// assertable here.
}

// Generation isolation: a card captured before the desk write is never
// folded after a newer action card took over the binding.
func TestWebActionFoldGenerationIsolation744(t *testing.T) {
	fake := newCardFake()
	h, desk, _ := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	old := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"})
	if err := h.feishu.sendActions(context.Background(), "om_root1", "key-old", old); err != nil {
		t.Fatalf("sendActions old: %v", err)
	}
	waitChan(t, fake.cards) // old card delivered
	ref := h.feishu.captureActionCard("demo", "d1")
	// A newer generation arrives before the fold runs (the desk write's own
	// status announcement).
	fresh := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"})
	if err := h.feishu.sendActions(context.Background(), "om_root1", "key-new", fresh); err != nil {
		t.Fatalf("sendActions new: %v", err)
	}
	newMsg := waitChan(t, fake.cards)
	h.feishu.webActionFold(ref, protocol.Action{Project: "demo", Issue: "d1", Action: "cancel", RequestID: "r1"})
	time.Sleep(120 * time.Millisecond)
	if len(fake.patches) != 0 {
		t.Fatal("a superseded card generation must not be patched")
	}
	h.feishu.eng.mu.Lock()
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	pending := conv.ActionCardID == newMsg.msgID
	h.feishu.eng.mu.Unlock()
	if !pending {
		t.Fatalf("the newer card generation must stay pending: %s", conv.ActionCardID)
	}
}
