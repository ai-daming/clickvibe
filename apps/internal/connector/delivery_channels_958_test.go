// Issue #958 channel delivery tests. These drive the real settlement
// entries (Engine.SettleDeliveries / Engine.RecoverDeliveries, integrated
// with the settle wave) and the channel consumers registered on the
// engine's deliveryNotifier registry (Feishu hub + Web adapter).

package connector

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deliveryItem958 builds one mockDesk item for the settlement read.
func deliveryItem958(project, issue string, status string, merged bool, prHead string) protocol.Item {
	it := protocol.Item{
		Project: project,
		Issue:   protocol.Issue{ID: issue, Title: "工单 " + issue},
		Status:  status,
		PR:      protocol.PR{Merged: merged, Head: prHead, Base: "base-" + prHead, URL: "https://github.com/o/r/pull/" + issue},
	}
	if status == "cancelled" {
		it.Issue.Cancelled = true
	}
	return it
}

// deliveryConv958 creates a conversation with one finished start group
// whose every item maps to an actual issue, persisting it through the
// store so a restart reopens the same facts. Every item's issue is marked
// as confirmed-disclosed to this exact topic (#999): the group delivery
// card may then render the item's full identifying facts.
// Since #1142 the summary no longer lands in the demand topic: the helper
// also pre-anchors the single item's dedicated auto topic (autoRoot958),
// so the tests exercise the summary delivery itself rather than the
// anchoring step.
func deliveryConv958(t *testing.T, h *feishuHub, chat, root string, g StartGroup) string {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, chat, root, "ou_a"), h.cfg.Project, chat)
	c.Root = root
	c.StartGroups = []StartGroup{g}
	markDisclosed958(h, c, g)
	deliveryAutoTopic958(h, chat, g)
	if err := h.eng.st.save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	return c.ID
}

// autoRoot958 is the dedicated auto-topic root the delivery tests bind for
// a start group's single item (#1142).
func autoRoot958(g StartGroup) string { return "om_auto_" + g.ID }

// deliveryAutoTopic958 pre-anchors the group's single item's dedicated
// auto-topic conversation. Caller holds eng.mu.
func deliveryAutoTopic958(h *feishuHub, chat string, g StartGroup) {
	issue := ""
	for _, it := range g.Items {
		if it.IssueID != "" {
			issue = it.IssueID
			break
		}
	}
	if issue == "" {
		return
	}
	auto := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, chat, autoRoot958(g), "ou_a"), h.cfg.Project, chat)
	auto.Auto, auto.IssueID, auto.Root = true, issue, autoRoot958(g)
}

// markDisclosed958 records one confirmed card disclosure per issue of the
// group in the fsRef ledger (#999): exactly the evidence the group
// delivery filter accepts for rendering the item's identity. Caller holds
// eng.mu.
func markDisclosed958(h *feishuHub, c *conversation, g StartGroup) {
	for _, it := range g.Items {
		if it.IssueID == "" {
			continue
		}
		h.eng.st.st.Refs = append(h.eng.st.st.Refs, fsRef{
			AppID: c.Bot, Project: c.Project, Chat: c.Chat, Root: c.Root,
			MsgID: "om_disclose_" + it.IssueID, Kind: fsRefCard, Author: c.Bot,
			Issue: it.IssueID, Fact: "card:disclose-test", Disclosed: true,
		})
	}
}

