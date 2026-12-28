package connector

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fsMsgBodyParent builds one im.message.receive_v1 webhook body with an
// explicit parent_id (the exact quoted message id).
func fsMsgBodyParent(evtID, msgID, rootID, parentID, chatID, chatType, senderIDJSON, text string) string {
	content, _ := json.Marshal(map[string]string{"text": text})
	// message.content is itself a JSON string (double-encoded).
	contentStr, _ := json.Marshal(string(content))
	sender := `{"sender_id":` + senderIDJSON + `,"sender_type":"user"}`
	return `{"schema":"2.0","header":{"event_id":"` + evtID + `","event_type":"im.message.receive_v1","token":"vtok-1","tenant_key":"tk"},` +
		`"event":{"sender":` + sender + `,"message":{"message_id":"` + msgID + `","root_id":"` + rootID + `","parent_id":"` + parentID + `","chat_id":"` + chatID + `","chat_type":"` + chatType + `","message_type":"text","content":` + string(contentStr) + `}}}`
}

// quoteContext stays inside the strict scope and never leaks content.
func TestFSQuoteContextScopes(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	first := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_aaa11", "om_in")
	if err := hub.recordFSRef(first.ref()); err != nil {
		t.Fatalf("recordFSRef: %v", err)
	}
	// Same-topic member quote: author and content are disclosed.
	member := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_b", "om_q")
	member.ParentID = "om_in"
	got := hub.quoteContext(member)
	if !strings.Contains(got, "同话题成员（ID 尾号") || !strings.Contains(got, "引用这条") {
		t.Fatalf("member quote must name author and content: %q", got)
	}
	if strings.Contains(got, "ou_a") {
		t.Fatalf("quote must not leak raw open_id: %q", got)
	}
	// Self-quote names the sender.
	self := first
	self.ParentID = "om_in"
	if got := hub.quoteContext(self); !strings.Contains(got, "你自己") || !strings.Contains(got, "引用这条") {
		t.Fatalf("self quote: %q", got)
	}
	// Out of scope: other topic, other chat, other bot, other project,
	// unknown id — bounded notice only, never the quoted content.
	for name, job := range map[string]fsJob{
		"other topic":   fsRefGroupJob("cli_a", "demo", "oc_g", "om_root2", "ou_a", "om_q"),
		"other chat":    fsRefGroupJob("cli_a", "demo", "oc_h", "om_root", "ou_a", "om_q"),
		"other bot":     fsRefGroupJob("cli_b", "demo", "oc_g", "om_root", "ou_a", "om_q"),
		"other project": fsRefGroupJob("cli_a", "other", "oc_g", "om_root", "ou_a", "om_q"),
	} {
		job.ParentID = "om_in"
		if got := hub.quoteContext(job); !strings.Contains(got, "不在当前可引用范围") || strings.Contains(got, "引用这条") {
			t.Fatalf("%s quote must degrade to a bounded notice: %q", name, got)
		}
	}
	unknown := member
	unknown.ParentID = "om_unknown"
	if got := hub.quoteContext(unknown); !strings.Contains(got, "不在当前可引用范围") {
		t.Fatalf("unknown quote: %q", got)
	}
	// No parent: no annotation at all.
	if got := hub.quoteContext(first); got != "" {
		t.Fatalf("plain message must carry no quote annotation: %q", got)
	}
}

// A p2p requirement switch keeps old content quotable for the same sender
// under a later message root, and never for another sender.
func TestFSQuoteContextP2PSwitch(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	old := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_p",
		Who: "feishu:p2p:oc_p:ou_a", Kind: fsChatP2P,
		MsgID: "om_p1", User: "ou_a", Text: "需求A：做导出"}
	if err := hub.recordFSRef(old.ref()); err != nil {
		t.Fatalf("recordFSRef: %v", err)
	}
	// Same sender switches requirements in the same private chat and quotes
	// the old message under a new root.
	next := old
	next.MsgID, next.Root = "om_p2", "om_p2"
	next.ParentID = "om_p1"
	if got := hub.quoteContext(next); !strings.Contains(got, "你自己") || !strings.Contains(got, "需求A") {
		t.Fatalf("p2p same-sender quote must resolve across roots: %q", got)
	}
	// Another sender's private message is never quotable.
	stranger := old
	stranger.User, stranger.Who = "ou_b", "feishu:p2p:oc_p:ou_b"
	stranger.MsgID, stranger.Root = "om_p3", "om_p3"
	stranger.ParentID = "om_p1"
	if got := hub.quoteContext(stranger); !strings.Contains(got, "不在当前可引用范围") || strings.Contains(got, "需求A") {
		t.Fatalf("p2p cross-sender quote must stay private: %q", got)
	}
}

