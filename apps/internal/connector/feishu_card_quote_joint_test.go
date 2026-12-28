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
// echoed message id as a card ref. The card is pre-issue — its click
// creates the round's issue — so the ref carries no issue number even when
// the topic already holds an older association, and the bounded fact
// "start" never carries the round token. The confirmed success callback
// later re-binds this exact ref to the actually created issue (covered in
// TestFSStartCardQuoteAttributionLifecycle). Quoting that id surfaces the
// bounded pre-issue annotation — never the raw open_id, never card
// internals, never a guessed old issue.
func TestFSCardQuoteStartCardJointWebhook(t *testing.T) {
	var createCalls int
	ft := newFeishuTest(t, testDraftJSON, func(d *mockDesk) { d.createHook = func() { createCalls++ } })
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
	// Capture the live round token before the next message invalidates it;
	// the quotable annotation must never carry it.
	var roundToken string
	ft.eng.mu.Lock()
	for _, c := range ft.eng.st.st.Convs {
		if c.Root == "om_a" {
			roundToken = c.DevRound
		}
	}
	ft.eng.mu.Unlock()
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
	if startRef == nil || startRef.Kind != fsRefCard || startRef.Fact != "start" || startRef.Issue != "" {
		t.Fatalf("pre-issue start card must not be attributed to the existing issue %s: %+v", issue.ID, startRef)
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
	if !strings.Contains(got, "开工入口卡片") || !strings.Contains(got, "尚未绑定工单") || !strings.Contains(got, "位置 start") {
		t.Fatalf("pre-issue start card quote must carry the bounded start locator: %q", got)
	}
	if strings.Contains(got, "#"+issue.ID) || strings.Contains(got, roundToken) || strings.Contains(got, "om_reply") || strings.Contains(got, "ou_aaaa") || strings.Contains(got, "模板") {
		t.Fatalf("pre-issue card quote must not guess the old issue, leak the token or card internals: %q", got)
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
	// Same-topic quote: the card type is the confirmed pre-issue draft
	// card, so the annotation names it as a draft card with its accurate
	// round locator — never as the start-work entry, which is the
	// "start" fact's label alone.
	job := fsJob{AppID: ref.AppID, Project: ref.Project, Chat: ref.Chat, Root: ref.Root,
		MsgID: "om_q", User: "ou_a", Kind: fsChatGrp, ParentID: "om_prog_1"}
	got := it.hub.quoteContext(job)
	if !strings.Contains(got, "建单前草稿卡片") || !strings.Contains(got, "尚未绑定工单") || !strings.Contains(got, "位置 round:1") {
		t.Fatalf("intake card quote must carry the draft-card locator: %q", got)
	}
	if strings.Contains(got, "开工入口") {
		t.Fatalf("draft card must not be presented as the start entry: %q", got)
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
	it.hub.recordCardFSRef(c.ID, "demo", "952", "om_wait1", "wait:ap-9", true)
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

// waitCardRef polls the ledger until the card ref of one delivered message
// id carries exactly the expected issue attribution ("" = pre-issue): the
// success callback re-binds the ref in place, so a poll must not settle on
// the pre-issue snapshot before the confirmed patch lands.
func waitCardRef(t *testing.T, e *Engine, msgID, wantIssue string) *fsRef {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		e.mu.Lock()
		var out *fsRef
		for i := range e.st.st.Refs {
			if e.st.st.Refs[i].MsgID == msgID && e.st.st.Refs[i].Kind == fsRefCard {
				r := e.st.st.Refs[i]
				out = &r
			}
		}
		e.mu.Unlock()
		if out != nil && out.Issue == wantIssue {
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no card ref for %s with issue %q within the bound", msgID, wantIssue)
	return nil
}

// Full start-card attribution lifecycle over real Feishu sends and patches
// (#954): a「开始开发」card sent into a topic that already holds an old
// issue association is recorded pre-issue (fact "start", no guessed
// issue); quoting its receipt before the click carries the bounded
// pre-issue locator without the round token; the confirmed success patch
// re-binds the same message's ref to the actually created issue; a failed
// patch never claims the update.
func TestFSStartCardQuoteAttributionLifecycle(t *testing.T) {
	fake := newCardFake()
	cap := &captureStub{}
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.discussFn = cap.discuss
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "", false)
	// The topic already holds an old association: the pre-issue start card
	// must never be attributed to it.
	h.eng.mu.Lock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root1" {
			c.associateIssue("d0", "https://example.test/demo/issues/d0", h.eng.st.now())
		}
	}
	h.eng.mu.Unlock()
	ready := func() {
		cap.mu.Lock()
		cap.reqs = cap.reqs[:0]
		cap.mu.Unlock()
		cap.fn = func(dialog.Request) dialog.Response {
			return dialog.Response{Question: "范围已经清楚了。", Ready: true}
		}
	}
	who := fsIdentity(fsChatGrp, "oc_g", "om_root1", "ou_a")
	send := func(msgID, parent, text string) {
		t.Helper()
		h.process(fsJob{Kind: fsChatGrp, AppID: "cli_card", Chat: "oc_g", Root: "om_root1", Who: who,
			User: "ou_a", MsgID: msgID, ParentID: parent, Text: text, Project: "demo"})
		<-fake.replies
	}

	// ① The converged round delivers the start card; the ledger records its
	// receipt pre-issue.
	ready()
	send("m1", "", "修复登录超时需要修复")
	cap.fn = nil
	p1 := waitChan(t, fake.cards)
	b1 := startCardButtons(t, p1.cardRaw)["start"]
	if b1.Round == "" || b1.Issue != "" {
		t.Fatalf("start button must carry only the round token: %+v", b1)
	}
	ref := waitCardRef(t, h.eng, p1.msgID, "")
	if ref.Fact != "start" || ref.Issue != "" {
		t.Fatalf("pre-issue start card ref must not guess an issue: %+v", ref)
	}

	// ② Quoting the card before the click: bounded pre-issue locator only.
	send("m2", p1.msgID, "这张开工卡是哪张？")
	got := ftLastUserText(t, cap)
	if !strings.Contains(got, "开工入口卡片") || !strings.Contains(got, "位置 start") {
		t.Fatalf("pre-issue quote must carry the bounded start locator: %q", got)
	}
	if strings.Contains(got, "#d0") || strings.Contains(got, b1.Round) || strings.Contains(got, p1.msgID) {
		t.Fatalf("pre-issue quote must not guess the old issue or leak the token: %q", got)
	}
	// The shared-topic speaker label (#999) carries only the stable tail
	// (here the whole short test id); the quoted locator lines themselves
	// must not name the sender's identity.
	for _, line := range strings.Split(got, "\n") {
		if !strings.HasPrefix(line, "[本条发言人") && strings.Contains(line, "ou_a") {
			t.Fatalf("quote locator must not leak the sender identity: %q", line)
		}
	}
	// The quote round consumed the round token; card1 is stale and its ref
	// stays pre-issue no matter what.
	if ref := waitCardRef(t, h.eng, p1.msgID, ""); ref.Issue != "" {
		t.Fatalf("stale card ref must stay pre-issue: %+v", ref)
	}

	// ③ A fresh converged round, then the proposer clicks before any new
	// message; the confirmed success patch re-binds the same message's ref
	// to the actually created issue.
	ready()
	send("m3", "", "那就开始吧")
	cap.fn = nil
	// The post-round reconcile invalidated the superseded card1 in place
	// (#957) before the fresh entry was delivered.
	if res := fake.waitPatch(t, p1.msgID); !strings.Contains(res, "已失效") {
		t.Fatalf("superseded card must be invalidated in place: %s", res)
	}
	p2 := waitChan(t, fake.cards)
	b2 := startCardButtons(t, p2.cardRaw)["start"]
	h.eng.cfg.discussFn = nil
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	if resp := h.handleCardAction(cardEvent(t, "ev-y1", "cli_card", "oc_g", p2.msgID, "ou_a", bindMap(t, b2), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer click: %+v", resp)
	}
	done := waitChan(t, fake.patches)
	if !strings.Contains(done.cardRaw, "已建单 #") {
		t.Fatalf("success patch: %s", done.cardRaw)
	}
	if len(desk.created) != 1 {
		t.Fatalf("exactly one create expected: %+v", desk.created)
	}
	newID := desk.created[0].ID
	ref = waitCardRef(t, h.eng, p2.msgID, newID)
	if ref.Issue != newID || ref.Fact != "start" {
		t.Fatalf("confirmed patch must re-bind the ref to #%s: %+v", newID, ref)
	}

	// ④ Quoting the same card after the successful binding resolves to the
	// actual new issue — never the old association.
	h.eng.cfg.discussFn = cap.discuss
	send("m4", p2.msgID, "现在这张卡对应哪个工单？")
	got = ftLastUserText(t, cap)
	if !strings.Contains(got, "#"+newID) || !strings.Contains(got, "位置 start") {
		t.Fatalf("post-binding quote must carry the actual issue: %q", got)
	}
	if strings.Contains(got, "#d0") || strings.Contains(got, b2.Round) {
		t.Fatalf("post-binding quote must not leak the old association or token: %q", got)
	}

	// ⑤ A failed patch never re-binds: the display does not show the issue,
	// so the ledger must keep the pre-issue attribution.
	h.eng.cfg.discussFn = cap.discuss
	ready()
	send("m5", "", "再开一个小需求")
	cap.fn = nil
	p3 := waitChan(t, fake.cards)
	b3 := startCardButtons(t, p3.cardRaw)["start"]
	if ref := waitCardRef(t, h.eng, p3.msgID, ""); ref.Issue != "" || ref.Fact != "start" {
		t.Fatalf("third card ref must start pre-issue: %+v", ref)
	}
	fake.mu.Lock()
	fake.patchFail = true
	fake.mu.Unlock()
	h.eng.cfg.discussFn = nil
	if resp := h.handleCardAction(cardEvent(t, "ev-y2", "cli_card", "oc_g", p3.msgID, "ou_a", bindMap(t, b3), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("third click: %+v", resp)
	}
	<-fake.patches // the failed patch
	<-fake.replies // its fallback topic notice
	fake.mu.Lock()
	fake.patchFail = false
	fake.mu.Unlock()
	time.Sleep(120 * time.Millisecond)
	if ref := cardRefNow(h.eng, p3.msgID); ref == nil || ref.Issue != "" {
		t.Fatalf("failed patch must not claim the card shows the issue: %+v", ref)
	}
}

// cardRefNow reads the current card ref of one message id without waiting.
func cardRefNow(e *Engine, msgID string) *fsRef {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range e.st.st.Refs {
		if e.st.st.Refs[i].MsgID == msgID && e.st.st.Refs[i].Kind == fsRefCard {
			r := e.st.st.Refs[i]
			return &r
		}
	}
	return nil
}

// ftLastUserText returns the last user message text of the newest captured
// discussion request.
func ftLastUserText(t *testing.T, cap *captureStub) string {
	t.Helper()
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if n := len(cap.reqs); n > 0 {
		q := cap.reqs[n-1]
		for i := len(q.Messages) - 1; i >= 0; i-- {
			if q.Messages[i].Role == "user" {
				return q.Messages[i].Text
			}
		}
	}
	t.Fatal("no captured discussion request")
	return ""
}