// TestDelivery958FeishuSingleStartSettlesOneSummary: a settled single-item
// start posts exactly one summary card into the original topic, naming the
// actual issue and PR anchor, and a repeated settlement/dispatch performs
// no second send.
func TestDelivery958FeishuSingleStartSettlesOneSummary(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "201", "closed", true, "head201"))

	g := StartGroup{ID: "sg-201", Round: "rnd-201", Revision: 3, Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "share", Title: "分享", State: protocol.DeskItemReleased, IssueID: "201"}},
		UpdatedAt: time.Unix(1700000000, 0).UTC()}
	convID := deliveryConv958(t, h, "chat958a", "om_root958a", g)

	newly := h.eng.SettleDeliveries(context.Background(), convID)
	if len(newly) != 1 || newly[0] != "sg-201" {
		t.Fatalf("settlement = %v, want [sg-201]", newly)
	}
	post := waitChan(t, fake.cards)
	if post.root != autoRoot958(g) {
		t.Fatalf("summary must land in the issue dedicated topic, got %q", post.root)
	}
	if post.uuid != replyUUID(fsDeliverySendKey(autoRoot958(g), "sg-201")) {
		t.Fatalf("summary must ride the stable delivery key: %q", post.uuid)
	}
	for _, want := range []string{"交付总结", "201", "PR 已合并"} {
		if !strings.Contains(post.cardRaw, want) {
			t.Fatalf("summary card must name %q: %s", want, post.cardRaw)
		}
	}
	// A second settlement pass settles nothing and posts nothing.
	if again := h.eng.SettleDeliveries(context.Background(), convID); len(again) != 0 {
		t.Fatalf("idempotent pass settled %v again", again)
	}
	// A direct re-dispatch of the already confirmed version is a no-op.
	h.NotifyDeliverySummary(convID, "om_root958a", "sg-201")
	fake.assertNoCard(t)
	// The slot records the confirmed provider message id and facts version.
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[convID].deliveryCardFor("sg-201")
	h.eng.mu.Unlock()
	if slot.ID != post.msgID || slot.Version == "" {
		t.Fatalf("confirmed slot not persisted: %+v (post %s)", slot, post.msgID)
	}
}

// TestDelivery958FeishuInterleavedStartsSummarizeIndependently: two starts
// on one conversation (share and login) settle independently — the share
// start ends first and is summarized once without waiting for login; the
// login start still in flight gets no summary, and is summarized only once
// its own issue ends.
func TestDelivery958FeishuInterleavedStartsSummarizeIndependently(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "301", "closed", true, "h301"))
	desk.addItem("demo", deliveryItem958("demo", "302", "running", false, ""))

	share := StartGroup{ID: "sg-share", Round: "rnd-share", Revision: 1, Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "share", Title: "分享", State: protocol.DeskItemReleased, IssueID: "301"}},
		UpdatedAt: time.Unix(1700000100, 0).UTC()}
	login := StartGroup{ID: "sg-login", Round: "rnd-login", Revision: 2, Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "login", Title: "登录", State: protocol.DeskItemReleased, IssueID: "302"}},
		UpdatedAt: time.Unix(1700000200, 0).UTC()}
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat958b", "om_root958b", "ou_a"), h.cfg.Project, "chat958b")
	c.Root = "om_root958b"
	c.StartGroups = []StartGroup{share, login}
	convID := c.ID
	markDisclosed958(h, c, share)
	markDisclosed958(h, c, login)
	deliveryAutoTopic958(h, "chat958b", share)
	deliveryAutoTopic958(h, "chat958b", login)
	_ = h.eng.st.save()
	h.eng.mu.Unlock()

	newly := h.eng.SettleDeliveries(context.Background(), convID)
	if len(newly) != 1 || newly[0] != "sg-share" {
		t.Fatalf("only the ended share start may settle, got %v", newly)
	}
	post := waitChan(t, fake.cards)
	if !strings.Contains(post.cardRaw, "301") || strings.Contains(post.cardRaw, "302") {
		t.Fatalf("the share summary must only cover the share start: %s", post.cardRaw)
	}
	fake.assertNoCard(t) // login still in flight: no summary yet

	// A partial-pass re-dispatch must not summarize the login start.
	h.NotifyDeliverySummary(convID, "om_root958b", "sg-login")
	fake.assertNoCard(t)

	// Now the login issue ends: its own summary is posted once.
	patchItem(t, desk, "demo", "302", func(it *protocol.Item) {
		it.Status = "closed"
		it.PR.Merged = true
		it.PR.Head = "h302"
	})
	newly = h.eng.SettleDeliveries(context.Background(), convID)
	if len(newly) != 1 || newly[0] != "sg-login" {
		t.Fatalf("login start must settle once its issue ends, got %v", newly)
	}
	post2 := waitChan(t, fake.cards)
	if !strings.Contains(post2.cardRaw, "302") || strings.Contains(post2.cardRaw, "301") {
		t.Fatalf("the login summary must only cover the login start: %s", post2.cardRaw)
	}
	if post2.uuid != replyUUID(fsDeliverySendKey(autoRoot958(login), "sg-login")) {
		t.Fatalf("login summary must ride its own stable key: %q", post2.uuid)
	}
	fake.assertNoCard(t)
}