// Quoting a card surfaces only the issue and bounded fact location, never
// card internals, and quoting an assistant reply surfaces its text. A
// disclosed card (the connector confirmed showing the number) quotes by
// number; an internally attributed but undisclosed card quotes by its
// displayed content alone — the annotation enters the shared Intake, so
// the unproven number never leaks (#999).
func TestFSQuoteContextCardAndAssistant(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	job := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_q")
	card := fsCardRef(job, "om_card", "952", "review:3")
	if err := hub.recordFSRef(card); err != nil {
		t.Fatalf("record card ref: %v", err)
	}
	// Undisclosed attribution first: same-topic quote keeps the fact and
	// the card label but never the number.
	q := job
	q.ParentID = "om_card"
	got := hub.quoteContext(q)
	if strings.Contains(got, "#952") || strings.Contains(got, "952") {
		t.Fatalf("an undisclosed card quote must never carry the number: %q", got)
	}
	if !strings.Contains(got, "review:3") || !strings.Contains(got, "卡片") {
		t.Fatalf("an undisclosed card quote must still carry its displayed fact: %q", got)
	}
	card.Disclosed = true
	if err := hub.recordFSRef(card); err != nil {
		t.Fatalf("re-record card ref: %v", err)
	}
	got = hub.quoteContext(q)
	if !strings.Contains(got, "#952") || !strings.Contains(got, "review:3") || !strings.Contains(got, "卡片") {
		t.Fatalf("card quote must name issue and fact: %q", got)
	}
	if !strings.Contains(got, "#952") || !strings.Contains(got, "review:3") || !strings.Contains(got, "卡片") {
		t.Fatalf("disclosed card quote must name issue and fact: %q", got)
	}
	reply := fsAssistantRef(job, "om_reply")
	reply.Text = "目标分支是什么？"
	if err := hub.recordFSRef(reply); err != nil {
		t.Fatalf("record reply ref: %v", err)
	}
	q.ParentID = "om_reply"
	if got := hub.quoteContext(q); !strings.Contains(got, "助手的回复") || !strings.Contains(got, "目标分支") {
		t.Fatalf("assistant quote: %q", got)
	}
}

// Accepted messages and provider-confirmed replies become quotable refs.
func TestFSQuoteRecordUserAndReply(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	job := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_in")
	hub.recordUserRef(job)
	if got, ok := hub.resolveFSRef(job, "om_in"); !ok || got.Text != job.Text {
		t.Fatalf("user ref must resolve after record: %+v ok=%v", got, ok)
	}
	hub.recordReplyRef(job, "om_reply", "已收到，目标分支？", "")
	replyJob := job
	replyJob.MsgID = "om_next"
	if got, ok := hub.resolveFSRef(replyJob, "om_reply"); !ok || got.Kind != fsRefAssistant || got.Author != "cli_a" {
		t.Fatalf("assistant ref must resolve: %+v ok=%v", got, ok)
	}
	// An unconfirmed reply (no message id) records nothing.
	hub.recordReplyRef(job, "", "丢失", "")
	if _, ok := hub.resolveFSRef(replyJob, ""); ok {
		t.Fatal("empty id must never record")
	}
}

