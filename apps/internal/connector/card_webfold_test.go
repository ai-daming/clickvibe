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

// actHookDesk runs one test hook right before the desk write, so a test can
// deliver a newer Feishu card in the window between the handler's capture
// and its asynchronous fold.
type actHookDesk struct {
	*mockDesk
	onAct func()
}

func (d *actHookDesk) Act(ctx context.Context, a protocol.Action) error {
	if d.onAct != nil {
		d.onAct()
	}
	return d.mockDesk.Act(ctx, a)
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
	if _, err := h.feishu.sendActions(context.Background(), "om_root1", "card-key-1", item); err != nil {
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
	ref := h.feishu.captureActionCard("demo", "d1", "r1")
	h.feishu.webActionFold(ref, protocol.Action{Project: "demo", Issue: "d1", Action: "resume", RequestID: "r1"})
	fake.waitPatch(t, "om_card1")
	waitChan(t, fake.replies)

	// A second trigger (replayed request or a sibling action) finds only the
	// sentinel: nothing is patched, nothing is receipted, nothing errors.
	ref2 := h.feishu.captureActionCard("demo", "d1", "r2")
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
	ref := h.feishu.captureActionCard("demo", "d1", "r1")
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
	ref := h.feishu.captureActionCard("demo", "d1", "r1")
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
	ref := h.feishu.captureActionCard("demo", "d1", "r1")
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
	// A replayed trigger with the same request id finds the persisted
	// WebFoldedReq claim (not merely the provider's bounded uuid window), so
	// even a replay after a connector restart cannot post the line twice.
	ref2 := h.feishu.captureActionCard("demo", "d1", "r1")
	if ref2 != nil {
		t.Fatalf("a replayed request must capture nothing: %+v", ref2)
	}
	h.feishu.webActionFold(ref, protocol.Action{Project: "demo", Issue: "d1", Action: "resume", RequestID: "r1"})
	time.Sleep(120 * time.Millisecond)
	if len(fake.replies) != 0 {
		t.Fatalf("replayed request must not receipt again, got %d extra replies", len(fake.replies))
	}
}

// Superseded generation through the real POST entry: a newer action card
// arrives after the handler captured the old card but before the async fold
// runs. The old card is still folded by its own message id and the topic
// receives the operation's receipt, while the newer card's pending record is
// protected. A replay of the same operation does neither again, and the next
// real operation closes the newer card in turn.
func TestWebActionFoldGenerationIsolation744(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	head := "abc123def456"
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		it.Status = "approval"
		it.PR = protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: "bas"}
	})
	old := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "approval",
		PR: protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: "bas"}})
	if _, err := h.feishu.sendActions(context.Background(), "om_root1", "key-old", old); err != nil {
		t.Fatalf("sendActions old: %v", err)
	}
	oldMsg := waitChan(t, fake.cards) // old card delivered

	fresh := old
	fresh.Status = "paused"
	fresh.PR = protocol.PR{}
	hookErr := make(chan error, 1)
	wrapped := &actHookDesk{mockDesk: desk, onAct: func() {
		go func() {
			_, err := h.feishu.sendActions(context.Background(), "om_root1", "key-new", fresh)
			hookErr <- err
		}()
	}}
	h.eng.desk = wrapped

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "approve", "head": head, "request_id": "r1"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("approve must succeed: %d %s", res.StatusCode, raw)
	}
	if err := <-hookErr; err != nil {
		t.Fatalf("sendActions new: %v", err)
	}
	newMsg := waitChan(t, fake.cards)

	// The superseded old card is folded in place by its own message id.
	fake.waitPatch(t, oldMsg.msgID)
	// One receipt for the operation, anchored in the bound topic.
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("receipt must land in the bound topic, got %s", root)
	}
	waitChan(t, fake.replies)
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "topic_reply" && e.Audit.Outcome == "sent"
	})
	h.feishu.eng.mu.Lock()
	conv := h.feishu.cardConvLocked("", "om_root1", "demo", "d1")
	pending := conv.ActionCardID == newMsg.msgID && conv.ActionCardKey == "key-new"
	foldedReq := conv.webFoldDelivered("r1")
	h.feishu.eng.mu.Unlock()
	if !pending {
		t.Fatalf("the newer card generation and its key must stay pending: %+v", conv)
	}
	if !foldedReq {
		t.Fatal("the operation's fold claim must persist on the binding")
	}

	// A replay of the same request must neither patch nor receipt again.
	wrapped.onAct = nil
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("replayed approve must still succeed: %d %s", res.StatusCode, raw)
	}
	time.Sleep(120 * time.Millisecond)
	if len(fake.patches) != 0 || len(fake.replies) != 0 {
		t.Fatalf("replayed superseded fold must be a no-op, got %d patches / %d replies", len(fake.patches), len(fake.replies))
	}

	// The newer card is still pending and closes on the next real entry.
	cancelBody, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "cancel", "request_id": "r2"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(cancelBody), "alice"); res.StatusCode != 200 {
		t.Fatalf("cancel must succeed: %d %s", res.StatusCode, raw)
	}
	fake.waitPatch(t, newMsg.msgID)
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("cancel receipt must land in the bound topic, got %s", root)
	}
	if receipt := waitChan(t, fake.replies); !strings.Contains(receipt, "取消") {
		t.Fatalf("cancel receipt text: %s", receipt)
	}
	waitConvFolded(t, h.feishu)
}