// TestDelivery958FeishuLostReceiptRecoversOnceOverRestart: the first send's
// response is lost (5xx → unknown outcome). The settled facts are kept,
// the slot stays reserved, and after a restart the recovery dispatch resends
// under the SAME stable uuid key; the fake dedups on uuid, so the result is
// one delivered summary, never two.
func TestDelivery958FeishuLostReceiptRecoversOnceOverRestart(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	desk.addItem("demo", deliveryItem958("demo", "401", "closed", true, "h401"))

	g := StartGroup{ID: "sg-401", Round: "rnd-401", Revision: 1, Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "401"}},
		UpdatedAt: time.Unix(1700000300, 0).UTC()}
	convID := deliveryConv958(t, h, "chat958c", "om_root958c", g)
	fake.setRootChatID("chat958c")

	// The provider fails the first POST with 500 (outcome unknown).
	fake.setFail(true)
	if newly := h.eng.SettleDeliveries(context.Background(), convID); len(newly) != 1 {
		t.Fatalf("settle must persist the confirmed facts despite the send failure: %v", newly)
	}
	fake.assertNoCard(t)
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[convID].deliveryCardFor("sg-401")
	settled := h.eng.st.st.Convs[convID].DeliverySettles["sg-401"].Settled
	h.eng.mu.Unlock()
	if slot.ID != deliveryCardSentinel || !settled {
		t.Fatalf("lost receipt must keep the reserved slot and the settled facts: slot=%+v settled=%v", slot, settled)
	}

	// Restart: a fresh engine over the same data dir, with the fake now
	// healthy. Startup recovery re-dispatches the settled group.
	fake.setFail(false)
	h2, _ := newCardHub(t, fake, dir)
	if got := h2.eng.RecoverDeliveries(context.Background()); len(got) != 0 {
		t.Fatalf("already settled group must not re-settle on recovery: %v", got)
	}
	post := waitChan(t, fake.cards)
	if post.uuid != replyUUID(fsDeliverySendKey(autoRoot958(g), "sg-401")) {
		t.Fatalf("recovery must reuse the same stable uuid key, got %q", post.uuid)
	}
	if !strings.Contains(post.cardRaw, "401") {
		t.Fatalf("recovered summary must carry the confirmed facts: %s", post.cardRaw)
	}
	// One more recovery pass: the confirmed slot now gates the resend.
	h2.eng.RecoverDeliveries(context.Background())
	fake.assertNoCard(t)
}

