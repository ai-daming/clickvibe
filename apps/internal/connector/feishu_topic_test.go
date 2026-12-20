package connector

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// topicFake is a fake Feishu endpoint that captures top-level group sends
// (POST .../messages?receive_id_type=chat_id), in-thread replies and card
// patches, with a switchable failure mode for the top-level send.
type topicFake struct {
	mu        sync.Mutex
	seq       int
	failTop   string // "", "http500" or "nomsgid"
	tops      chan topicTop
	replies   chan fsReplyReq
	cards     chan cardPost
	patches   chan cardPost
	serverURL string
}

type topicTop struct {
	chat, uuid, text string
}

func newTopicFake() *topicFake {
	return &topicFake{tops: make(chan topicTop, 32), replies: make(chan fsReplyReq, 32), cards: make(chan cardPost, 16), patches: make(chan cardPost, 32)}
}

func (f *topicFake) setFailTop(mode string) {
	f.mu.Lock()
	f.failTop = mode
	f.mu.Unlock()
}

func (f *topicFake) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+fsTokenPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"tok-topic","expire":3600}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("receive_id_type") != "chat_id" {
			t.Errorf("top-level send without receive_id_type=chat_id: %s", r.URL.RawQuery)
		}
		var req struct {
			ReceiveID string `json:"receive_id"`
			MsgType   string `json:"msg_type"`
			Content   string `json:"content"`
			UUID      string `json:"uuid"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("top envelope: %v", err)
		}
		var obj struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(req.Content), &obj); err != nil {
			t.Errorf("top content: %v", err)
		}
		f.mu.Lock()
		fail := f.failTop
		f.mu.Unlock()
		if fail == "" {
			f.tops <- topicTop{chat: req.ReceiveID, uuid: req.UUID, text: obj.Text}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_top"}}`)
			return
		}
		if fail == "http500" {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":99991672,"msg":"boom tok-topic"}`)
			return
		}
		// nomsgid: a 200 with code 0 but no message id.
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/{id}/reply", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MsgType string `json:"msg_type"`
			Content string `json:"content"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("reply envelope: %v", err)
		}
		if req.MsgType == "interactive" {
			f.mu.Lock()
			f.seq++
			id := fmt.Sprintf("om_card_%d", f.seq)
			f.mu.Unlock()
			f.cards <- cardPost{uuid: id, root: r.PathValue("id"), cardRaw: req.Content}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
			return
		}
		var obj struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(req.Content), &obj)
		f.replies <- fsReplyReq{rootID: r.PathValue("id"), text: obj.Text}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_reply"}}`)
	})
	mux.HandleFunc("PATCH /open-apis/im/v1/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Content string `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.patches <- cardPost{root: r.PathValue("id"), cardRaw: req.Content}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0}`)
	})
	return mux
}

func (f *topicFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	f.serverURL = srv.URL
	t.Cleanup(srv.Close)
	return srv
}

func (f *topicFake) waitTop(t *testing.T) topicTop {
	t.Helper()
	select {
	case v := <-f.tops:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a top-level group message")
		return topicTop{}
	}
}

func (f *topicFake) waitReply(t *testing.T) fsReplyReq {
	t.Helper()
	select {
	case v := <-f.replies:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a Feishu reply")
		return fsReplyReq{}
	}
}

func (f *topicFake) waitCard(t *testing.T) cardPost {
	t.Helper()
	select {
	case c := <-f.cards:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a card post")
		return cardPost{}
	}
}

func (f *topicFake) waitPatch(t *testing.T, msgID string) string {
	t.Helper()
	select {
	case p := <-f.patches:
		if p.root != msgID {
			t.Fatalf("PATCH to %q, want %q", p.root, msgID)
		}
		return p.cardRaw
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a card patch")
		return ""
	}
}

func (f *topicFake) countTops() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tops)
}

func (f *topicFake) assertNoTop(t *testing.T) {
	t.Helper()
	time.Sleep(120 * time.Millisecond)
	if n := f.countTops(); n != 0 {
		t.Fatalf("unexpected top-level send (%d pending)", n)
	}
}

