package connector

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

type notifyDesk struct {
	*mockDesk
	send func(protocol.Item, protocol.Comment)
}

func (d *notifyDesk) OnIssueMessage(fn func(protocol.Item, protocol.Comment)) { d.send = fn }

func TestLeadNotifiesDedicatedTopicNotDemandTopic(t *testing.T) {
	f := newFakeFeishu("secret")
	cfg := FeishuConfig{AppID: "test", AppSecret: f.secret, VerificationToken: "token", BaseURL: f.server(t).URL, AllowedUsers: []string{"uid"}, Project: "demo"}
	d := &notifyDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, Config{Feishu: cfg})
	if err != nil {
		t.Fatal(err)
	}
	newFeishuHub(e, cfg)
	if d.send == nil {
		t.Fatal("Lead comments are not connected to Feishu")
	}
	// Demand topics bound to issues keep the weak association (#1142) but
	// never receive execution notices: the original binding, its reused
	// continuation (#999), another issue's topic and a removed sender's
	// topic all stay silent.
	for _, root := range []string{"original", "reused"} {
		c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", root, "uid"), "group", root)
		c.IssueID = "7"
		c.Reused = root == "reused"
	}
	other := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "other", "uid"), "group", "other")
	other.IssueID = "8"
	removed := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "removed", "no-longer-allowed"), "group", "removed")
	removed.IssueID = "7"
	msg := protocol.Comment{Role: "lead", RequestID: "turn", Text: strings.Repeat("问", fsMaxReply) + "末尾"}
	it := protocol.Item{Project: "other", Issue: protocol.Issue{ID: "7"}, Status: "running"}
	d.send(it, msg)
	it.Project = "demo"
	d.send(it, msg)
	// The first notice of the issue anchors exactly one dedicated auto topic
	// in the demand topic's group (#1142) and the notice gathers there.
	rootRec := f.waitRoot(t)
	if rootRec.chat != "group" || !strings.Contains(rootRec.text, "#7") || !strings.Contains(rootRec.text, "已开工") {
		t.Fatalf("root %+v", rootRec)
	}
	// The oversized notice splits into fsMaxReply-rune chunks: both chunks
	// gather on the dedicated topic (root om_root), never on a demand topic.
	a, b := f.waitReply(t), f.waitReply(t)
	if a.rootID != "om_root" || b.rootID != "om_root" ||
		!strings.Contains(a.text+b.text, msg.Text) || len(f.replies) != 0 {
		t.Fatal(a.rootID, b.rootID, len(f.replies))
	}
	select {
	case r := <-f.roots:
		t.Fatalf("a second topic was anchored: %+v", r)
	default:
	}
	d.send(it, protocol.Comment{Role: "server", Text: "开始干活了", RequestID: "event"})
	// The server receipt gathers on the same dedicated topic, never on a
	// demand topic.
	if got := f.waitReply(t); got.rootID != "om_root" || got.text != "开始干活了" {
		t.Fatal(got)
	}
}

func TestNoticesPrivateToOriginalWebConversation(t *testing.T) {
	d := &notifyDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, Config{})
	if err != nil {
		t.Fatal(err)
	}
	orig := e.lockedConversation("", "demo", "alice", "", "")
	orig.IssueID = "7"
	other := e.st.newConversation("development", "bob", "demo", "")
	other.IssueID = "7"
	dup := e.lockedConversation("", "demo", "lucy", "", "")
	dup.IssueID = "7"
	dup.Reused = true
	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}}
	e.notifyWeb(it, protocol.Comment{Role: "lead", Text: "不重复推送"})
	e.notifyWeb(it, protocol.Comment{Role: "server", ID: "feishu-card", Text: "只更新点过的卡片"})
	e.notifyWeb(it, protocol.Comment{Role: "server", Text: "本次执行结束"})
	// Continuation chat (#999): a reused binding of the same issue is
	// notified like the original; a foreign development conversation is not.
	if len(orig.Messages) != 1 || orig.Messages[0].Text != "本次执行结束" || len(other.Messages) != 0 || len(dup.Messages) != 1 || len(d.comments) > 0 {
		t.Fatal(orig.Messages, other.Messages, dup.Messages)
	}
}

