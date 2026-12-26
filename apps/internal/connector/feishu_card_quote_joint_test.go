package connector

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Joint #954 acceptance: a card the bot actually sent (provider-confirmed
// receipt id) joins the topic's fsRef scope, and a later ordinary message
// that quotes that exact message id carries the bounded issue/fact
// annotation into the real discussion request. Split with fs-cards: the
// progress-card send key and todo handling stay theirs; this file covers
// the start card, the pre-issue intake card and the approval wait card's
// quote resolution.

// A discussion-converged「开始开发」card is quotable: the ledger holds the
// echoed message id as a card ref with the bounded fact "start" and the
// issue number only, and quoting that id surfaces exactly "#<issue> 的卡片，
// 位置 start" — never the raw open_id, never card internals.
func TestFSCardQuoteStartCardJointWebhook(t *testing.T) {
	var createCalls int
	ft := newFeishuTest(t, testDraftJSON, func(d *mockDesk) { d.createHook = func() { createCalls++ } })
	ft.eng.cfg.FeishuDiscussion = true
	cap := &captureStub{}
	// A opens the topic; the scripted model prepares a draft only.
	if res, _ := ft.postEvent(fsMsgBody("evt-s1", "om_a", "om_a", "oc_s", "group", "user", fsOIDA, "登录超时需要修复")); res != 200 {
		t.Fatalf("first event: %d", res)
	}
	if req := ft.feishu.waitReply(t); !strings.Contains(req.text, "【草稿 v1】") {
		t.Fatalf("draft layer first: %q", req.text)
	}
	// A confirms; the issue is created and stays associated with the topic.
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", "{}", true))
	if res, _ := ft.postEvent(fsMsgBody("evt-s2", "om_a2", "om_a", "oc_s", "group", "user", fsOIDA, "就按刚才这个做吧")); res != 200 {
		t.Fatalf("confirm event: %d", res)
	}
	if req := ft.feishu.waitReply(t); !strings.Contains(req.text, "已创建 Issue") {
		t.Fatalf("confirm reply: %q", req.text)
	}
	if createCalls != 1 || len(ft.desk.created) != 1 {
		t.Fatalf("creation calls %d, created %+v", createCalls, ft.desk.created)
	}
	issue := ft.desk.created[0]

	// A converges the discussion: the round-bound start card is sent and
	// its receipt id joins the ledger as a card ref (fact "start"). From
	// here the discussion channel carries the rounds, so the capture stub
	// sees the actual requests.
	cap.fn = func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "范围已经清楚了。", Ready: true}
	}
	ft.eng.cfg.discussFn = cap.discuss
	if res, _ := ft.postEvent(fsMsgBody("evt-s3", "om_a3", "om_a", "oc_s", "group", "user", fsOIDA, "那就开始吧")); res != 200 {
		t.Fatalf("ready event: %d", res)
	}
	_ = ft.feishu.waitReply(t) // the round's text reply
	card := ft.feishu.waitCard(t)
	if card.rootID != "om_a" || !strings.Contains(card.content, "开始开发") {
		t.Fatalf("start card must post into the original topic: %+v", card)
	}
	// The ledger write follows the card receipt in the same worker; poll
	// bounded instead of racing the read.
	var startRef *fsRef
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		ft.eng.mu.Lock()
		for i := range ft.eng.st.st.Refs {
			if ft.eng.st.st.Refs[i].MsgID == "om_reply" {
				r := ft.eng.st.st.Refs[i]
				startRef = &r
			}
		}
		ft.eng.mu.Unlock()
		if startRef != nil && startRef.Kind == fsRefCard {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if startRef == nil || startRef.Kind != fsRefCard || startRef.Fact != "start" || startRef.Issue != issue.ID {
		t.Fatalf("ledger must hold the start card receipt (fact start, issue %s): %+v", issue.ID, startRef)
	}
	if startRef.Text != "" && strings.Contains(startRef.Text, "secret") {
		t.Fatalf("card ref must stay bounded: %+v", startRef)
	}

	// Back to ordinary discussion; B quotes the start card's message id and
	// the bounded annotation reaches the real discussion request.
	cap.fn = nil
	ft.eng.cfg.setModel(t, draftScript("已了解，继续讨论。"))
	if res, _ := ft.postEvent(fsMsgBodyParent("evt-s4", "om_b", "om_a", "om_reply", "oc_s", "group", fsOIDB, "这张开工卡是哪张？")); res != 200 {
		t.Fatalf("quote event: %d", res)
	}
	_ = ft.feishu.waitReply(t)
	got := ft.waitRequestText(t, cap, "这张开工卡是哪张")
	if !strings.Contains(got, "#"+issue.ID) || !strings.Contains(got, "位置 start") || !strings.Contains(got, "卡片") {
		t.Fatalf("start card quote must reach the request with issue and fact: %q", got)
	}
	if strings.Contains(got, "om_reply") || strings.Contains(got, "ou_aaaa") || strings.Contains(got, "模板") {
		t.Fatalf("card quote must stay bounded to issue+fact: %q", got)
	}
	// The same quote from another topic in the group degrades to the
	// bounded out-of-scope notice.
	if res, _ := ft.postEvent(fsMsgBody("evt-s5", "om_c", "", "oc_s", "group", "user", `{"open_id":"ou_c"}`, "新话题另一需求")); res != 200 {
		t.Fatalf("other-topic event: %d", res)
	}
	if got := ft.waitRequestText(t, cap, "新话题另一需求"); strings.Contains(got, "位置 start") || strings.Contains(got, "登录超时") || strings.Contains(got, "引用") {
		t.Fatalf("other topic must not resolve the card quote: %q", got)
	}
}

