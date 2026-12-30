package connector

// #1142 real-HTTP regressions for the收口 of the remaining demand-topic
// entries: every test here drives the real hub entry points against the
// local Feishu fake (cardFake) — the #958 delivery summary of a classic
// single-item start, the in-flight progress anchor of an old demand-bound
// issue, and the webhook-mode group resolution behind the dedicated topics.
//
//   - a single-item delivery summary anchors the issue's dedicated topic in
//     the bound demand group (never the demand topic itself) and posts the
//     one summary card there; a p2p-bound issue has no hosting group and
//     never falls back to the demand topic;
//   - an in-flight regular progress tick (started=false, after a restart)
//     anchors the dedicated topic and creates the card on the connector's
//     own durable released fact, while a merely queued item never does;
//   - rootChatFor resolves a bound GROUP (never a p2p chat), prefers the
//     group whose own confirm record created the issue, and never picks a
//     group arbitrarily from the conversation map.

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// demandGroupConv1142 builds one bound group demand conversation.
func demandGroupConv1142(t *testing.T, h *feishuHub, chat, root, issue string) *conversation {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, chat, root, "ou_a"), h.cfg.Project, chat)
	c.Root, c.IssueID = root, issue
	return c
}

// TestDelivery958SingleItemAnchorsDedicatedTopicOverHTTP: a classic
// single-item start group settles; the summary must anchor the issue's
// dedicated topic inside the bound demand group (real anchor POST) and
// post the one summary card there — never into the demand topic root.
func TestDelivery958SingleItemAnchorsDedicatedTopicOverHTTP(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "620", "closed", true, "h620"))

	g := StartGroup{ID: "sg-620", Round: "rnd-620", Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "620"}},
		UpdatedAt: time.Unix(1700001000, 0).UTC()}
	c := demandGroupConv1142(t, h, "chat_d620", "om_root_d620", "620")
	h.eng.mu.Lock()
	c.StartGroups = []StartGroup{g}
	c.Confirms[1] = confirmRecord{IssueID: "620", Title: "工单 620"}
	if err := h.eng.st.save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	convID := c.ID
	h.eng.mu.Unlock()

	// The real dispatch: the anchor opens the dedicated topic in the bound
	// group, then the summary card gathers in its thread.
	if newly := h.eng.SettleDeliveries(t.Context(), convID); len(newly) != 1 {
		t.Fatalf("settlement = %v, want [sg-620]", newly)
	}
	select {
	case anchor := <-fake.replyRoots:
		if anchor != "chat_d620" {
			t.Fatalf("the anchor must post into the bound demand group, got %q", anchor)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the dedicated topic was never anchored")
	}
	post := waitChan(t, fake.cards)
	if post.root == "om_root_d620" || post.root == "" {
		t.Fatalf("the summary must land under the anchored dedicated topic, got %q", post.root)
	}
	if !strings.Contains(post.cardRaw, "交付总结") || !strings.Contains(post.cardRaw, "620") {
		t.Fatalf("the summary must carry the settled facts: %s", post.cardRaw)
	}
	// The demand topic itself received nothing but the anchor.
	fake.assertNoCard(t)
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[convID].deliveryCardFor("sg-620")
	h.eng.mu.Unlock()
	if slot.ID != post.msgID || slot.Version == "" {
		t.Fatalf("the confirmed slot must record the delivered message: %+v", slot)
	}
}

// TestDelivery958P2PBoundNeverFallsBackToDemandTopic: a p2p-bound issue has
// no hosting group in webhook mode; the summary stays undelivered (facts
// reserved) and never falls back to the demand topic.
func TestDelivery958P2PBoundNeverFallsBackToDemandTopic(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "621", "closed", true, "h621"))

	g := StartGroup{ID: "sg-621", Round: "rnd-621", Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "621"}},
		UpdatedAt: time.Unix(1700001000, 0).UTC()}
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatP2P, "oc_p2p_d621", "om_root_d621", "ou_a"), h.cfg.Project, "oc_p2p_d621")
	c.Root, c.IssueID = "om_root_d621", "621"
	c.StartGroups = []StartGroup{g}
	if err := h.eng.st.save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	convID := c.ID
	h.eng.mu.Unlock()

	if newly := h.eng.SettleDeliveries(t.Context(), convID); len(newly) != 1 {
		t.Fatalf("settlement = %v", newly)
	}
	// No anchor, no card, no reply: the p2p demand topic stays silent.
	fake.assertNoCard(t)
	select {
	case r := <-fake.replyRoots:
		t.Fatalf("a p2p chat must never host the dedicated topic or receive the summary, got %q", r)
	case <-time.After(150 * time.Millisecond):
	}
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[convID].deliveryCardFor("sg-621")
	h.eng.mu.Unlock()
	if slot.ID != "" {
		t.Fatalf("an undeliverable summary must reserve nothing: %+v", slot)
	}
}