func TestCardDeferredApprovalOnlyUpdatesOriginAfterRestart(t *testing.T) {
	d := newMockDesk()
	d.projects = []string{"demo"}
	socket := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{
		"a": {Project: "demo"}, "b": {Project: "demo"},
	}}
	cfg := Config{DataDir: t.TempDir()}
	hubs, err := socketRoutes(d, cfg, socket, "test")
	if err != nil {
		t.Fatal(err)
	}
	for chat, h := range hubs {
		bindConv(t, h, chat, "root-"+chat, "owner", "541", false)
		// #1142: the notice targets the issue's dedicated auto topic.
		h.eng.mu.Lock()
		for _, c := range h.eng.st.st.Convs {
			if c.Root == "root-"+chat {
				c.Auto = true
			}
		}
		h.eng.mu.Unlock()
		if ok, err := h.eng.accept(nil, fsDedupMid+"card-"+chat); err != nil || !ok {
			t.Fatal(err, ok)
		}
	}
	hubs, err = socketRoutes(d, cfg, socket, "test")
	if err != nil {
		t.Fatal(err)
	}
	item := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "541", Closed: true}, Status: "closed",
		PR: protocol.PR{Merged: true, URL: "https://example.org/pr/546", Head: "abc"}, TargetBranch: "release"}
	updates := make(chan string, 4)
	for chat, h := range hubs {
		h.cli = newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Content string }
			if chat != "a" || r.Method != http.MethodPatch || r.URL.Path != "/open-apis/im/v1/messages/card-a" || json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Errorf("unexpected %s %s in group %s", r.Method, r.URL.Path, chat)
			}
			updates <- body.Content
			fmt.Fprint(w, `{"code":0}`)
		}))
		cachePatchToken(h.cli)
		h.notifyIssue(item, protocol.Comment{Role: "server", ID: "card-a", Text: item.Reply()})
	}
	if len(updates) != 1 {
		t.Fatalf("got %d updates", len(updates))
	}
	body := <-updates
	for _, want := range []string{"已合并", "已完成", item.TargetBranch, item.PR.URL} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %s", want, body)
		}
	}
}

func TestOtherParticipantInBoundTopicCannotRestartIntake(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "7"}, Status: "running"})
	e, err := newEngine(d, Config{Feishu: FeishuConfig{AppID: "a", AppSecret: "b", VerificationToken: "c", Project: "demo", AllowedUsers: []string{"alice", "bob"}}})
	if err != nil {
		t.Fatal(err)
	}
	topic := func(user string) string { return fsIdentity(fsChatGrp, "group", "topic", user) }
	c := e.lockedConversation("", "demo", topic("alice"), "group", "topic")
	c.IssueID = "7"
	c.Messages = []message{{Role: "user", Text: "private draft"}}
	// The participant's plain message runs its own discussion round and
	// never inherits the owner's association or writes to the desk.
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "这是你自己会话里的讨论。"}
	}}
	e.cfg.Intake = Endpoint{URL: "http://connector-test.invalid", Timeout: 5}
	e.cfg.Token = "intake-test-only"
	e.cfg.Registry = intakeapi.NewRegistry("intake-test-only")
	e.cfg.discussFn = cap.discuss
	ref := FeishuRef{Chat: "group", Root: "topic", OpenID: "bob"}
	turn, err := e.TalkByFeishu(t.Context(), ref, topic("bob"), "怎么样了？")
	if err != nil || turn.Question == "" {
		t.Fatal(err, turn)
	}
	other := e.st.st.Convs[turn.ConversationID]
	if other.Reused || other == c || other.IssueID != "" || len(d.comments) != 0 {
		t.Fatal(other, d.comments)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	q := cap.reqs[len(cap.reqs)-1]
	if len(q.Issues) != 0 {
		t.Fatalf("participant round must carry no inherited issue scope, got %v", q.Issues)
	}
}