// A legacy binding's receipt dedup must survive a restart: the persisted
// WebFoldedReq claim (not the provider's bounded uuid window) keeps a
// replayed request silent after a full handler rebuild, while a fresh
// request still receipts the bound topic.
func TestWebActionLegacyRestartReplayNoDoubleReceipt744(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "resume", "request_id": "r1"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("resume must succeed: %d %s", res.StatusCode, raw)
	}
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("legacy receipt must land in the bound topic, got %s", root)
	}
	waitChan(t, fake.replies)

	// Full restart against the same persisted state directory: the fold
	// claim (WebFoldedReq=r1) must come back from disk.
	h2, err := New(desk, h.cfg)
	if err != nil {
		t.Fatalf("restart New: %v", err)
	}
	c2 := newClient(t, httptest.NewServer(h2))

	// The same operation replayed after the restart must not receipt again.
	body, _ = json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "resume", "request_id": "r1"})
	if res, raw := c2.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("replayed resume must still succeed: %d %s", res.StatusCode, raw)
	}
	time.Sleep(150 * time.Millisecond)
	if len(fake.replies) != 0 {
		t.Fatalf("replayed request after restart must not receipt again, got %d extra replies", len(fake.replies))
	}

	// A genuinely new operation still receipts.
	body, _ = json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "cancel", "request_id": "r2"})
	if res, raw := c2.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("cancel must succeed: %d %s", res.StatusCode, raw)
	}
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("fresh receipt must land in the bound topic, got %s", root)
	}
	if receipt := waitChan(t, fake.replies); !strings.Contains(receipt, "取消") {
		t.Fatalf("fresh receipt text: %s", receipt)
	}

	// The older operation replayed after a newer one is still recognized by
	// the persisted per-operation ledger and stays silent.
	body, _ = json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "resume", "request_id": "r1"})
	if res, raw := c2.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("older replay must still succeed: %d %s", res.StatusCode, raw)
	}
	body, _ = json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "cancel", "request_id": "r2"})
	if res, raw := c2.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("newer replay must still succeed: %d %s", res.StatusCode, raw)
	}
	time.Sleep(150 * time.Millisecond)
	if len(fake.replies) != 0 {
		t.Fatalf("older/newer replay must not receipt again, got %d extra replies", len(fake.replies))
	}
}