// topicHarness wires one socket-mode hub for group "oc_demo" against the
// fake endpoint, with a persistent data dir so a restart keeps the state.
type topicHarness struct {
	t    *testing.T
	desk *mockDesk
	fake *topicFake
	dir  string
	hub  *feishuHub
}

func newTopicHarness(t *testing.T, dir, failTop string) *topicHarness {
	t.Helper()
	fake := newTopicFake()
	fake.setFailTop(failTop)
	fake.server(t)
	h := &topicHarness{t: t, desk: newMockDesk(), fake: fake, dir: dir}
	h.start()
	return h
}

// start (re)builds the engine + hub from the persistent data dir, exactly
// like a process restart.
func (h *topicHarness) start() {
	h.t.Helper()
	cfg := Config{DataDir: h.dir}
	socket := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{
		"oc_demo": {Project: "demo", Approvers: []string{"ou_boss"}},
	}}
	hubs, err := socketRoutes(h.desk, cfg, socket, "test-secret")
	if err != nil {
		h.t.Fatal(err)
	}
	hub := hubs["oc_demo"]
	hub.cli = newPatchTestClient(h.t, h.fake.handler(h.t))
	cachePatchToken(hub.cli)
	h.hub = hub
}

func TestAutoTopicOpensOnceAndCollectsEverything(t *testing.T) {
	h := newTopicHarness(t, t.TempDir(), "")
	h.desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "604", Title: "修复登录", URL: "https://example.test/demo/issues/604"}, Status: "running"})
	it, err := h.desk.Item(t.Context(), "demo", "604")
	if err != nil {
		t.Fatal(err)
	}
	// First lifecycle notice opens the announcement topic.
	h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: "开始执行", RequestID: "evt-1"})
	top := h.fake.waitTop(t)
	if top.chat != "oc_demo" || !strings.Contains(top.text, "#604") ||
		!strings.Contains(top.text, "修复登录") || !strings.Contains(top.text, "https://example.test/demo/issues/604") {
		t.Fatalf("bad top-level message: %+v", top)
	}
	if top.uuid == "" {
		t.Fatal("top-level message carries no dedup uuid")
	}
	// The reply for the same notice lands in the new topic; a repeat notice
	// must not open a second topic.
	if got := h.fake.waitReply(t); got.rootID != "om_top" {
		t.Fatalf("reply to %q, want om_top", got.rootID)
	}
	h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: "继续执行", RequestID: "evt-2"})
	if got := h.fake.waitReply(t); got.rootID != "om_top" {
		t.Fatalf("second notice reply to %q", got.rootID)
	}
	h.fake.assertNoTop(t)

	// A member's reply inside the topic reaches the desk as a comment.
	who := fsIdentity(fsChatGrp, "oc_demo", "om_top", "ou_member")
	if _, err := h.hub.eng.TalkByFeishu(t.Context(), FeishuRef{Chat: "oc_demo", Root: "om_top", OpenID: "ou_member"}, who, "进展如何？"); err != nil {
		t.Fatal(err)
	}
	if len(h.desk.comments) != 1 {
		t.Fatalf("member reply did not reach the desk: %+v", h.desk.comments)
	}
	if c := h.desk.comments[0]; c.Role != "user" || c.Text != "进展如何？" {
		t.Fatalf("bad comment %+v", c)
	}
}

func TestAutoTopicRestartReusesBinding(t *testing.T) {
	dir := t.TempDir()
	h := newTopicHarness(t, dir, "")
	h.desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}, Status: "running"})
	it, _ := h.desk.Item(t.Context(), "demo", "7")
	h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: "开工", RequestID: "evt-1"})
	if top := h.fake.waitTop(t); top.chat != "oc_demo" {
		t.Fatalf("%+v", top)
	}
	h.fake.waitReply(t)

	// Restart with the same store: the binding survives, no second topic.
	h.start()
	h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: "重启后进展", RequestID: "evt-2"})
	if got := h.fake.waitReply(t); got.rootID != "om_top" {
		t.Fatalf("after restart reply to %q, want om_top", got.rootID)
	}
	h.fake.assertNoTop(t)
}

