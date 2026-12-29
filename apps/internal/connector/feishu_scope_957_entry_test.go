package connector

// Genuine-entry verification for the #957 joined start (#957 × #946):
// instead of injecting receipts into pre-built conversations, every test
// here drives a real handler call — an authenticated im.message.receive_v1
// webhook through ServeHTTP, or a card.action.trigger callback through
// handleCardAction — over the local Feishu fake (cardFake) and the
// authorized local Desk harness (scopeHost, the #955-faithful fake with
// request-id dedupe and fail-closed release). The scope carries the #946
// shape: two items where the second depends on the first, so a genuine
// start must persist accurate per-item results (real issue IDs, preserved
// DependsOn, released ignore labels) and deliver exactly one「开工进度」
// card, and a replayed delivery must stay safe.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// scope957Entry is the #946 shape: two items, the dependent second one.
func scope957Entry() dialog.ProposalScope {
	return dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{
		{LocalID: "alpha", RequestID: "req-alpha", Title: "甲", Body: "甲正文"},
		{LocalID: "beta", RequestID: "req-beta", Title: "乙", Body: "乙正文", DependsOn: []string{"alpha"}},
	}}
}

// newScopeHub957 is newCardHub over the authorized Desk harness: the same
// Feishu config (verification token vtok-card, allowed user ou_a) but the
// engine's desk is a scopeHost. The test sets cfg.discussFn afterwards.
func newScopeHub957(t *testing.T, h *scopeHost, fake *cardFake, dir string) *feishuHub {
	t.Helper()
	cfg := Config{
		DataDir: dir, Token: "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	cfg.Feishu = FeishuConfig{
		BaseURL: fake.server(t).URL, AppID: "cli_card", AppSecret: "card-secret", VerificationToken: "vtok-card",
		Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_a"},
	}
	eng, err := newEngine(h, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	hub := newFeishuHub(eng, cfg.Feishu)
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for !hub.idle() {
			if time.Now().After(deadline) {
				t.Logf("hub did not drain before cleanup: %d in flight, %d queued", hub.inflight.Load(), len(hub.queue))
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	return hub
}

// fsEventBody957 builds one im.message.receive_v1 envelope for the card
// hub's verification token, mirroring fsMsgBody (which pins vtok-1).
func fsEventBody957(evtID, msgID, rootID, chatID, chatType, text string) string {
	content := `{"text":` + quoteJSON957(text) + `}`
	return `{"schema":"2.0","header":{"event_id":"` + evtID + `","event_type":"im.message.receive_v1","token":"vtok-card","tenant_key":"tk"},
"event":{"sender":{"sender_id":{"open_id":"ou_a"},"sender_type":"user"},"message":{"message_id":"` + msgID + `","root_id":"` + rootID + `","parent_id":"","chat_id":"` + chatID + `","chat_type":"` + chatType + `","message_type":"text","content":` + quoteJSON957(content) + `}}}`
}

func quoteJSON957(s string) string {
	b := []byte{'"'}
	for _, r := range s {
		switch r {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		default:
			b = append(b, string(r)...)
		}
	}
	return string(append(b, '"'))
}

// postEvent957 POSTs one webhook envelope through the real ServeHTTP and
// returns the raw response body.
func postEvent957(t *testing.T, h *feishuHub, body string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/feishu/webhook", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("webhook admission: %d %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// waitIdle957 waits until the hub's own worker loop has drained all
// in-flight work (the real loop started by newFeishuHub processes the
// enqueued jobs itself).
func waitIdle957(t *testing.T, h *feishuHub) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !h.idle() {
		if time.Now().After(deadline) {
			t.Fatal("hub did not drain")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestScope957GroupWebhookAuthorizedStartReplaySafe drives a genuine group
// message whose round answers with an authorized Kept scope: the natural
// language start must execute against the live scope execution, persist one
// accurate per-start group (real issue IDs, preserved dependency, released
// ignore labels), deliver exactly one「开工进度」card plus the topic reply,
// and a replayed webhook delivery must be deduped without any write.
func TestScope957GroupWebhookAuthorizedStartReplaySafe(t *testing.T) {
	host := newScopeHost()
	fake := newCardFake()
	h := newScopeHub957(t, host, fake, t.TempDir())
	scope := scope957Entry()
	h.eng.cfg.discussFn = func(_ context.Context, _ dialog.Request) (dialog.Response, error) {
		return dialog.Response{Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &scope, Authorized: true}}, nil
	}

	// The conversation carries the durable exact scope bound to its token.
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat_e1", "om_root_e1", "ou_a"), "demo", "chat_e1")
	c.Root = "om_root_e1"
	cid := c.ID
	c.ActiveScope = &ActiveScope{Round: "rnd-e1", Scope: scope}
	c.DevRound = "rnd-e1"
	if err := h.eng.saveLocked(); err != nil {
		t.Fatalf("save: %v", err)
	}
	h.eng.mu.Unlock()

	body := fsEventBody957("evt-e1", "om_e1", "om_root_e1", "chat_e1", fsChatGrp, "就按这个直接开工")
	if out := postEvent957(t, h, body); strings.Contains(out, "dedup") {
		t.Fatalf("first delivery must not dedup: %s", out)
	}
	waitIdle957(t, h)

	// Exactly one delivered card: the per-start group card, keyed by the
	// group's own stable send key.
	card := waitChan(t, fake.cards)
	groups := h.eng.startGroupsOf(cid)
	if len(groups) != 1 {
		t.Fatalf("groups: %d", len(groups))
	}
	g := groups[0]
	if card.uuid != replyUUID(fsScopeGroupSendKey("om_root_e1", g.ID)) {
		t.Fatalf("group card must ride the stable per-group key: %+v want %q", card, replyUUID(fsScopeGroupSendKey("om_root_e1", g.ID)))
	}
	if !strings.Contains(card.cardRaw, "已建 2") || !strings.Contains(card.cardRaw, "已放行 2") {
		t.Fatalf("group card must show the accurate receipt: %s", card.cardRaw)
	}
	// The topic reply names the same facts.
	reply := waitChan(t, fake.replies)
	if !strings.Contains(reply, "新建 2") || !strings.Contains(reply, "已放行 2") {
		t.Fatalf("topic reply: %q", reply)
	}
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)

	// Persisted facts are accurate: real issue IDs, the dependency carried
	// through, ignore labels released, one submit/prepare round only.
	if g.Phase != RoundDone || g.CountCreated() != 2 || g.CountReleased() != 2 {
		t.Fatalf("group: %+v", g)
	}
	if g.Items[0].IssueID != "i-alpha" || g.Items[1].IssueID != "i-beta" {
		t.Fatalf("item issue ids: %+v", g.Items)
	}
	if len(g.Items[1].DependsOn) != 1 || g.Items[1].DependsOn[0] != "alpha" {
		t.Fatalf("dependency lost: %+v", g.Items[1])
	}
	if host.ignored("i-alpha") || host.ignored("i-beta") {
		t.Fatal("ignore labels must be released")
	}
	if host.submits != 1 || host.prepares != 1 {
		t.Fatalf("desk traffic: submits=%d prepares=%d", host.submits, host.prepares)
	}
	// A replayed webhook delivery (same event id) is deduped at admission:
	// nothing is re-enqueued, nothing re-executes, no second card.
	if out := postEvent957(t, h, body); !strings.Contains(out, "dedup") {
		t.Fatalf("replay must dedup: %s", out)
	}
	if len(h.queue) != 0 {
		t.Fatalf("replay re-enqueued %d jobs", len(h.queue))
	}
	fake.assertNoCard(t)
	if host.submits != 1 {
		t.Fatalf("replay re-submitted: submits=%d", host.submits)
	}
	if n := len(h.eng.startGroupsOf(cid)); n != 1 {
		t.Fatalf("replay appended groups: %d", n)
	}
}

// TestScope957GroupNaturalStartRetiresPriorStartCard drives the group-entry
// lifecycle the round-5 token fix pins: a converged round first delivers an
// actionable「开始开发」card; a later natural-language authorization finishes
// the scope through the real webhook handler — the completed start consumes
// the token, the previously delivered Start card is retired in place (read-
// only patch, exactly the card that was sent), and no fresh actionable Start
// card is sent. A stale click on the retired card cannot start another group:
// it only reports the already-completed group's own receipts.
func TestScope957GroupNaturalStartRetiresPriorStartCard(t *testing.T) {
	host := newScopeHost()
	fake := newCardFake()
	h := newScopeHub957(t, host, fake, t.TempDir())
	scope := scope957Entry()
	authorized := false
	h.eng.cfg.discussFn = func(_ context.Context, _ dialog.Request) (dialog.Response, error) {
		if !authorized {
			out := dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &scope}
			return dialog.Response{Ready: true, Question: "范围已确认，可开工。", Scope: &out}, nil
		}
		out := dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &scope, Authorized: true}
		return dialog.Response{Scope: &out}, nil
	}

	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat_e3", "om_root_e3", "ou_a"), "demo", "chat_e3")
	c.Root = "om_root_e3"
	cid := c.ID
	c.ActiveScope = &ActiveScope{Round: "rnd-e3", Scope: scope}
	c.DevRound = "rnd-e3"
	if err := h.eng.saveLocked(); err != nil {
		t.Fatalf("save: %v", err)
	}
	h.eng.mu.Unlock()

	// Round 1: an ordinary converged (unauthorized) round delivers the
	// actionable round-bound「开始开发」card and records its confirmed slot.
	postEvent957(t, h, fsEventBody957("evt-e3-conv", "om_e3_conv", "om_root_e3", "chat_e3", fsChatGrp, "可以开工了吗"))
	waitIdle957(t, h)
	start := waitChan(t, fake.cards)
	if start.uuid != replyUUID("feishu-start-rnd-e3") {
		t.Fatalf("start card must ride the round-bound key: %+v", start)
	}
	binds := startCardButtons(t, start.cardRaw)
	b, ok := binds["start"]
	if !ok || b.Round != "rnd-e3" {
		t.Fatalf("start bind: %+v", binds)
	}
	h.eng.mu.Lock()
	slot := h.eng.st.st.Convs[cid].StartCard
	h.eng.mu.Unlock()
	if slot == nil || slot.Round != "rnd-e3" || slot.ID != start.msgID {
		t.Fatalf("confirmed start card slot: %+v want round rnd-e3 on %q", slot, start.msgID)
	}
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
	// Round 1's ordinary converged reply.
	if r := waitChan(t, fake.replies); !strings.Contains(r, "范围已确认") {
		t.Fatalf("round-1 reply: %q", r)
	}

	// Round 2: natural-language authorization executes the scope through the
	// live path. The token is consumed (no fresh Start card), the previously
	// delivered Start card is retired in place, and one accurate per-start
	// group card goes out under the stable per-group key.
	authorized = true
	postEvent957(t, h, fsEventBody957("evt-e3-start", "om_e3_start", "om_root_e3", "chat_e3", fsChatGrp, "就按这个直接开工"))
	waitIdle957(t, h)

	// The old Start card is patched read-only on its own message id.
	retire := waitChan(t, fake.patches)
	if retire.root != start.msgID || !strings.Contains(retire.cardRaw, "入口已失效") {
		t.Fatalf("prior start card must be retired in place: %+v %s", retire, retire.cardRaw)
	}
	// Exactly one group card with the accurate completed receipt.
	gcard := waitChan(t, fake.cards)
	groups := h.eng.startGroupsOf(cid)
	if len(groups) != 1 {
		t.Fatalf("groups: %d", len(groups))
	}
	g := groups[0]
	if gcard.uuid != replyUUID(fsScopeGroupSendKey("om_root_e3", g.ID)) {
		t.Fatalf("group card must ride the stable per-group key: %+v", gcard)
	}
	if !strings.Contains(gcard.cardRaw, "已建 2") || !strings.Contains(gcard.cardRaw, "已放行 2") {
		t.Fatalf("group card must show the completed receipt: %s", gcard.cardRaw)
	}
	reply := waitChan(t, fake.replies)
	if !strings.Contains(reply, "新建 2") {
		t.Fatalf("topic reply: %q", reply)
	}
	// No fresh actionable Start card: the completed round consumed the token.
	fake.assertNoCard(t)
	h.eng.mu.Lock()
	dev, sc := h.eng.st.st.Convs[cid].DevRound, h.eng.st.st.Convs[cid].StartCard
	h.eng.mu.Unlock()
	if dev != "" || sc != nil {
		t.Fatalf("completed natural start must consume the token and its slot: dev=%q slot=%+v", dev, sc)
	}
	if g.Phase != RoundDone || g.CountReleased() != 2 || g.Items[1].IssueID != "i-beta" {
		t.Fatalf("completed group: %+v", g)
	}
	host.mu.Lock()
	submits := host.submits
	host.mu.Unlock()
	if submits != 1 {
		t.Fatalf("desk traffic: submits=%d", submits)
	}

	// A stale click on the retired card cannot start another group: the
	// expired round is refused before any engine write, the clicked card is
	// patched with its own round's group receipts, and nothing new goes out.
	ev := cardEvent(t, "evt-e3-stale", h.cfg.AppID, "chat_e3", start.msgID, "ou_a", bindMap(t, b), nil)
	if resp := h.handleCardAction(ev); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale callback acceptance: %+v", resp)
	}
	stale := waitChan(t, fake.patches)
	if stale.root != start.msgID || !strings.Contains(stale.cardRaw, "开工完成") {
		t.Fatalf("stale click must patch the clicked card only: %+v %s", stale, stale.cardRaw)
	}
	// The completed round's terminal fact wins: the receipt shows the actual
	// counts and no resume hint — never a partial-failure card telling the
	// user to resume work that is already complete.
	if !strings.Contains(stale.cardRaw, "已建 2") || !strings.Contains(stale.cardRaw, "已放行 2") ||
		strings.Contains(stale.cardRaw, "开工部分完成") || strings.Contains(stale.cardRaw, "继续发送消息") {
		t.Fatalf("stale click must show the truthful completed receipt without a retry hint: %s", stale.cardRaw)
	}
	fake.assertNoCard(t)
	if n := len(h.eng.startGroupsOf(cid)); n != 1 {
		t.Fatalf("stale click appended groups: %d", n)
	}
	host.mu.Lock()
	submits = host.submits
	host.mu.Unlock()
	if submits != 1 {
		t.Fatalf("stale click re-submitted: %d", submits)
	}
	if host.ignored("i-alpha") || host.ignored("i-beta") {
		t.Fatal("stale click must not re-write released labels")
	}
}

// TestScope957DMCallbackStartPartialReplayResume drives a genuine DM「开始开发」
// card callback: the start card is delivered through the real process path,
// the click runs through handleCardAction, the dependent second item fails
// (unknown outcome) so the persisted group and both cards show the real
// partial receipt, a replayed identical callback is refused by dedup, and a
// genuine resume click recovers the same group in place without duplicates.
func TestScope957DMCallbackStartPartialReplayResume(t *testing.T) {
	host := newScopeHost()
	fake := newCardFake()
	h := newScopeHub957(t, host, fake, t.TempDir())
	scope := scope957Entry()
	kept := func(_ context.Context, _ dialog.Request) (dialog.Response, error) {
		return dialog.Response{Ready: true, Question: "范围已确认，可开工。", Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &scope}}, nil
	}
	h.eng.cfg.discussFn = kept

	// DM conversation with the durable scope bound to its token.
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatP2P, "oc_dm_e2", "om_dm_root", "ou_a"), "demo", "oc_dm_e2")
	c.Root = "om_dm_root"
	cid := c.ID
	c.ActiveScope = &ActiveScope{Round: "rnd-e2", Scope: scope}
	c.DevRound = "rnd-e2"
	if err := h.eng.saveLocked(); err != nil {
		t.Fatalf("save: %v", err)
	}
	h.eng.mu.Unlock()

	// A genuine converged round delivers the round-bound「开始开发」card.
	postEvent957(t, h, fsEventBody957("evt-e2-conv", "om_e2_conv", "om_dm_root", "oc_dm_e2", fsChatP2P, "可以开工了吗"))
	waitIdle957(t, h)
	card := waitChan(t, fake.cards)
	if card.uuid != replyUUID("feishu-start-rnd-e2") {
		t.Fatalf("start card must ride the round-bound key: %+v", card)
	}
	binds := startCardButtons(t, card.cardRaw)
	b, ok := binds["start"]
	if !ok || b.Round != "rnd-e2" {
		t.Fatalf("start bind: %+v", binds)
	}

	// The dependent second item fails with an unknown outcome.
	host.mu.Lock()
	host.createErrOn = "beta"
	host.mu.Unlock()

	// Genuine callback through handleCardAction: acceptance toast, then the
	// partial「开工进度」card, then the clicked card's real partial receipt.
	ev := cardEvent(t, "evt-e2-click", h.cfg.AppID, "oc_dm_e2", card.msgID, "ou_a", bindMap(t, b), nil)
	if resp := h.handleCardAction(ev); !wantToast(resp, "success", "已受理") {
		t.Fatalf("callback must be accepted: %+v", resp)
	}
	gcard := waitChan(t, fake.cards)
	groups := h.eng.startGroupsOf(cid)
	if len(groups) != 1 {
		t.Fatalf("groups: %d", len(groups))
	}
	g := groups[0]
	if gcard.uuid != replyUUID(fsScopeGroupSendKey("om_dm_root", g.ID)) {
		t.Fatalf("group card key: %+v", gcard)
	}
	if !strings.Contains(gcard.cardRaw, "已建 1") || !strings.Contains(gcard.cardRaw, "待开工 1") {
		t.Fatalf("partial group card must show actual receipts: %s", gcard.cardRaw)
	}
	clickPatch := waitChan(t, fake.patches)
	if clickPatch.root != card.msgID || !strings.Contains(clickPatch.cardRaw, "部分结果已确认：已建 1") {
		t.Fatalf("clicked card must show the real partial receipt: %+v %s", clickPatch, clickPatch.cardRaw)
	}
	// Persisted partial group: alpha created (still ignored), beta absent.
	if g.Phase != RoundRunning || g.CountCreated() != 1 || g.CountReleased() != 0 {
		t.Fatalf("partial group: %+v", g)
	}
	if !host.ignored(g.Items[0].IssueID) {
		t.Fatal("interrupted item must keep its ignore label")
	}

	// A replayed identical callback is refused by dedup: no second start.
	if resp := h.handleCardAction(ev); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("replay must be refused: %+v", resp)
	}
	host.mu.Lock()
	submits := host.submits
	host.mu.Unlock()
	if submits != 1 {
		t.Fatalf("replay re-submitted: %d", submits)
	}
	fake.assertNoCard(t)

	// Genuine resume: a follow-up round keeps the token and delivers a fresh
	// entry; the click reconciles by facts (no resubmit) and completes the
	// same group, patched in place — no duplicate issue for beta.
	host.mu.Lock()
	host.createErrOn = ""
	host.mu.Unlock()
	postEvent957(t, h, fsEventBody957("evt-e2-resume", "om_e2_resume", "om_dm_root", "oc_dm_e2", fsChatP2P, "继续，把剩下的做完"))
	waitIdle957(t, h)
	card2 := waitChan(t, fake.cards)
	binds2 := startCardButtons(t, card2.cardRaw)
	b2, ok := binds2["start"]
	if !ok || b2.Round != "rnd-e2" {
		t.Fatalf("resume bind: %+v", binds2)
	}
	ev2 := cardEvent(t, "evt-e2-click2", h.cfg.AppID, "oc_dm_e2", card2.msgID, "ou_a", bindMap(t, b2), nil)
	if resp := h.handleCardAction(ev2); !wantToast(resp, "success", "已受理") {
		t.Fatalf("resume callback: %+v", resp)
	}
	// The same group's card is patched in place to the completed receipt.
	gpatch := waitChan(t, fake.patches)
	if gpatch.root != gcard.msgID || !strings.Contains(gpatch.cardRaw, "已放行 2") {
		t.Fatalf("group card must be patched in place: %+v %s", gpatch, gpatch.cardRaw)
	}
	donePatch := waitChan(t, fake.patches)
	if donePatch.root != card2.msgID || !strings.Contains(donePatch.cardRaw, "开工完成") {
		t.Fatalf("resume click card: %+v %s", donePatch, donePatch.cardRaw)
	}
	host.mu.Lock()
	submits, prepares, nReq := host.submits, host.prepares, len(host.byReq)
	host.mu.Unlock()
	if submits != 1 || prepares != 2 {
		t.Fatalf("resume desk traffic: submits=%d prepares=%d", submits, prepares)
	}
	if nReq != 2 {
		t.Fatalf("beta must adopt the same request id, got %d requests", nReq)
	}
	groups = h.eng.startGroupsOf(cid)
	if len(groups) != 1 || groups[0].Phase != RoundDone || groups[0].CountReleased() != 2 {
		t.Fatalf("resumed group: %+v", groups)
	}
	if host.ignored("i-alpha") || host.ignored("i-beta") {
		t.Fatal("resume must release both ignore labels")
	}
}
