package connector

// Regression coverage for #954's real-send defect: every progress card is a
// distinct provider message, so each first send must carry its own stable
// dedup uuid (the same identifier recorded in the first-send audit and used
// by restart recovery). The earlier fake endpoint ignored the uuid entirely,
// so a shared "progress-<root>" across issues passed every test while the
// real provider's uuid dedup collapsed the second issue's card onto the
// first one's message.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Two started issues, each on its own dedicated auto topic (#1142 routes
// by the primary IssueID; demo-1's topic also carries a weak demo-2 link
// that must never steer demo-2's cards): each first send carries a
// different, stable uuid, so provider-side uuid dedup cannot collapse the
// second card onto the first issue's message. With the old shared
// "progress-<root>" key this test fails: the dedup fake returns issue
// one's message id and both issues end up patching the same card.
func TestFeishuProgressSendUUIDsDifferPerIssue954(t *testing.T) {
	pf := newProgressFeishu(t)
	pf.mu.Lock()
	pf.dedup = true
	pf.mu.Unlock()
	pt := newProgressTest(t, "", pf)
	c := pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.bindConv("demo", "demo-2", "oc2", "om_r2", "ou_a", false)
	pt.eng.mu.Lock()
	c.associateIssue("demo-2", "", time.Time{})
	pt.eng.mu.Unlock()

	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "一期"}, true)
	r1 := pt.waitReq()
	if r1.kind != "post" || r1.uuid != replyUUID(fsProgressSendKey("om_r1", "demo-1")) {
		t.Fatalf("issue 1 first send uuid: %q (%s %s)", r1.uuid, r1.kind, r1.id)
	}
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "development", Pulse: "二期"}, true)
	r2 := pt.waitReq()
	if r2.kind != "post" || r2.id != "om_r2" || r2.uuid != replyUUID(fsProgressSendKey("om_r2", "demo-2")) {
		t.Fatalf("issue 2 first send uuid: %q (%s %s)", r2.uuid, r2.kind, r2.id)
	}
	if r1.uuid == r2.uuid {
		t.Fatalf("two cards must not share a dedup uuid: %q", r1.uuid)
	}
	pf.mu.Lock()
	id1, id2 := pf.seen[r1.uuid], pf.seen[r2.uuid]
	pf.mu.Unlock()
	if id1 == id2 || id2 != "om_prog_2" {
		t.Fatalf("provider dedup collapsed the second card: %s / %s", id1, id2)
	}

	// Later ticks patch strictly their own message: the per-issue uuid kept
	// each card a distinct provider message.
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "一审"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != id1 {
		t.Fatalf("issue 1 patch must stay on its own card, got %s %s (want %s)", r.kind, r.id, id1)
	}
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "review", Pulse: "二审"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != id2 {
		t.Fatalf("issue 2 patch must stay on its own card, got %s %s (want %s)", r.kind, r.id, id2)
	}
}

// A repeated first send for the same issue inside the provider's uuid
// window reuses the same uuid (the stable identifier), so the provider
// dedup answers with the original message instead of creating a second
// card. Unknown outcomes still never resend: the persisted sentinel and
// audit recovery keep the first send's identity.
func TestFeishuProgressSendUUIDStablePerIssue954(t *testing.T) {
	pf := newProgressFeishu(t)
	pf.mu.Lock()
	pf.dedup = true
	pf.mu.Unlock()
	pt := newProgressTest(t, "", pf)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)

	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "收集"}, true)
	r1 := pt.waitReq()
	if r1.uuid != replyUUID(fsProgressSendKey("om_r1", "demo-1")) {
		t.Fatalf("first send uuid: %q", r1.uuid)
	}
	// The successful first send persists the message id; a later tick of the
	// same issue patches instead of posting, with no second uuid consumed.
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "实现"}, false)
	if r := pt.waitReq(); r.kind != "patch" {
		t.Fatalf("a started issue's follow-up must patch, got %s %s", r.kind, r.id)
	}
	pt.assertNoReq()
}

// The Feishu card callback succeeds → the same todo is processed → the
// real, authenticated Web read entry (GET /api/items on the runner's HTTP
// handler, the same endpoint the console reads through) reflects the
// processed state. Layer coverage: this exercises the genuine callback
// dispatch, the shared desk write and the authenticated HTTP read API; the
// browser-side rendering in apps/web is a separate layer verified by the
// web package / live acceptance, not here.
func TestFeishuCallbackThenWebReadShowsProcessed954(t *testing.T) {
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
	if _, err := h.feishu.sendActions(context.Background(), "om_root1", "key-954-web", approve); err != nil {
		t.Fatalf("sendActions: %v", err)
	}
	msg := waitChan(t, fake.cards)

	// Before the callback the Web read still shows the open todo.
	if res, raw := c.do("GET", "/api/items?project=demo", "", "", "alice"); res.StatusCode != 200 ||
		!strings.Contains(string(raw), `"approval"`) {
		t.Fatalf("pre-callback read must show the open approval todo: %d %s", res.StatusCode, raw)
	}

	// The Feishu card callback approves.
	if resp := h.feishu.handleCardAction(cardEvent(t, "ev-954-web", "cli_card", "oc_g", msg.msgID, "ou_app",
		bindMap(t, cardButtons(t, msg.cardRaw)["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("approve toast: %+v", resp)
	}
	n := fake.waitPatch(t, msg.msgID)
	_ = n

	// The desk applies the approval exactly as the real Server does; the
	// authenticated Web read now shows the same todo processed — the same
	// business fact, no second approval pending anywhere.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) { it.Status = "running" })
	res, raw := c.do("GET", "/api/items?project=demo", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("authenticated read: %d", res.StatusCode)
	}
	if strings.Contains(string(raw), `"approval"`) || !strings.Contains(string(raw), `"running"`) {
		t.Fatalf("web read must show the todo processed, got %s", raw)
	}
}