func TestAutoTopicConcurrentNoticesOpenOneTopic(t *testing.T) {
	h := newTopicHarness(t, t.TempDir(), "")
	h.desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "9"}, Status: "running"})
	it, _ := h.desk.Item(t.Context(), "demo", "9")
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: fmt.Sprint("并发通知", i), RequestID: fmt.Sprint("evt-", i)})
		}(i)
	}
	wg.Wait()
	// Exactly one top-level message; the rest are replies under it.
	h.fake.waitTop(t)
	h.fake.assertNoTop(t)
	for range 6 {
		if got := h.fake.waitReply(t); got.rootID != "om_top" {
			t.Fatalf("reply to %q", got.rootID)
		}
	}
}

func TestAutoTopicSendFailureLeavesNoBindingAndRetries(t *testing.T) {
	for _, mode := range []string{"http500", "nomsgid"} {
		t.Run(mode, func(t *testing.T) {
			h := newTopicHarness(t, t.TempDir(), mode)
			h.desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "8"}, Status: "running"})
			it, _ := h.desk.Item(t.Context(), "demo", "8")
			h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: "开工", RequestID: "evt-1"})
			// The failure must not write a binding and must not block.
			h.hub.eng.mu.Lock()
			broadcast := h.hub.broadcastConvLocked("demo", "8")
			var root string
			if broadcast != nil {
				root = broadcast.Root
			}
			h.hub.eng.mu.Unlock()
			if root != "" {
				t.Fatalf("dirty root binding %q after failed send", root)
			}
			h.hub.eng.mu.Lock()
			if n := len(h.hub.eng.st.st.Queue); n != 0 {
				t.Fatalf("server queue polluted: %d", n)
			}
			h.hub.eng.mu.Unlock()
			// Once the condition recovers, the next notice retries the send.
			h.fake.setFailTop("")
			h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: "恢复后进展", RequestID: "evt-2"})
			if top := h.fake.waitTop(t); top.chat != "oc_demo" {
				t.Fatalf("%+v", top)
			}
			if got := h.fake.waitReply(t); got.rootID != "om_top" {
				t.Fatalf("reply to %q", got.rootID)
			}
		})
	}
}

func TestAutoTopicCardsAndPermissions(t *testing.T) {
	socket := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{
		"oc_demo": {Project: "demo", Approvers: []string{"ou_boss"}},
	}}
	fake := newTopicFake()
	desk := newMockDesk()
	hubs, err := socketRoutes(desk, Config{}, socket, "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	h := hubs["oc_demo"]
	h.cli.base = fake.server(t).URL
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "10", Title: "审批话题"}, Status: "approval",
		PR: protocol.PR{Head: "abc"}, TargetBranch: "dev"})
	it, _ := desk.Item(t.Context(), "demo", "10")
	h.notifyIssue(it, protocol.Comment{Role: "server", Text: "等待批准", RequestID: "evt-1"})
	if top := fake.waitTop(t); !strings.Contains(top.text, "#10") {
		t.Fatalf("%+v", top)
	}
	fake.waitReply(t)
	cardMsg := waitChan(t, fake.cards)
	cardID := cardMsg.uuid
	card := cardButtons(t, cardMsg.cardRaw)

	// A group member without the approver list cannot approve.
	click := func(openID, msgID string, value map[string]any) *larkcallback.CardActionTriggerResponse {
		t.Helper()
		ev := cardEvent(t, "ev-"+openID, "app", "oc_demo", msgID, openID, value, nil)
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		res, err := socket.dispatcher(hubs).Do(t.Context(), raw)
		if err != nil {
			t.Fatal(err)
		}
		return res.(*larkcallback.CardActionTriggerResponse)
	}
	res := click("ou_member", cardID, bindMap(t, card["approve"]))
	if !wantToast(res, "error", "仅本群审批名单中的成员可以批准") {
		t.Fatalf("non-approver allowed: %+v", res)
	}
	if len(desk.acts) != 0 {
		t.Fatalf("unauthorized approve executed: %+v", desk.acts)
	}
	// An approver in the list may approve in the announcement topic.
	res = click("ou_boss", cardID, bindMap(t, card["approve"]))
	if !wantToast(res, "success", "已受理") {
		t.Fatalf("approver refused: %+v", res)
	}
	a := waitActs(t, desk, 1)[0]
	if a.Issue != "10" || a.Action != "approve" || a.Head != "abc" {
		t.Fatalf("bad action %+v", a)
	}
	if patch := fake.waitPatch(t, cardID); !strings.Contains(patch, "#10") {
		t.Fatalf("card not updated in place: %s", patch)
	}

	// Needs-input resume by any allowed member of the announcement topic.
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "11"}, Status: "needs_input"})
	it2, _ := desk.Item(t.Context(), "demo", "11")
	h.notifyIssue(it2, protocol.Comment{Role: "server", Text: "等待输入", RequestID: "evt-2"})
	fake.waitTop(t)
	fake.waitReply(t)
	cardMsg2 := waitChan(t, fake.cards)
	cardID2 := cardMsg2.uuid
	card2 := cardButtons(t, cardMsg2.cardRaw)
	res = click("ou_member", cardID2, bindMap(t, card2["resume"]))
	if !wantToast(res, "success", "已受理") {
		t.Fatalf("member resume refused: %+v", res)
	}
	if a := waitActs(t, desk, 2)[1]; a.Issue != "11" || a.Action != "resume" {
		t.Fatalf("bad action %+v", a)
	}

	// A forged signature is rejected.
	bad := h.sign(it, "om_top", "approve")
	bad.Sig = "deadbeef"
	res = click("ou_boss", cardID, func() map[string]any {
		raw, _ := json.Marshal(bad)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return m
	}())
	if !wantToast(res, "error", "卡片数据校验失败") {
		t.Fatalf("forged signature accepted: %+v", res)
	}
}

