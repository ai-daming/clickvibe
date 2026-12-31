package connector

// Issue #958 channel-boundary tests for the Feishu delivery summary,
// driving the real entry points (Engine.SettleDeliveries dispatch and the
// hub's own NotifyDeliverySummary):
//
//   - a settled multi-item group delivers nothing (#1142): its private
//     delivery facts never enter any issue topic and the demand topic
//     keeps only its creation receipt;
//   - a conversation owned by a foreign bot or another project, or a
//     non-Feishu conversation, is not this hub's delivery destination and
//     performs no write at all;
//   - two concurrent dispatches of the same settled group take turns on
//     the local per-key send lock: exactly one card POST, never two.

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func startGroup958(id string, items []ScopeItemOutcome) StartGroup {
	return StartGroup{ID: id, Round: "rnd-" + id, Revision: 1, Phase: RoundDone,
		Items: items, UpdatedAt: time.Unix(1700001000, 0).UTC()}
}

// TestDelivery958MultiItemGroupNeverSends (#1142): a settled multi-item
// group's private delivery facts never enter any issue topic, and the
// demand topic keeps only its creation receipt — the dispatch performs no
// write at all; each item's completion is covered by the per-issue
// mechanism, and the settlement facts and the Web summary remain.
func TestDelivery958MultiItemGroupNeverSends(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "901", "closed", true, "h901"))
	desk.addItem("demo", deliveryItem958("demo", "902", "closed", true, "h902"))

	g := startGroup958("sg-mixed", []ScopeItemOutcome{
		{LocalID: "pub", Title: "公开项", State: protocol.DeskItemReleased, IssueID: "901"},
		{LocalID: "priv", Title: "私有项", State: protocol.DeskItemReleased, IssueID: "902"},
	})
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat958mix", "om_root958mix", "ou_a"), h.cfg.Project, "chat958mix")
	c.Root = "om_root958mix"
	c.StartGroups = []StartGroup{g}
	markDisclosed958(h, c, g)
	if err := h.eng.st.save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	convID := c.ID
	h.eng.mu.Unlock()

	if newly := h.eng.SettleDeliveries(t.Context(), convID); len(newly) != 1 {
		t.Fatalf("settlement = %v, want [sg-mixed]", newly)
	}
	// No card anywhere: not in the demand topic, not in any issue topic.
	fake.assertNoCard(t)
	select {
	case r := <-fake.replyRoots:
		t.Fatalf("the demand topic must not even be anchored for a multi-item group, got %q", r)
	case <-time.After(150 * time.Millisecond):
	}
}

// TestDelivery958ForeignDestinationNeverSends: a conversation owned by
// another bot, in another project, without a topic root, or a Web
// conversation is not this hub's delivery destination — every variant
// performs no write and posts nothing.
func TestDelivery958ForeignDestinationNeverSends(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "911", "closed", true, "h911"))

	g := startGroup958("sg-foreign", []ScopeItemOutcome{
		{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "911"},
	})
	convID := deliveryConv958(t, h, "chat958for", "om_root958for", g)
	if newly := h.eng.SettleDeliveries(t.Context(), convID); len(newly) != 1 {
		t.Fatalf("settlement = %v", newly)
	}
	post := waitChan(t, fake.cards) // the healthy first delivery
	if post.root != autoRoot958(g) {
		t.Fatalf("unexpected first destination %q", post.root)
	}

	// A second start group of the same conversation, still gated on its own
	// version — the mutations below must never send it.
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[convID]
	c.StartGroups = append(c.StartGroups, startGroup958("sg-foreign2", []ScopeItemOutcome{
		{LocalID: "b", Title: "乙", State: protocol.DeskItemReleased, IssueID: "911"},
	}))
	_ = h.eng.st.save()
	h.eng.mu.Unlock()

	mutations := []struct {
		name string
		do   func(c *conversation)
	}{
		{"foreign bot", func(c *conversation) { c.Bot = "co_other_app" }},
		{"foreign project", func(c *conversation) { c.Project = "other-project" }},
		{"no topic root", func(c *conversation) { c.Root = "" }},
		{"web conversation", func(c *conversation) { c.Kind = "web" }},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			h.eng.mu.Lock()
			mut := h.eng.st.st.Convs[convID]
			oldBot, oldProject, oldRoot, oldKind := mut.Bot, mut.Project, mut.Root, mut.Kind
			m.do(mut)
			h.eng.mu.Unlock()
			defer func() {
				h.eng.mu.Lock()
				mut.Bot, mut.Project, mut.Root, mut.Kind = oldBot, oldProject, oldRoot, oldKind
				h.eng.mu.Unlock()
			}()
			// The hub's real entry with the exact identities the dispatcher
			// passes: a foreign destination performs no write at all.
			h.NotifyDeliverySummary(convID, "om_root958for", "sg-foreign2")
			fake.assertNoCard(t)
		})
	}
}