// Real POST entries: approve and cancel from the Web Console each fold the
// pending action card in place and receipt the topic; a card announced after
// the approve's capture is left pending for the later cancel.
func TestWebActionApproveAndCancelThroughPOST744(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	head := "abc123def456"
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		it.Status = "approval"
		it.PR = protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: "bas"}
	})
	approve, err := desk.Item(context.Background(), "demo", "d1")
	if err != nil {
		t.Fatalf("approval item: %v", err)
	}
	if _, err := h.feishu.sendActions(context.Background(), "om_root1", "key-approve", approve); err != nil {
		t.Fatalf("sendActions approve: %v", err)
	}
	approveMsg := waitChan(t, fake.cards)

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "approve", "head": head, "request_id": "r1"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("approve must succeed: %d %s", res.StatusCode, raw)
	}
	// The approval card is folded in place with one receipt.
	fake.waitPatch(t, approveMsg.msgID)
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("approve receipt must land in the bound topic, got %s", root)
	}
	if receipt := waitChan(t, fake.replies); !strings.Contains(receipt, "批准当前候选") {
		t.Fatalf("approve receipt text: %s", receipt)
	}

	// A new pending card (e.g. the issue stalls again on cancel/confirm)
	// stays untouched by the approve's fold and is closed by the next real
	// operation through the same entry.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		it.Status = "paused"
		it.PR = protocol.PR{}
	})
	fresh, err := desk.Item(context.Background(), "demo", "d1")
	if err != nil {
		t.Fatalf("fresh item: %v", err)
	}
	if _, err := h.feishu.sendActions(context.Background(), "om_root1", "key-cancel", fresh); err != nil {
		t.Fatalf("sendActions cancel: %v", err)
	}
	cancelMsg := waitChan(t, fake.cards)
	h.feishu.eng.mu.Lock()
	pending := h.feishu.cardConvLocked("", "om_root1", "demo", "d1").ActionCardID == cancelMsg.msgID
	h.feishu.eng.mu.Unlock()
	if !pending {
		t.Fatal("the newer card must stay pending after the approve fold")
	}

	body, _ = json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "cancel", "request_id": "r2"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("cancel must succeed: %d %s", res.StatusCode, raw)
	}
	fake.waitPatch(t, cancelMsg.msgID)
	if root := waitChan(t, fake.replyRoots); root != "om_root1" {
		t.Fatalf("cancel receipt must land in the bound topic, got %s", root)
	}
	if receipt := waitChan(t, fake.replies); !strings.Contains(receipt, "取消") {
		t.Fatalf("cancel receipt text: %s", receipt)
	}
	waitConvFolded(t, h.feishu)
}

// #954 joint path: the Web Console approves first, the Feishu card is folded,
// and only afterwards does a click on the old card's button arrive — it must
// never re-execute the approval (no second desk act) and must answer with the
// known result instead.
func TestWebFirstThenOldCardClickNeverReexecutes954(t *testing.T) {
	fake := newCardFake()
	h, desk, c := newWebFoldHub(t, fake)
	bindConv(t, h.feishu, "oc_g", "om_root1", "ou_a", "d1", false)
	head := "abc123def456"
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		it.Status = "approval"
		it.PR = protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: "bas"}
	})
	approve, err := desk.Item(context.Background(), "demo", "d1")
	if err != nil {
		t.Fatalf("approval item: %v", err)
	}
	if _, err := h.feishu.sendActions(context.Background(), "om_root1", "key-954", approve); err != nil {
		t.Fatalf("sendActions: %v", err)
	}
	approveMsg := waitChan(t, fake.cards)

	// Web approves first.
	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "approve", "head": head, "request_id": "r-web-954"})
	if res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("web approve must succeed: %d %s", res.StatusCode, raw)
	}
	fake.waitPatch(t, approveMsg.msgID)
	waitChan(t, fake.replyRoots)
	waitChan(t, fake.replies)

	// The desk item has moved on (approval consumed), exactly as the real
	// Server would leave it after the Web-side approval.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) { it.Status = "running" })

	// Only now does the old card's approve click arrive (a delayed client,
	// a redelivered callback). The click is acknowledged for async
	// validation, but the moved status must refuse it there — never a
	// second executed approval, and the old card learns the known outcome.
	before := len(waitActs(t, desk, 0))
	bind := bindMap(t, cardButtons(t, approveMsg.cardRaw)["approve"])
	resp := h.feishu.handleCardAction(cardEvent(t, "ev-954", "cli_card", "oc_g", "om_old954", "ou_app", bind, nil))
	if !wantToast(resp, "success", "已受理") {
		t.Fatalf("the click is acknowledged for validation: %+v", resp)
	}
	// The async validation refuses on the moved status and restores the
	// card's display in place — with the refusal, not a second approval.
	if n := fake.waitPatch(t, "om_old954"); !strings.Contains(n, "操作未执行") ||
		strings.Contains(n, "已批准当前候选") || strings.Contains(n, "已受理，正在") {
		t.Fatalf("the stale click must be refused in place, got %q", n)
	}
	if got := len(waitActs(t, desk, 0)); got != before {
		t.Fatalf("no desk act may be added by the stale click: before=%d after=%d", before, got)
	}
}