func TestOriginalTopicNeverAutoOpensBroadcast(t *testing.T) {
	h := newTopicHarness(t, t.TempDir(), "")
	h.desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}, Status: "running"})
	it, _ := h.desk.Item(t.Context(), "demo", "7")
	// Issue created from a Feishu original topic keeps that topic.
	h.hub.eng.mu.Lock()
	c := h.hub.eng.st.newConversation("feishu", fsIdentity(fsChatGrp, "oc_demo", "om_orig", "ou_a"), "demo", "oc_demo")
	c.Root, c.IssueID = "om_orig", "7"
	_ = h.hub.eng.st.save()
	h.hub.eng.mu.Unlock()
	h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: "开工", RequestID: "evt-1"})
	if got := h.fake.waitReply(t); got.rootID != "om_orig" {
		t.Fatalf("reply to %q, want om_orig", got.rootID)
	}
	h.fake.assertNoTop(t)

	// A new member repeating the same issue from a different topic never
	// subscribes that topic nor hijacks the broadcast: their words stay an
	// unbound discussion (refused here, no model configured) and the next
	// notice still goes only to the original topic.
	who := fsIdentity(fsChatGrp, "oc_demo", "om_other", "ou_b")
	if _, err := h.hub.eng.TalkByFeishu(t.Context(), FeishuRef{Chat: "oc_demo", Root: "om_other", OpenID: "ou_b"}, who, "看一下"); err == nil {
		t.Fatal("unbound topic unexpectedly accepted a discussion")
	}
	h.hub.notifyIssue(it, protocol.Comment{Role: "server", Text: "进展", RequestID: "evt-2"})
	if got := h.fake.waitReply(t); got.rootID != "om_orig" {
		t.Fatalf("reply to %q", got.rootID)
	}
	h.fake.assertNoTop(t)
}

func TestAutoTopicProgressCardFollowsAnnouncement(t *testing.T) {
	h := newTopicHarness(t, t.TempDir(), "")
	// No conversation exists: the first started tick opens the topic and
	// posts the progress card there.
	h.desk.emitProgress("demo", "12", protocol.ProgressSummary{Stage: "实现", Pulse: "写代码"}, true)
	if top := h.fake.waitTop(t); !strings.Contains(top.text, "#12") {
		t.Fatalf("%+v", top)
	}
	if c := h.fake.waitCard(t); c.root != "om_top" || c.uuid == "" {
		t.Fatalf("progress card posted to %q (id %q)", c.root, c.uuid)
	}
	h.desk.emitProgress("demo", "12", protocol.ProgressSummary{Stage: "测试"}, false)
	if p := <-h.fake.patches; p.root == "" {
		t.Fatalf("progress card update missing: %+v", p)
	}
	h.fake.assertNoTop(t)
}