// TestDelivery958ConcurrentDispatchSendsOnce: the first send's receipt is
// lost (500, unknown outcome), the slot stays reserved. Two concurrent
// dispatches of the same settled group then take turns on the per-key send
// lock — the first one POSTs and confirms the slot, the second one re-reads
// the confirmed slot and performs no write. Exactly one card POST reaches
// the provider without relying on the uuid dedup (the fake does not dedup).
func TestDelivery958ConcurrentDispatchSendsOnce(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "921", "closed", true, "h921"))

	g := startGroup958("sg-race", []ScopeItemOutcome{
		{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "921"},
	})
	convID := deliveryConv958(t, h, "chat958race", "om_root958race", g)
	fake.setRootChatID("chat958race")

	// The provider fails the first POST with 500: the settlement persists,
	// the slot stays reserved, no card is delivered.
	fake.setFail(true)
	if newly := h.eng.SettleDeliveries(t.Context(), convID); len(newly) != 1 {
		t.Fatalf("settlement = %v", newly)
	}
	fake.setFail(false)
	fake.assertNoCard(t)

	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			h.NotifyDeliverySummary(convID, "om_root958race", "sg-race")
		}()
	}
	wg.Wait()
	post := waitChan(t, fake.cards)
	if !strings.Contains(post.cardRaw, "921") {
		t.Fatalf("the recovered summary must carry the settled facts: %s", post.cardRaw)
	}
	// The second entrant must not have produced a second POST.
	fake.assertNoCard(t)
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[convID].deliveryCardFor("sg-race")
	h.eng.mu.Unlock()
	if slot.ID != post.msgID {
		t.Fatalf("the confirmed slot must name the delivered message: %+v vs %s", slot, post.msgID)
	}
}

// TestDelivery958SentinelVerifiedInPlatformHistory: the first send reached
// the platform but the receipt was lost (503 after the platform processed
// the request). Before any resend, the recovery dispatch fact-checks the
// bounded chat history: it finds the already delivered card, binds its
// confirmed message id into the slot, and sends nothing — the fact, not an
// unverified uuid-dedup assumption, closes the unknown receipt.
func TestDelivery958SentinelVerifiedInPlatformHistory(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "931", "closed", true, "h931"))

	g := startGroup958("sg-verify", []ScopeItemOutcome{
		{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "931"},
	})
	convID := deliveryConv958(t, h, "chat958ver", "om_root958ver", g)
	fake.setRootChatID("chat958ver")

	// The platform processes the card and then answers 503: the client
	// keeps a reserved slot with an unknown receipt; the history holds
	// the delivered card.
	fake.setDeliverThenFail(true)
	if newly := h.eng.SettleDeliveries(t.Context(), convID); len(newly) != 1 {
		t.Fatalf("settlement = %v", newly)
	}
	fake.setDeliverThenFail(false)
	fake.assertNoCard(t)
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[convID].deliveryCardFor("sg-verify")
	h.eng.mu.Unlock()
	if slot.ID != deliveryCardSentinel || slot.At == "" {
		t.Fatalf("the unknown receipt must keep the reserved slot with its reservation time: %+v", slot)
	}

	// Recovery dispatch: the platform history proves the card exists —
	// bind it, never resend.
	h.NotifyDeliverySummary(convID, "om_root958ver", "sg-verify")
	fake.assertNoCard(t)
	fake.mu.Lock()
	var histMsgID string
	for _, hp := range fake.history {
		histMsgID = hp.msgID
	}
	fake.mu.Unlock()
	h.eng.mu.Lock()
	slot = h.eng.st.st.Convs[convID].deliveryCardFor("sg-verify")
	h.eng.mu.Unlock()
	if slot.ID != histMsgID || slot.ID == deliveryCardSentinel {
		t.Fatalf("the verified card must be bound from the platform history: slot=%+v history=%s", slot, histMsgID)
	}
	// A further dispatch after the binding is a no-op.
	h.NotifyDeliverySummary(convID, "om_root958ver", "sg-verify")
	fake.assertNoCard(t)
}

// TestDelivery958SentinelUnprovableNoResend: the platform processed the
// first send but the history fact-check itself is unavailable (403). The
// receipt stays unprovable: nothing is sent, the reserved slot and the
// confirmed settlement facts stay, and the cause is logged in bounded form.
func TestDelivery958SentinelUnprovableNoResend(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "932", "closed", true, "h932"))

	g := startGroup958("sg-unprov", []ScopeItemOutcome{
		{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "932"},
	})
	convID := deliveryConv958(t, h, "chat958unp", "om_root958unp", g)
	fake.setRootChatID("chat958unp")

	fake.setDeliverThenFail(true)
	if newly := h.eng.SettleDeliveries(t.Context(), convID); len(newly) != 1 {
		t.Fatalf("settlement = %v", newly)
	}
	fake.setDeliverThenFail(false)
	fake.setHistDenied(true)

	h.NotifyDeliverySummary(convID, "om_root958unp", "sg-unprov")
	fake.assertNoCard(t)
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[convID].deliveryCardFor("sg-unprov")
	_, settled := h.eng.st.st.Convs[convID].DeliverySettles["sg-unprov"]
	h.eng.mu.Unlock()
	if slot.ID != deliveryCardSentinel || !settled {
		t.Fatalf("an unprovable receipt must keep the reserved slot and the settled facts: slot=%+v settled=%v", slot, settled)
	}
}