// Feed the same JSON that the long-connection SDK delivers. A direct call
// to the callback would not detect an omitted or misregistered event type.
func TestSocketCardThroughSDK(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "541"}, Status: "needs_input"})
	cfg := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{"group": {Project: "demo"}}}
	hubs, err := socketRoutes(d, Config{}, cfg, "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	h := hubs["group"]
	fake := newCardFake()
	h.cli.base = fake.server(t).URL
	bindConv(t, h, "group", "topic", "owner", "541", false)
	// #1142: the notice targets the issue's dedicated auto topic.
	h.eng.mu.Lock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "topic" {
			c.Auto = true
		}
	}
	h.eng.mu.Unlock()
	item, err := d.Item(t.Context(), "demo", "541")
	if err != nil {
		t.Fatal(err)
	}
	h.notifyIssue(item, protocol.Comment{Role: "server", Text: "正在等待你的答复", RequestID: "evt"})
	waitChan(t, fake.replies)
	card := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	ev := cardEvent(t, "sdk-call", "app", "group", "card-id", "owner", bindMap(t, card["resume"]), nil)
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cfg.dispatcher(hubs).Do(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := res.(*larkcallback.CardActionTriggerResponse)
	if !ok || !wantToast(out, "success", "已受理") || out.Card == nil || out.Card.Type != "raw" {
		t.Fatalf("unexpected SDK response %+v", res)
	}
	if a := waitActs(t, d, 1)[0]; a.Issue != "541" || a.Action != "resume" || a.ExpectedStatus != "needs_input" {
		t.Fatal(a)
	}
	if got := fake.waitPatch(t, "card-id"); !strings.Contains(got, "已提交恢复请求") || len(fake.replies) != 0 {
		t.Fatalf("unexpected card result %s, replies %d", got, len(fake.replies))
	}
}

// The Web conversation dedupes a server notice by its stable request id:
// the replayed completion notice of a restarted server — the same id the
// persisted message already carries — never appends a duplicate line, and
// the id itself survives the connector's own restart in the saved state.
func TestWebNoticeDedupesByStableRequestID(t *testing.T) {
	dir := t.TempDir()
	d := &notifyDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, Config{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	orig := e.lockedConversation("", "demo", "alice", "", "")
	orig.IssueID = "7"
	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}}
	e.notifyWeb(it, protocol.Comment{Role: "server", Text: "本次执行结束", RequestID: "finish-id"})
	if len(orig.Messages) != 1 || orig.Messages[0].RequestID != "finish-id" {
		t.Fatalf("the notice stores its request id: %+v", orig.Messages)
	}
	// The same-process replay of the same id is skipped.
	e.notifyWeb(it, protocol.Comment{Role: "server", Text: "本次执行结束", RequestID: "finish-id"})
	if len(orig.Messages) != 1 {
		t.Fatalf("a replayed request id never doubles the line: %+v", orig.Messages)
	}
	// A different id still appends.
	e.notifyWeb(it, protocol.Comment{Role: "server", Text: "自动退避等待", RequestID: "wait-id"})
	if len(orig.Messages) != 2 {
		t.Fatalf("a distinct id still lands: %+v", orig.Messages)
	}
	// The dedup key persists: a restarted engine over the same state skips
	// the same id and never re-appends it.
	e2, err := newEngine(d, Config{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	conv := e2.st.st.Convs[orig.ID]
	if conv == nil || len(conv.Messages) != 2 {
		t.Fatalf("the persisted messages carry the dedup ids: %+v", conv)
	}
	e2.notifyWeb(it, protocol.Comment{Role: "server", Text: "本次执行结束", RequestID: "finish-id"})
	if len(conv.Messages) != 2 {
		t.Fatalf("a restarted replay never doubles the line: %+v", conv.Messages)
	}
}