// waitRequestText polls the capture stub for the discussion request whose
// last user message carries the sender's own words (the webhook worker and
// the capture are concurrent; buffered replies cannot order this).
func (ft *feishuTest) waitRequestText(t *testing.T, cap *captureStub, marker string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cap.mu.Lock()
		var text string
		if n := len(cap.reqs); n > 0 {
			q := cap.reqs[n-1]
			for i := len(q.Messages) - 1; i >= 0; i-- {
				if q.Messages[i].Role == "user" {
					text = q.Messages[i].Text
					break
				}
			}
		}
		cap.mu.Unlock()
		if strings.Contains(text, marker) {
			return text
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no discussion request carrying %q within the bound", marker)
	return ""
}

// The pre-issue intake card is recorded on the real card-send path (the
// HTTP fixture's echoed message id) with a bounded round locator, and a
// same-topic quote resolves exactly that card while another topic cannot.
func TestFSCardQuoteIntakeCardRoundFact(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")
	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	if r := it.waitReq(); r.kind != "post" || r.id != "om_r1" {
		t.Fatalf("first update must post into the original root, got %s %s", r.kind, r.id)
	}
	it.waitQuiet(300 * time.Millisecond)
	it.eng.mu.Lock()
	var ref *fsRef
	for i := range it.eng.st.st.Refs {
		if it.eng.st.st.Refs[i].MsgID == "om_prog_1" {
			ref = &it.eng.st.st.Refs[i]
		}
	}
	it.eng.mu.Unlock()
	if ref == nil || ref.Kind != fsRefCard || ref.Fact != "round:1" || ref.Root != "om_r1" {
		t.Fatalf("ledger must hold the intake card receipt with its round locator: %+v", ref)
	}
	// Same-topic quote: the round locator reaches the annotation.
	job := fsJob{AppID: ref.AppID, Project: ref.Project, Chat: ref.Chat, Root: ref.Root,
		MsgID: "om_q", User: "ou_a", Kind: fsChatGrp, ParentID: "om_prog_1"}
	if got := it.hub.quoteContext(job); !strings.Contains(got, "卡片") || !strings.Contains(got, "位置 round:1") {
		t.Fatalf("intake card quote must carry the round locator: %q", got)
	}
	// Another topic in the same chat never resolves it.
	other := job
	other.Root = "om_other"
	if got := it.hub.quoteContext(other); !strings.Contains(got, "不在当前可引用范围") || strings.Contains(got, "round:1") {
		t.Fatalf("other topic must not resolve the intake card: %q", got)
	}
}

// Two approval wait cards coexist in one topic, each sent through the
// real card-send path (sendActions, provider-confirmed receipt id): each
// card's receipt resolves only its own precise wait item, and a quote from
// another topic resolves neither.
func TestFSCardQuoteTwoWaitCardsJointSend(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc_w2", "om_rw2", "ou_a")
	it.eng.mu.Lock()
	c.IssueID = "952"
	if err := it.eng.st.save(); err != nil {
		it.t.Fatalf("persist binding: %v", err)
	}
	it.eng.mu.Unlock()
	// Two todo items wait in the same issue's topic; each renders one card
	// through the real sendCard HTTP path.
	for i, q := range []string{"q-one", "q-two"} {
		item := protocol.Item{Issue: protocol.Issue{ID: "952", Title: "待办工单"},
			Project: "demo", Status: "needs_input", QuestionID: q}
		sent, err := it.hub.sendActions(context.Background(), "om_rw2", "key-wait-"+q, item)
		if err != nil || !sent {
			t.Fatalf("wait card %d sendActions: sent=%v err=%v", i, sent, err)
		}
	}
	first, second := it.waitReq(), it.waitReq()
	if first.kind != "post" || second.kind != "post" {
		t.Fatalf("both wait cards must post: %s %s", first.kind, second.kind)
	}
	it.waitQuiet(300 * time.Millisecond)
	it.eng.mu.Lock()
	facts := map[string]string{}
	for _, ref := range it.eng.st.st.Refs {
		if ref.Kind == fsRefCard && strings.HasPrefix(ref.Fact, "wait:") {
			facts[ref.MsgID] = ref.Fact
		}
	}
	it.eng.mu.Unlock()
	if facts["om_prog_1"] != "wait:q-one" || facts["om_prog_2"] != "wait:q-two" {
		t.Fatalf("each sent receipt must carry its own wait fact: %+v", facts)
	}
	// The discussion entry resolves each receipt to precisely its own item.
	job := fsJob{AppID: "cli_x", Project: "demo", Chat: "oc_w2", Root: "om_rw2",
		MsgID: "om_q", User: "ou_a", Kind: fsChatGrp}
	q1 := job
	q1.ParentID = "om_prog_1"
	got1 := it.hub.quoteContext(q1)
	if !strings.Contains(got1, "#952") || !strings.Contains(got1, "位置 wait:q-one") || strings.Contains(got1, "q-two") {
		t.Fatalf("first wait quote must keep only its own item: %q", got1)
	}
	q2 := job
	q2.ParentID = "om_prog_2"
	got2 := it.hub.quoteContext(q2)
	if !strings.Contains(got2, "位置 wait:q-two") || strings.Contains(got2, "q-one") {
		t.Fatalf("second wait quote must keep only its own item: %q", got2)
	}
	// Another topic resolves neither card.
	other := job
	other.Root = "om_unrelated"
	other.ParentID = "om_prog_1"
	if got := it.hub.quoteContext(other); !strings.Contains(got, "不在当前可引用范围") || strings.Contains(got, "wait:") {
		t.Fatalf("other topic must not resolve either wait card: %q", got)
	}
}

// An already-sent approval wait card keeps its precise item on arrival: the
// fact locator "wait:<id>" resolves verbatim in a same-topic quote and is
// out of reach from any other topic.
func TestFSCardQuoteApprovalWaitFactPreserved(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc_w", "om_rw", "ou_a")
	it.hub.recordCardFSRef(c.ID, "demo", "952", "om_wait1", "wait:ap-9")
	it.eng.mu.Lock()
	var ref *fsRef
	for i := range it.eng.st.st.Refs {
		if it.eng.st.st.Refs[i].MsgID == "om_wait1" {
			ref = &it.eng.st.st.Refs[i]
		}
	}
	it.eng.mu.Unlock()
	if ref == nil || ref.Kind != fsRefCard || ref.Fact != "wait:ap-9" || ref.Issue != "952" {
		t.Fatalf("ledger must hold the wait card fact: %+v", ref)
	}
	job := fsJob{AppID: ref.AppID, Project: ref.Project, Chat: ref.Chat, Root: ref.Root,
		MsgID: "om_q", User: "ou_a", Kind: fsChatGrp, ParentID: "om_wait1"}
	got := it.hub.quoteContext(job)
	if !strings.Contains(got, "#952") || !strings.Contains(got, "位置 wait:ap-9") {
		t.Fatalf("approval wait quote must keep the precise item: %q", got)
	}
	if strings.Contains(got, "om_wait1") {
		t.Fatalf("wait quote must not leak the message id: %q", got)
	}
	other := job
	other.Root = "om_elsewhere"
	if got := it.hub.quoteContext(other); !strings.Contains(got, "不在当前可引用范围") || strings.Contains(got, "wait:ap-9") {
		t.Fatalf("other topic must not resolve the wait card: %q", got)
	}
}