// TestDelivery958FeishuWithdrawnAndCancelledFactsNotCompleted: a withdrawn
// item never counts as delivered, and a cancelled item is named as cancelled
// without claiming completion; the summary still fires once the non-withdrawn
// items ended.
func TestDelivery958FeishuWithdrawnAndCancelledFactsNotCompleted(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "501", "closed", true, "h501"))
	desk.addItem("demo", deliveryItem958("demo", "502", "cancelled", false, ""))

	g := StartGroup{ID: "sg-501", Round: "rnd-501", Revision: 4, Phase: RoundDone, UpdatedAt: time.Unix(1700000400, 0).UTC(),
		Items: []ScopeItemOutcome{
			{LocalID: "done", Title: "已交付项", State: protocol.DeskItemReleased, IssueID: "501"},
			{LocalID: "cancel", Title: "取消项", State: protocol.DeskItemReleased, IssueID: "502"},
			{LocalID: "withdrawn", Title: "撤回项", State: protocol.DeskItemPending, Withdrawn: true},
		}}
	convID := deliveryConv958(t, h, "chat958d", "om_root958d", g)

	if newly := h.eng.SettleDeliveries(context.Background(), convID); len(newly) != 1 {
		t.Fatalf("cancelled is a confirmed end; settlement = %v", newly)
	}
	// A multi-item group delivers no Feishu summary (#1142): its private
	// facts stay out of every issue topic; the rendering lives on the Web
	// side, which reads the same engine renderer.
	fake.assertNoCard(t)
	_, _ = h.eng.DeliverDeliverySummary(convID, "sg-501")
	rendered, _ := h.eng.DeliverDeliverySummary(convID, "sg-501")
	raw := rendered.Text
	for _, want := range []string{"已取消，不计入本次交付", "已撤回，不计入本次交付", "501"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("summary must state %q: %s", want, raw)
		}
	}
	if strings.Contains(raw, "502：已完成") {
		t.Fatalf("a cancelled item must never read as completed: %s", raw)
	}
}

// TestDelivery958FeishuDeploymentNeverInferred: a merged PR is summarized as
// merged with deployment explicitly unknown; the text never claims it is
// live.
func TestDelivery958FeishuDeploymentNeverInferred(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "601", "closed", true, "h601"))

	g := StartGroup{ID: "sg-601", Round: "rnd-601", Revision: 1, Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "601"}},
		UpdatedAt: time.Unix(1700000500, 0).UTC()}
	convID := deliveryConv958(t, h, "chat958e", "om_root958e", g)
	h.eng.SettleDeliveries(context.Background(), convID)
	post := waitChan(t, fake.cards)
	if !strings.Contains(post.cardRaw, "已完成（PR 已合并）") {
		t.Fatalf("a merged PR must read as merged: %s", post.cardRaw)
	}
	// Deployment is never inferred: no wording may claim the change is live
	// or deployed, and without deployment facts the renderer keeps the
	// conservative "not confirmed to have entered the target branch" wording.
	for _, live := range []string{"已上线", "已部署", "线上可"} {
		if strings.Contains(post.cardRaw, live) {
			t.Fatalf("a merged PR must never read as deployed (%q): %s", live, post.cardRaw)
		}
	}
}

// TestDelivery958WebDialogRendersOneSummaryPerVersion: the Web conversation
// view surfaces exactly one rendered summary per settled start group, keyed
// by its facts version; a re-dispatch or restart records no second one, and
// the existing conversation endpoint returns it.
func TestDelivery958WebDialogRendersOneSummaryPerVersion(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "701", "closed", true, "h701"))

	g := StartGroup{ID: "sg-701", Round: "rnd-701", Revision: 2, Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "701"}},
		UpdatedAt: time.Unix(1700000600, 0).UTC()}
	convID := deliveryConv958(t, h, "chat958f", "om_root958f", g)

	h.eng.SettleDeliveries(context.Background(), convID)
	waitChan(t, fake.cards) // the Feishu consumer is also registered

	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[convID]
	list := h.eng.DeliverySummariesForView(c)
	slot := c.deliveryWebCardFor("sg-701")
	h.eng.mu.Unlock()
	if len(list) != 1 || list[0].GroupID != "sg-701" {
		t.Fatalf("web view must list exactly the settled group: %+v", list)
	}
	if !strings.Contains(list[0].Text, "701") || !strings.Contains(list[0].Text, "已完成（PR 已合并）") {
		t.Fatalf("web summary must carry the shared rendering: %s", list[0].Text)
	}
	if strings.Contains(list[0].Text, "已上线") {
		t.Fatalf("web summary must never infer deployment: %s", list[0].Text)
	}
	if slot.Version != list[0].Version || slot.Version == "" {
		t.Fatalf("web slot must record the delivered version: %+v", slot)
	}
	// A repeat delivery for the same version records nothing new.
	rendered, recorded := h.eng.DeliverDeliverySummary(convID, "sg-701")
	if recorded || rendered.Version != list[0].Version {
		t.Fatalf("unchanged version must not record again: %+v recorded=%v", rendered, recorded)
	}
	// The existing conversation endpoint returns the same summary.
	view, err := h.eng.Conversation(h.eng.st.st.Convs[convID].User, convID)
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}
	if len(view.DeliverySummaries) != 1 || view.DeliverySummaries[0].Text != list[0].Text {
		t.Fatalf("the conversation view must carry the rendered summary: %+v", view.DeliverySummaries)
	}
}