// TestProgressInFlightTickAnchorsOnDurableRelease: an old demand-bound
// issue's regular progress tick (started=false, as after a restart) anchors
// the dedicated topic and creates the card, because the connector durably
// holds the issue's released start fact; a merely created (queued) item
// never anchors.
func TestProgressInFlightTickAnchorsOnDurableRelease(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())

	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat_d630", "om_root_d630", "ou_a"), h.cfg.Project, "chat_d630")
	c.Root, c.IssueID = "om_root_d630", "630"
	c.StartGroups = []StartGroup{{ID: "sg-630", Round: "rnd-630", Phase: RoundDone,
		Items: []ScopeItemOutcome{
			{LocalID: "a", State: protocol.DeskItemReleased, IssueID: "630"},
			{LocalID: "b", State: protocol.DeskItemCreated, IssueID: "631"},
		}}}
	if err := h.eng.st.save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	h.eng.mu.Unlock()

	// The queued item's tick keeps the existing enqueue-phase semantics:
	// no topic, no card.
	h.onProgress("demo", "631", protocol.ProgressSummary{Stage: "编码中"}, false)
	fake.assertNoCard(t)
	select {
	case r := <-fake.replyRoots:
		t.Fatalf("a queued item must not anchor a topic, got %q", r)
	case <-time.After(150 * time.Millisecond):
	}

	// The in-flight released item's regular tick (started=false) anchors and
	// posts its own card into the dedicated topic.
	h.onProgress("demo", "630", protocol.ProgressSummary{Stage: "编码中"}, false)
	select {
	case anchor := <-fake.replyRoots:
		if anchor != "chat_d630" {
			t.Fatalf("the anchor must post into the bound demand group, got %q", anchor)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the dedicated topic was never anchored")
	}
	post := waitChan(t, fake.cards)
	if post.root == "om_root_d630" || post.root == "" {
		t.Fatalf("the progress card must gather under the dedicated topic, got %q", post.root)
	}
	if !strings.Contains(post.cardRaw, "开发进展") {
		t.Fatalf("expected the progress card, got %s", post.cardRaw)
	}
}

// TestRootChatForBoundGroupOnlyAndDeterministic: the webhook fallback
// resolves a bound GROUP chat — never a p2p chat — prefers the group whose
// own confirm record created the issue, and breaks remaining ties by the
// smallest chat id instead of map order.
func TestRootChatForBoundGroupOnlyAndDeterministic(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())

	h.eng.mu.Lock()
	// Creator group (its own confirm record created the issue).
	creator := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat_z_creator", "om_root_z", "ou_a"), h.cfg.Project, "chat_z_creator")
	creator.Root, creator.IssueID = "om_root_z", "640"
	creator.Confirms[1] = confirmRecord{IssueID: "640", Title: "工单 640"}
	// Another bound group (weak association only, smaller chat id).
	other := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat_a_other", "om_root_a", "ou_a"), h.cfg.Project, "chat_a_other")
	other.Root = "om_root_a"
	other.Issues = []issueLink{{ID: "640"}}
	// A p2p conversation bound to the same issue: never a hosting group.
	p2p := fsOwnedConv(h.eng, fsIdentity(fsChatP2P, "oc_p2p_640", "om_root_p", "ou_a"), h.cfg.Project, "oc_p2p_640")
	p2p.Root, p2p.IssueID = "om_root_p", "640"
	h.eng.mu.Unlock()

	if got := h.rootChatFor(h.cfg.Project, "640"); got != "chat_z_creator" {
		t.Fatalf("the creating group must win: got %q", got)
	}
	// Without a creator record the tie breaks deterministically on the
	// smallest bound group chat id.
	h.eng.mu.Lock()
	delete(creator.Confirms, 1)
	h.eng.mu.Unlock()
	if got := h.rootChatFor(h.cfg.Project, "640"); got != "chat_a_other" {
		t.Fatalf("the tie must break on the smallest bound group chat id: got %q", got)
	}
	// A p2p-only binding has no hosting group: no topic. The creator's weak
	// association (#1142 keeps it) must be dropped too, or it still hosts.
	h.eng.mu.Lock()
	other.Issues = nil
	creator.IssueID = ""
	h.eng.mu.Unlock()
	if got := h.rootChatFor(h.cfg.Project, "640"); got != "" {
		t.Fatalf("a p2p conversation is never a hosting group: got %q", got)
	}
}