// End to end through the webhook with the discussion channel enabled: the
// actual /discuss request — not a local re-resolution — carries B's explicit
// quote annotation and B's plain follow-up context, the ledger holds the
// accepted message and the provider-confirmed reply, and another topic in
// the same group sees none of it.
func TestFSQuoteWebhookEndToEnd(t *testing.T) {
	cap := &captureStub{}
	ft := newFeishuTest(t, `目标分支？`, nil)
	ft.eng.cfg.discussFn = cap.discuss
	// Long senders prove the entry never leaks a raw open_id in annotations;
	// the fixture allowlist includes ou_aaaa1234 / ou_bbbb5678 / ou_c.
	const oidA = `{"open_id":"ou_aaaa1234"}`
	const oidB = `{"open_id":"ou_bbbb5678"}`
	lastUserText := func() string {
		t.Helper()
		cap.mu.Lock()
		defer cap.mu.Unlock()
		q := cap.reqs[len(cap.reqs)-1]
		for i := len(q.Messages) - 1; i >= 0; i-- {
			if q.Messages[i].Role == "user" {
				return q.Messages[i].Text
			}
		}
		return ""
	}
	// Speaker A opens the topic.
	body := fsMsgBody("evt-1", "om_a", "", "oc_g", "group", "user", oidA, "需求A：修复登录超时")
	if res, _ := ft.postEvent(body); res != 200 {
		t.Fatalf("first event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	if got := lastUserText(); !strings.Contains(got, "修复登录超时") || strings.Contains(got, "引用") || strings.Contains(got, "接话上下文") {
		t.Fatalf("opening request must carry the sender's words alone: %q", got)
	}
	// Speaker B continues the same topic quoting A's message; the explicit
	// quote annotation reaches the discussion entry.
	b := fsMsgBodyParent("evt-2", "om_b", "om_a", "om_a", "oc_g", "group", oidB, "我补充：也出现在移动端")
	if res, _ := ft.postEvent(b); res != 200 {
		t.Fatalf("second event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	got := lastUserText()
	if !strings.Contains(got, "同话题成员（ID 尾号") || !strings.Contains(got, "修复登录超时") || !strings.Contains(got, "移动端") {
		t.Fatalf("explicit quote must reach the discussion request: %q", got)
	}
	if !strings.Contains(got, "尾号 1234") || strings.Contains(got, "aaaa") || strings.Contains(got, "ou_") {
		t.Fatalf("annotation must label the sender by tail only, never the raw open_id: %q", got)
	}
	// B plainly continues the same topic (no parent_id); the same-topic
	// history now rides the SharedMemory transcript instead of a window
	// annotation (#999), and the round carries the speaker tail label
	// ahead of the spoken boundary.
	b2 := fsMsgBody("evt-3", "om_b2", "om_a", "oc_g", "group", "user", fsOIDB, "移动端也有第二处")
	if res, _ := ft.postEvent(b2); res != 200 {
		t.Fatalf("follow-up event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	last := lastFSRequest(cap)
	var um *dialog.Message
	for i := range last.Messages {
		if last.Messages[i].Role == "user" {
			um = &last.Messages[i]
		}
	}
	if um == nil || !strings.Contains(um.Text, "移动端也有第二处") {
		t.Fatalf("plain follow-up must carry the sender's words: %+v", um)
	}
	if !strings.Contains(um.Text, "接话上下文") && !strings.Contains(um.Text, "本条发言人") {
		t.Fatalf("shared round must label the speaker: %q", um.Text)
	}
	if len(last.SharedMemory) == 0 {
		t.Fatalf("group-topic round must carry the shared transcript")
	}
	transcript := ""
	for _, m := range last.SharedMemory {
		transcript += m.Text + "\n"
	}
	if !strings.Contains(transcript, "尾号 1234") || !strings.Contains(transcript, "修复登录超时") || !strings.Contains(transcript, "继续说说") {
		t.Fatalf("shared transcript must carry the topic history with speaker tails: %q", transcript)
	}
	// Long raw open ids never appear; a 4-rune test id is its own tail.
	if strings.Contains(transcript, "aaaa") {
		t.Fatalf("shared transcript must never carry raw open ids: %q", transcript)
	}
	// Both accepted messages and the reply are quotable refs.
	ft.eng.mu.Lock()
	refs := append([]fsRef(nil), ft.eng.st.st.Refs...)
	ft.eng.mu.Unlock()
	var sawA, sawReply bool
	for _, ref := range refs {
		if ref.MsgID == "om_a" && ref.Kind == fsRefUser && ref.Author == "ou_aaaa1234" {
			sawA = true
		}
		if ref.MsgID == "om_reply" && ref.Kind == fsRefAssistant {
			sawReply = true
		}
	}
	if !sawA || !sawReply {
		t.Fatalf("ledger must hold user and assistant refs: %+v", refs)
	}
	// Another topic in the same group: the request carries only its own
	// words — no quote context, no other topic's text, no attachments.
	if res, _ := ft.postEvent(fsMsgBody("evt-4", "om_c", "", "oc_g", "group", "user", `{"open_id":"ou_c"}`, "话题三：换个新需求")); res != 200 {
		t.Fatalf("other-topic event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	cap.mu.Lock()
	q := cap.reqs[len(cap.reqs)-1]
	cap.mu.Unlock()
	got = lastUserText()
	if !strings.Contains(got, "新需求") || strings.Contains(got, "登录超时") || strings.Contains(got, "移动端") || strings.Contains(got, "接话上下文") {
		t.Fatalf("other-topic request must stay isolated: %q", got)
	}
	for _, m := range q.Messages {
		if len(m.Attachments) > 0 {
			t.Fatalf("group request must carry no attachments: %+v", m.Attachments)
		}
	}
}

// An unprovable reference is rejected with a bounded cause and the round
// continues: the helpers log and return instead of failing the delivery.
func TestFSQuoteInvalidRefLogsAndContinues(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	job := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_in")
	bad := job
	bad.MsgID = ""
	hub.recordUserRef(bad) // must log-and-continue, not panic
	done := make(chan struct{})
	go func() {
		hub.recordReplyRef(job, "om_reply", "ok", "")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recordReplyRef blocked")
	}
}

// A same-topic follow-up without an explicit quote carries no per-request
// window annotation (#999): the same-topic history travels as the
// SharedMemory transcript with stable speaker tails, so the annotation
// would only duplicate it. Cross-topic follow-ups equally carry nothing.
func TestFSQuoteFollowUpRecentContext(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	a := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_aaaa1234", "om_a")
	a.Text = "需求：登录超时"
	if err := hub.recordFSRef(a.ref()); err != nil {
		t.Fatalf("record A: %v", err)
	}
	reply := fsAssistantRef(a, "om_reply")
	reply.Text = "已收到，先复现。"
	if err := hub.recordFSRef(reply); err != nil {
		t.Fatalf("record reply: %v", err)
	}
	// Speaker B plainly continues the topic (no parent_id): the history
	// rides the SharedMemory transcript, labelled by stable tails.
	b := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_bbbb5678", "om_b")
	b.Text = "移动端也有"
	if got := hub.quoteContext(b); got != "" {
		t.Fatalf("plain follow-up must ride the SharedMemory transcript, no annotation: %q", got)
	}
	eng.mu.Lock()
	msgs := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	eng.mu.Unlock()
	joined := ""
	for _, m := range msgs {
		joined += m.Text + "\n"
	}
	if !strings.Contains(joined, "尾号 1234") || strings.Contains(joined, "ou_aaaa") {
		t.Fatalf("speaker labels must be stable tails, never raw ids: %q", joined)
	}
	if !strings.Contains(joined, "已收到，先复现") || !strings.Contains(joined, "登录超时") {
		t.Fatalf("shared transcript must carry user and assistant entries: %q", joined)
	}
	// Another topic's plain follow-up sees none of it.
	other := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root2", "ou_cccc", "om_c")
	if got := hub.quoteContext(other); got != "" {
		t.Fatalf("cross-topic follow-up must carry no context: %q", got)
	}
	eng.mu.Lock()
	otherMsgs := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root2")
	eng.mu.Unlock()
	if len(otherMsgs) != 0 {
		t.Fatalf("cross-topic transcript must be empty: %+v", otherMsgs)
	}
}

// Joint webhook acceptance (#954): two users in one group topic continue
// through issue creation and after the issue is closed, and the test
// distinguishes which layer actually handled each message — draft
// preparation, issue creation, or a post-association discussion round —
// never a desk comment, never a second issue.
func TestFSQuoteJointWebhookCreationClosureDiscussion(t *testing.T) {
	var createCalls int
	ft := newFeishuTest(t, testDraftJSON, func(d *mockDesk) { d.createHook = func() { createCalls++ } })

	// Speaker A opens the topic; the scripted model prepares a draft only.
	if res, _ := ft.postEvent(fsMsgBody("evt-j1", "om_a", "om_a", "oc_j", "group", "user", fsOIDA, "登录超时需要修复")); res != 200 {
		t.Fatalf("first event: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "【草稿 v1】") {
		t.Fatalf("first round must be the draft layer, got %q", req.text)
	}
	if createCalls != 0 {
		t.Fatalf("draft round must not create an issue, calls %d", createCalls)
	}

	// A confirms; the model requests the draft tool and the server creates
	// the issue — exactly one creation, from the draft layer.
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", "{}", true))
	if res, _ := ft.postEvent(fsMsgBody("evt-j2", "om_a2", "om_a", "oc_j", "group", "user", fsOIDA, "就按刚才这个做吧")); res != 200 {
		t.Fatalf("confirm event: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已创建 Issue") {
		t.Fatalf("confirm reply: %q", req.text)
	}
	if createCalls != 1 || len(ft.desk.created) != 1 {
		t.Fatalf("creation calls %d, created %+v", createCalls, ft.desk.created)
	}
	issue := ft.desk.created[0]

	// Speaker B plainly continues the same topic: an intake discussion round
	// answers, with no new issue and no desk comment.
	ft.eng.cfg.setModel(t, draftScript("已了解，继续讨论。"))
	if res, _ := ft.postEvent(fsMsgBodyParent("evt-j3", "om_b", "om_a", "om_a", "oc_j", "group", fsOIDB, "移动端也有")); res != 200 {
		t.Fatalf("B follow-up: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "继续讨论") {
		t.Fatalf("bound follow-up must be handled by the discussion layer, got %q", req.text)
	}
	if createCalls != 1 || len(ft.desk.comments) != 0 {
		t.Fatalf("discussion layer must not create or comment: calls %d comments %+v", createCalls, ft.desk.comments)
	}

	// The issue closes on the desk; ordinary messages still go to the
	// discussion layer — never a comment, never a new issue.
	ft.desk.addItem("demo", protocol.Item{Issue: issue, Status: "closed"})
	if res, _ := ft.postEvent(fsMsgBodyParent("evt-j4", "om_b2", "om_a", "om_a", "oc_j", "group", fsOIDB, "关闭了还能继续说吗")); res != 200 {
		t.Fatalf("post-closure follow-up: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "继续讨论") {
		t.Fatalf("post-closure message must stay in the discussion layer, got %q", req.text)
	}
	if createCalls != 1 || len(ft.desk.comments) != 0 {
		t.Fatalf("post-closure must not create or comment: calls %d comments %+v", createCalls, ft.desk.comments)
	}
}

// Regression: cards recorded on the card delivery path never enter the
// SharedMemory transcript — only user and assistant conversation entries do
// (#999; the former per-request window is retired).
func TestFSQuoteFollowUpCardsDoNotSqueezeWindow(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	a := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_aaa11", "om_a")
	a.Text = "需求：登录超时"
	if err := hub.recordFSRef(a.ref()); err != nil {
		t.Fatalf("record A: %v", err)
	}
	reply := fsAssistantRef(a, "om_reply")
	reply.Text = "已收到，先复现。"
	if err := hub.recordFSRef(reply); err != nil {
		t.Fatalf("record reply: %v", err)
	}
	// Two cards arrive after the visible conversation (e.g. start-work and
	// review cards recorded on the card delivery path).
	for i, id := range []string{"om_card1", "om_card2"} {
		card := fsCardRef(a, id, "954", "card:tpl")
		card.Text = "卡片文字不应出现在接话上下文"
		card.Fact = "review:" + string(rune('0'+i))
		if err := hub.recordFSRef(card); err != nil {
			t.Fatalf("record card %d: %v", i, err)
		}
	}
	eng.mu.Lock()
	msgs := eng.feishuSharedMemoryLocked("cli_a", "demo", "oc_g", "om_root")
	eng.mu.Unlock()
	joined := ""
	for _, m := range msgs {
		joined += m.Text + "\n"
	}
	if !strings.Contains(joined, "登录超时") || !strings.Contains(joined, "复现") {
		t.Fatalf("visible messages must survive two new cards: %q", joined)
	}
	if strings.Contains(joined, "卡片") || strings.Contains(joined, "954") || strings.Contains(joined, "tpl") {
		t.Fatalf("cards must not enter the shared transcript: %q", joined)
	}
}

// The quote annotation is context of the discussion round only — never
// desk content — and a near-limit original message still passes validation.
func TestFSQuoteNearLimitOriginalStillRounds(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "42", Title: "已有工单"}})
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "已结合引用内容回答。"}
	}}
	e := discussionEngine(t, desk, cap.discuss)
	boundConv(t, e, "feishu", "ou_a", "42")
	orig := strings.Repeat("字", maxMessageRunes) // exactly at the limit
	quote := "[引用同话题成员（ID 尾号 abcd）之前的消息：早先的需求]"
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Quote: quote}, "ou_a", orig)
	if err != nil {
		t.Fatalf("bound talk with near-limit quote: %v", err)
	}
	if turn.Question == "" {
		t.Fatalf("expected a discussion round, got %+v", turn)
	}
	if len(desk.comments) != 0 {
		t.Fatalf("the quote annotation must never reach the desk: %+v", desk.comments)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.reqs) != 1 {
		t.Fatal("expected exactly one intake round")
	}
}

// Through the real webhook entry, a private chat that switches requirements
// can still quote its own earlier message, a private attachment reaches the
// sender's own discussion request only, and another group member's request
// never carries private-chat text or private attachments.
func TestFSQuoteP2PSwitchWebhookEntry(t *testing.T) {
	cap := &captureStub{}
	ft := newFeishuTest(t, `目标分支？`, nil)
	ft.eng.cfg.discussFn = cap.discuss
	lastUser := func() (string, []Attachment) {
		t.Helper()
		cap.mu.Lock()
		defer cap.mu.Unlock()
		q := cap.reqs[len(cap.reqs)-1]
		for i := len(q.Messages) - 1; i >= 0; i-- {
			if q.Messages[i].Role == "user" {
				return q.Messages[i].Text, q.Messages[i].Attachments
			}
		}
		return "", nil
	}
	assertNoPrivate := func(where string) {
		t.Helper()
		text, atts := lastUser()
		if strings.Contains(text, "做导出") || strings.Contains(text, "私密需求") || strings.Contains(text, "你自己") {
			t.Fatalf("%s must never carry private-chat text: %q", where, text)
		}
		if len(atts) > 0 {
			t.Fatalf("%s must never carry private attachments: %+v", where, atts)
		}
	}
	// The private chat opens with requirement A.
	if res, _ := ft.postEvent(fsMsgBody("evt-p1", "om_p1", "", "oc_p", "p2p", "user", fsOIDA, "私密需求：做导出")); res != 200 {
		t.Fatalf("p2p first event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	if text, _ := lastUser(); !strings.Contains(text, "做导出") {
		t.Fatalf("p2p request must carry the sender's words: %q", text)
	}
	// The same sender switches requirements and quotes the earlier message
	// under a new root: the cross-root self quote reaches the entry.
	if res, _ := ft.postEvent(fsMsgBodyParent("evt-p2", "om_p2", "om_p2", "om_p1", "oc_p", "p2p", fsOIDA, "改成导入，按之前的来")); res != 200 {
		t.Fatalf("p2p switch event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	if text, _ := lastUser(); !strings.Contains(text, "你自己") || !strings.Contains(text, "做导出") || !strings.Contains(text, "导入") {
		t.Fatalf("cross-root self quote must reach the p2p request: %q", text)
	}
	// A private screenshot: it reaches only this sender's own request.
	ft.feishu.addMedia("om_pimg", "ik_priv", "shot.png", "image/png", fsPNG)
	if res, _ := ft.postEvent(fsMediaBody("evt-p3", "om_pimg", "om_p2", "oc_p", "p2p", "image", `{"image_key":"ik_priv"}`)); res != 200 {
		t.Fatalf("p2p image event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	if _, atts := lastUser(); len(atts) != 1 {
		text, _ := lastUser()
		t.Fatalf("private attachment must reach the sender's request: %q %+v", text, atts)
	}
	// Another member in a group chat: no private text, no private attachment.
	if res, _ := ft.postEvent(fsMsgBody("evt-g1", "om_g1", "", "oc_g", "group", "user", fsOIDC, "群里的新需求")); res != 200 {
		t.Fatalf("group event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	assertNoPrivate("other member's group request")
	if text, _ := lastUser(); !strings.Contains(text, "新需求") {
		t.Fatalf("group request must carry its own words: %q", text)
	}
}
