package connector

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// startReadyScript marks one convergence round and answers with a question.
func startReadyScript(question string) []string {
	return []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ready","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo "$1"`, "ready", question}
}

// startCreateScript submits the contract through cv_create_issue.
func startCreateScript(args string) []string {
	return []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_create_issue","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 已按会话整理契约并提交。`, "start", args}
}

const startDraftBody = testDraftJSON // reuse the shared draft contract

// startCardButtons parses one delivered start card, requiring buttons at
// the top level of body.elements: that top-level layout is our card
// contract (action_group is not supported in schema 2.0), so any nesting
// or the action_group tag itself is a regression.
func startCardButtons(t *testing.T, raw string) map[string]cardBind {
	t.Helper()
	var doc struct {
		Body struct {
			Elements []struct {
				Tag       string `json:"tag"`
				Behaviors []struct {
					Value cardBind `json:"value"`
				} `json:"behaviors"`
				Elements []struct {
					Tag string `json:"tag"`
				} `json:"elements"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("start card json: %v", err)
	}
	out := map[string]cardBind{}
	for _, el := range doc.Body.Elements {
		if el.Tag == "action_group" || len(el.Elements) > 0 {
			t.Fatalf("schema 2.0 start card must not nest buttons in an action_group: %s", raw)
		}
		if el.Tag == "button" && len(el.Behaviors) == 1 {
			out[el.Behaviors[0].Value.Action] = el.Behaviors[0].Value
		}
	}
	return out
}

// A converged Feishu discussion round sends the round-bound「开始开发」card;
// only the original proposer's click creates, exactly once, and stale or
// replayed clicks never write.
func TestStartCardFeishuLifecycle(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "", false)
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root1",
		Who:  fsIdentity(fsChatGrp, "oc_g", "om_root1", "ou_a"),
		User: "ou_a", MsgID: "m1", Text: "修复登录超时", Project: "demo"})
	if got := waitChan(t, fake.replies); got == "" {
		t.Fatal("expected the discussion reply text")
	}
	p := waitChan(t, fake.cards)
	buttons := startCardButtons(t, p.cardRaw)
	b, ok := buttons["start"]
	if !ok || b.Sig == "" || b.Issue != "" || b.Status != "" || b.Round == "" || b.Root != "om_root1" || b.Project != "demo" {
		t.Fatalf("start button must bind the round token only: %+v", b)
	}
	// The stable round-bound send key: the provider's uuid dedup collapses
	// any replayed delivery of this same round onto this exact card.
	if p.root != "om_root1" || p.uuid != replyUUID("feishu-start-"+b.Round) {
		t.Fatalf("start card must go to the original topic under the round key: %+v", p)
	}
	if !b.verify("card-secret") {
		t.Fatal("start button signature must verify")
	}
	h.eng.mu.Lock()
	var live *string
	for _, conv := range h.eng.st.st.Convs {
		if conv.Root == "om_root1" && conv.Project == "demo" && conv.IssueID == "" {
			s := conv.DevRound
			live = &s
		}
	}
	h.eng.mu.Unlock()
	if live == nil || *live == "" || *live != b.Round {
		t.Fatalf("card round must match the live conversation token: card=%q view=%v", b.Round, live)
	}
	click := func(id, msgID, openID string, bind cardBind) *larkcallback.CardActionTriggerResponse {
		return h.handleCardAction(cardEvent(t, id, "cli_card", "oc_g", msgID, openID, bindMap(t, bind), nil))
	}
	// A whitelisted non-proposer is refused without any write.
	if resp := click("ev-n0", p.msgID, "ou_b", b); !wantToast(resp, "error", "仅原提出人") {
		t.Fatalf("non-proposer must be refused: %+v", resp)
	}
	// A properly signed but forged round token is expired at run time.
	forged := cardBind{App: "cli_card", Project: "demo", Root: "om_root1", Round: "forged", Action: "start"}.signed("card-secret")
	if resp := click("ev-n1", "om_cardf", "ou_a", forged); !wantToast(resp, "success", "已受理") {
		t.Fatalf("forged round click accepted inline: %+v", resp)
	}
	res := waitChan(t, fake.patches)
	if !strings.Contains(res.cardRaw, "未执行") || !strings.Contains(res.cardRaw, "已过期") {
		t.Fatalf("forged round must patch an expired refusal: %+v", res)
	}
	if len(desk.created) != 0 {
		t.Fatalf("refused clicks must not create: %+v", desk.created)
	}
	// The proposer's valid click runs the authorized round once.
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	if resp := click("ev-y1", p.msgID, "ou_a", b); !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer click must be accepted: %+v", resp)
	}
	done := waitChan(t, fake.patches)
	if !strings.Contains(done.cardRaw, "已建单 #") ||
		!strings.Contains(done.cardRaw, "https://example.test/demo/issues/1") ||
		!strings.Contains(done.cardRaw, "等待 Team 领取") {
		t.Fatalf("success card must carry the issue link and actual status: %+v", done)
	}
	if len(desk.created) != 1 {
		t.Fatalf("exactly one issue expected, got %+v", desk.created)
	}
	// The confirmed success patch re-binds the pre-issue card ref to the
	// actually created issue (#954); waiting for it also drains the
	// callback worker before the temp directory cleanup runs.
	if ref := waitCardRef(t, h.eng, p.msgID, desk.created[0].ID); ref.Fact != "start" {
		t.Fatalf("re-bound ref must keep the start fact: %+v", ref)
	}
	// A replayed callback (same event id and card message) never executes twice.
	click("ev-y1", p.msgID, "ou_a", b)
	// A second click on the stale card (fresh event id) is refused because
	// the round token was consumed by the create.
	if resp := click("ev-y2", p.msgID, "ou_a", b); resp.Toast == nil {
		t.Fatalf("stale card click must be refused: %+v", resp)
	}
	select {
	case p := <-fake.patches:
		t.Fatalf("stale card click must not patch: %+v", p)
	case <-time.After(120 * time.Millisecond):
	}
	if len(desk.created) != 1 {
		t.Fatalf("stale click must not create a second issue: %+v", desk.created)
	}
}

// A new user message invalidates the round: the discussion continues without
// a new start card, and a click on the old card is refused without a write.
func TestStartCardInvalidatedByNewMessage(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, []string{"/bin/sh", "-c", `cat >/dev/null
n=$(cat "$1" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$1"
if [ "$n" = 1 ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ready","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  echo 范围已经清楚了。
else
  printf '%s' "还差一点，失败时返回什么？"
fi`, "counter", t.TempDir() + "/calls"})
	who := fsIdentity(fsChatGrp, "oc_g", "om_root2", "ou_a")
	bindConv(t, h, "oc_g", "om_root2", "ou_a", "", false)
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root2", Who: who, User: "ou_a", MsgID: "m1", Text: "修复登录超时", Project: "demo"})
	<-fake.replies
	p := waitChan(t, fake.cards)
	b := startCardButtons(t, p.cardRaw)["start"]
	if b.Round == "" {
		t.Fatalf("expected a bound round token: %+v", b)
	}
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root2", Who: who, User: "ou_a", MsgID: "m2", Text: "补充：失败时返回什么", Project: "demo"})
	<-fake.replies
	// The post-round reconcile invalidated the recorded entry in place
	// (#957): the token it carried is no longer the valid one.
	if res := fake.waitPatch(t, p.msgID); !strings.Contains(res, "已失效") {
		t.Fatalf("old entry must be invalidated in place: %s", res)
	}
	select {
	case extra := <-fake.cards:
		t.Fatalf("unconverged round must not send a start card: %+v", extra)
	case <-time.After(120 * time.Millisecond):
	}
	// The old card's token no longer matches the conversation.
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	if resp := h.handleCardAction(cardEvent(t, "ev-x1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale click accept: %+v", resp)
	}
	res := waitChan(t, fake.patches)
	if !strings.Contains(res.cardRaw, "已过期") {
		t.Fatalf("stale token must be refused as expired: %+v", res)
	}
	if len(desk.created) != 0 {
		t.Fatalf("stale click must not create: %+v", desk.created)
	}
}

// The Web Console entry: convergence renders through the API, the click
// creates exactly once, and foreign or stale clicks are refused with clear
// statuses.
func TestStartViaWebConsole(t *testing.T) {
	desk := newMockDesk()
	cfg := testIntake(t, startReadyScript("范围已经清楚了。"))
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "vtok", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "修复登录超时"})
	res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("talk: %d %s", res.StatusCode, raw)
	}
	var turn Turn
	if err := json.Unmarshal(raw, &turn); err != nil || !turn.ReadyToDevelop || turn.DevRound == "" {
		t.Fatalf("ready turn: %s %v", raw, err)
	}
	// The refreshed conversation view still carries the valid token so the
	// button survives a reload.
	var view ConvView
	if res, raw = c.do("GET", "/api/conversations/"+turn.ConversationID, "", "", "alice"); res.StatusCode != 200 || json.Unmarshal(raw, &view) != nil || view.DevRound != turn.DevRound {
		t.Fatalf("view token: %d %s", res.StatusCode, raw)
	}
	startBody := func(round, conv string) string {
		b, _ := json.Marshal(map[string]any{"conversation_id": conv, "round": round})
		return string(b)
	}
	// Missing fields are input errors.
	if res, _ = c.do("POST", "/api/conversations/start", "application/json", "{}", "alice"); res.StatusCode != 400 {
		t.Fatalf("empty start must 400, got %d", res.StatusCode)
	}
	// A foreign user is refused.
	if res, _ = c.do("POST", "/api/conversations/start", "application/json", startBody(turn.DevRound, turn.ConversationID), "bob"); res.StatusCode != 403 {
		t.Fatalf("foreign start must 403, got %d", res.StatusCode)
	}
	// A forged round token is expired.
	if res, raw = c.do("POST", "/api/conversations/start", "application/json", startBody("forged", turn.ConversationID), "alice"); res.StatusCode != 409 || !strings.Contains(string(raw), "已过期") {
		t.Fatalf("forged round must 409 expired: %d %s", res.StatusCode, raw)
	}
	if len(desk.created) != 0 {
		t.Fatalf("refused starts must not create: %+v", desk.created)
	}
	// The real click swaps in the create round and succeeds once. The
	// engine owns the live intake endpoint, so the swap must land there.
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	if res, raw = c.do("POST", "/api/conversations/start", "application/json", startBody(turn.DevRound, turn.ConversationID), "alice"); res.StatusCode != 200 {
		t.Fatalf("start: %d %s", res.StatusCode, raw)
	}
	var done Turn
	if err := json.Unmarshal(raw, &done); err != nil || done.Item == nil || done.Item.Issue.ID == "" {
		t.Fatalf("created turn: %s %v", raw, err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("exactly one create expected: %+v", desk.created)
	}
	// A duplicate click on the consumed entry is refused as expired and
	// never writes again.
	if res, raw = c.do("POST", "/api/conversations/start", "application/json", startBody(turn.DevRound, turn.ConversationID), "alice"); res.StatusCode != 409 || !strings.Contains(string(raw), "已过期") {
		t.Fatalf("duplicate click must be refused as expired: %d %s", res.StatusCode, raw)
	}
	if len(desk.created) != 1 {
		t.Fatalf("duplicate click must not create: %+v", desk.created)
	}
}

// A Feishu click whose create fails shows a red, redacted refusal card, keeps
// the round token alive, and a retry on the same card creates exactly once.
func TestStartCardCreateFailureThenRetry(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	bindConv(t, h, "oc_g", "om_root3", "ou_a", "", false)
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root3",
		Who:  fsIdentity(fsChatGrp, "oc_g", "om_root3", "ou_a"),
		User: "ou_a", MsgID: "m1", Text: "修复登录超时", Project: "demo"})
	<-fake.replies
	p1 := waitChan(t, fake.cards)
	b := startCardButtons(t, p1.cardRaw)["start"]
	if b.Round == "" {
		t.Fatalf("expected a bound round token: %+v", b)
	}
	click := func(id, card string, bind cardBind) *larkcallback.CardActionTriggerResponse {
		return h.handleCardAction(cardEvent(t, id, "cli_card", "oc_g", card, "ou_a", bindMap(t, bind), nil))
	}
	// The create round itself fails; the token stays bound for a retry.
	h.eng.cfg.setModel(t, []string{"/bin/sh", "-c", "exit 23"})
	if resp := click("ev-f1", p1.msgID, b); !wantToast(resp, "success", "已受理") {
		t.Fatalf("failed click still accepts inline: %+v", resp)
	}
	res := waitChan(t, fake.patches)
	if !strings.Contains(res.cardRaw, "开工入口未执行") || strings.Contains(res.cardRaw, "s3cret") {
		t.Fatalf("failure must show a redacted refusal card: %+v", res)
	}
	if !strings.Contains(res.cardRaw, "本次未创建 Issue") || !strings.Contains(res.cardRaw, "新的「开始开发」入口") {
		t.Fatalf("failure guidance must match reality: no issue and a fresh entry via the topic: %+v", res)
	}
	if strings.Contains(res.cardRaw, "查询最新进度") {
		t.Fatalf("failure guidance must not point at ticket progress: %+v", res)
	}
	if len(desk.created) != 0 {
		t.Fatalf("failed click must not create: %+v", desk.created)
	}
	// The authorization survives the failure so a retry can create.
	h.eng.mu.Lock()
	var live string
	var pending bool
	for _, cc := range h.eng.st.st.Convs {
		if cc.Root == "om_root3" {
			live, pending = cc.DevRound, cc.Pending != nil
		}
	}
	h.eng.mu.Unlock()
	if live != b.Round {
		t.Fatalf("failed round token must stay bound: card=%q live=%q", b.Round, live)
	}
	if pending {
		t.Fatal("a failed round (no create attempted) must not leave a pending journal")
	}
	// The original card cannot carry the retry: its buttons were replaced
	// by the refusal card and its message id is consumed by dedup.
	if resp := click("ev-f1r", p1.msgID, b); !wantToast(resp, "error", "该卡片操作已提交过") {
		t.Fatalf("same-card retry must be deduped: %+v", resp)
	}
	if len(desk.created) != 0 {
		t.Fatalf("deduped retry must not create: %+v", desk.created)
	}
	// The real recovery path: the user continues the conversation in the
	// original topic; a converged round delivers a fresh card through the
	// product send path, with its own platform-assigned message id and a
	// new round token.
	h.eng.cfg.setModel(t, startReadyScript("清楚了，可以开工。"))
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root3",
		Who:  fsIdentity(fsChatGrp, "oc_g", "om_root3", "ou_a"),
		User: "ou_a", MsgID: "m2", Text: "补充一个细节", Project: "demo"})
	<-fake.replies
	p2 := waitChan(t, fake.cards)
	b2 := startCardButtons(t, p2.cardRaw)["start"]
	if b2.Round == "" || b2.Round == b.Round {
		t.Fatalf("the fresh card must carry a new round token: old=%q new=%+v", b.Round, b2)
	}
	// The fresh entry rides its own round-bound key — never the previous
	// round's key, so it can never be deduped onto the old card.
	if p2.uuid == replyUUID("feishu-start-"+b.Round) || p2.uuid != replyUUID("feishu-start-"+b2.Round) {
		t.Fatalf("the new entry must be a freshly delivered card under its own round key: %+v", p2)
	}
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	if resp := click("ev-f2", p2.msgID, b2); !wantToast(resp, "success", "已受理") {
		t.Fatalf("retry click on the delivered card accepted: %+v", resp)
	}
	done := waitChan(t, fake.patches)
	if !strings.Contains(done.cardRaw, "已建单 #") ||
		!strings.Contains(done.cardRaw, "https://example.test/demo/issues/1") ||
		!strings.Contains(done.cardRaw, "等待 Team 领取") {
		t.Fatalf("retry must patch a success card with link and status: %+v", done)
	}
	if done.root != p2.msgID {
		t.Fatalf("success must patch the delivered card: patch=%q card=%q", done.root, p2.msgID)
	}
	if len(desk.created) != 1 {
		t.Fatalf("retry must create exactly once: %+v", desk.created)
	}
	// Drain the async callback worker: its trailing fsRef/save writes into
	// the store must never race the managed TempDir cleanup (t.TempDir
	// RemoveAll saw files appear mid-delete). The busy/confirming states
	// only cover the engine turn, not runCardAction's return; idle() now
	// includes the card-action goroutine itself, so this proves the
	// callback has fully finished instead of approximating it.
	for deadline := time.Now().Add(5 * time.Second); !h.idle(); {
		if time.Now().After(deadline) {
			t.Fatalf("callback worker never settled: %d in flight", h.inflight.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The Web Console surfaces a create failure as an error response, keeps the
// same round token valid, and a retry with it creates exactly once.
func TestStartViaWebConsoleFailureThenRetry(t *testing.T) {
	desk := newMockDesk()
	cfg := testIntake(t, startReadyScript("范围已经清楚了。"))
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "vtok", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "修复登录超时"})
	if res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice"); res.StatusCode != 200 {
		t.Fatalf("talk: %d %s", res.StatusCode, raw)
	} else {
		var turn Turn
		if json.Unmarshal(raw, &turn) != nil || turn.DevRound == "" {
			t.Fatalf("ready turn: %s %v", raw, err)
		}
	}
	h.eng.mu.Lock()
	id, round := "", ""
	for cid, cc := range h.eng.st.st.Convs {
		if cc.Project == "demo" && cc.DevRound != "" {
			id, round = cid, cc.DevRound
		}
	}
	h.eng.mu.Unlock()
	startBody, _ := json.Marshal(map[string]any{"conversation_id": id, "round": round})
	// The create round itself fails; the same token still authorizes the retry.
	h.eng.cfg.setModel(t, []string{"/bin/sh", "-c", "exit 23"})
	if res, raw := c.do("POST", "/api/conversations/start", "application/json", string(startBody), "alice"); res.StatusCode == 200 {
		t.Fatalf("failed start must error, got 200 %s", raw)
	} else if strings.Contains(string(raw), "s3cret") {
		t.Fatalf("failure must stay redacted: %s", raw)
	}
	if len(desk.created) != 0 {
		t.Fatalf("failed start must not create: %+v", desk.created)
	}
	// The same token still authorizes the retry.
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	res, raw := c.do("POST", "/api/conversations/start", "application/json", string(startBody), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("retry: %d %s", res.StatusCode, raw)
	}
	var done Turn
	if json.Unmarshal(raw, &done) != nil || done.Item == nil || done.Item.Issue.ID == "" {
		t.Fatalf("retry must create: %s %v", raw, err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("retry must create exactly once: %+v", desk.created)
	}
}