// TestDelivery958OrdinaryCompletionNotASummary: the per-issue completion
// notice/reaction path stays separate from the per-start delivery summary.
// A settled start posts one summary card under the delivery key; the
// per-issue completion path (markDone) uses its own marker and never
// produces a delivery summary card.
func TestDelivery958OrdinaryCompletionNotASummary(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	desk.addItem("demo", deliveryItem958("demo", "801", "closed", true, "h801"))

	g := StartGroup{ID: "sg-801", Round: "rnd-801", Revision: 1, Phase: RoundDone,
		Items:     []ScopeItemOutcome{{LocalID: "a", Title: "甲", State: protocol.DeskItemReleased, IssueID: "801"}},
		UpdatedAt: time.Unix(1700000700, 0).UTC()}
	convID := deliveryConv958(t, h, "chat958g", "om_root958g", g)

	h.eng.SettleDeliveries(context.Background(), convID)
	post := waitChan(t, fake.cards)
	if !strings.HasPrefix(replyUUID(fsDeliverySendKey(autoRoot958(g), "sg-801")), post.uuid[:8]) && post.uuid != replyUUID(fsDeliverySendKey(autoRoot958(g), "sg-801")) {
		t.Fatalf("delivery summary card must use the delivery key: %q", post.uuid)
	}
	if post.uuid == replyUUID(fsProgressSendKey("om_root958g", "801")) || post.uuid == replyUUID(fsProgressSendKey(autoRoot958(g), "801")) {
		t.Fatalf("delivery summary must not reuse the issue-progress key: %q", post.uuid)
	}
	// The ordinary completion reaction is a separate mechanism with its own
	// marker (bound to the root's card conversation); it emits no card and
	// never reads as a summary. The delivery summary already took its own
	// key, so the completion path cannot collapse into it. The issue is
	// associated only on its own bound card conversation, so the exact
	// conversation markDone resolves through cardConvLocked is deterministic.
	h.eng.mu.Lock()
	bound := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat958g", "om_root958g", "ou_a"), h.cfg.Project, "chat958g")
	bound.ID = "c-bound-801"
	bound.Root = "om_root958g"
	bound.IssueID = "801"
	h.eng.st.st.Convs[bound.ID] = bound
	_ = h.eng.st.save()
	h.eng.mu.Unlock()
	h.markDone("om_root958g", "801")
	h.eng.mu.Lock()
	marked := bound.DoneMarked
	h.eng.mu.Unlock()
	if marked == "" {
		t.Fatalf("the ordinary completion reaction must keep its own marker on the issue's card conversation")
	}
	// The ordinary completion is a ✅ REACTION on the original root message
	// with its own emoji identity — not a message, and never a card.
	select {
	case got := <-fake.reacts:
		id, emoji, _ := strings.Cut(got, "\x00")
		if id != "om_root958g" || emoji != "DONE" {
			t.Fatalf("ordinary completion must be a DONE reaction on the original root, got %s/%s", id, emoji)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("ordinary completion reaction never reached the original root")
	}
	fake.assertNoCard(t)
}
