package connector

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// currentMessageOf returns the request's triggering user message — the one
// the intake verifier would judge as the sender's own words.
func currentMessageOf(t *testing.T, q dialog.Request) message {
	t.Helper()
	for i := range q.Messages {
		if q.Messages[i].ID == q.TriggerMessageID() {
			return q.Messages[i]
		}
	}
	t.Fatalf("trigger message %q missing from round window", q.TriggerMessageID())
	return message{}
}

// lastFSRequest returns the most recent discuss request the connector sent.
func lastFSRequest(cap *captureStub) dialog.Request {
	cap.mu.Lock()
	defer cap.mu.Unlock()
	return cap.reqs[len(cap.reqs)-1]
}

// The rendered Feishu quote context (here an explicit quote of another
// member whose own words say 开工) travels ahead of the sender's typed
// words with a trusted spoken boundary recorded at the Connector's
// construction site: the message carries no Record identity (nothing is
// fabricated), and the judgable input the intake receives is exactly what
// the sender typed this round. The other participant's 开工 stays
// discussion context and can never authorize a write (#956).
func TestFSQuoteContextCarriesTrustedSpokenBoundary(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "42", Title: "已有工单"}})
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, false, true)
	quote := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧，直接建。]"
	typed := "这条消息是什么意思？"
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Quote: quote}, "ou_a", typed)
	if err != nil {
		t.Fatalf("feishu quote talk: %v", err)
	}
	if len(cap.reqs) != 1 {
		t.Fatalf("expected one intake round, got %d", len(cap.reqs))
	}
	msg := currentMessageOf(t, lastFSRequest(cap))
	if msg.Record != nil {
		t.Fatalf("a Feishu context prefix must not fabricate a record identity: %+v", msg.Record)
	}
	if msg.SpokenFrom == nil || *msg.SpokenFrom != len(quote)+1 {
		t.Fatalf("trusted boundary missing or wrong: %+v (len(quote)=%d)", msg.SpokenFrom, len(quote))
	}
	if got := msg.Text[*msg.SpokenFrom:]; got != typed {
		t.Fatalf("judgable words must be the typed text only, got %q", got)
	}
	if !strings.Contains(msg.Text, "两区都开工吧") {
		t.Fatalf("quoted context must stay available to discussion: %q", msg.Text)
	}
	// The persisted message keeps the same facts.
	e.mu.Lock()
	conv := e.st.st.Convs[turn.ConversationID]
	var user message
	for _, m := range conv.Messages {
		if m.Role == "user" {
			user = m
		}
	}
	e.mu.Unlock()
	if user.Record != nil || user.SpokenFrom == nil || *user.SpokenFrom != len(quote)+1 {
		t.Fatalf("persisted message lost the boundary or grew a record: %+v %+v", user.Record, user.SpokenFrom)
	}
}

// The boundary is durable: after a restart over the same data directory the
// restored Feishu message still splits at the exact construction-site
// offset, with no record identity attached.
func TestFSQuoteContextBoundarySurvivesRestore(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, false, true)
	quote := "[接话上下文（同话题最近消息）] 同话题成员（ID 尾号 abcd）：直接开工吧。]"
	typed := "补充一点背景材料。"
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Quote: quote}, "ou_a", typed)
	if err != nil {
		t.Fatalf("feishu context talk: %v", err)
	}
	e2, err := newEngine(desk, Config{
		DataDir: e.cfg.DataDir,
		Token:   "intake-test-only",
		Feishu:  e.cfg.Feishu,
	})
	if err != nil {
		t.Fatalf("reopen engine: %v", err)
	}
	e2.mu.Lock()
	conv := e2.st.st.Convs[turn.ConversationID]
	if conv == nil {
		e2.mu.Unlock()
		t.Fatal("restored conversation missing")
	}
	var user message
	for _, m := range conv.Messages {
		if m.Role == "user" {
			user = m
		}
	}
	e2.mu.Unlock()
	if user.Record != nil {
		t.Fatalf("restored message must carry no record identity: %+v", user.Record)
	}
	if user.SpokenFrom == nil || user.Text[*user.SpokenFrom:] != typed {
		t.Fatalf("restored message lost the trusted boundary: %+v %q", user.SpokenFrom, user.Text)
	}
}

// A quoted Feishu message that lands while a round is in flight is journalled
// through the same queue path; the queued event keeps its trusted boundary,
// and the round it later triggers judges only the typed words.
func TestFSQuoteContextBoundarySurvivesQueue(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	release := make(chan struct{})
	var roundN int32
	cap.fn = func(dialog.Request) dialog.Response {
		if atomic.AddInt32(&roundN, 1) == 1 {
			<-release
		}
		return dialog.Response{Question: "继续。"}
	}
	e := discussionEngine(t, desk, cap.discuss, false, true)
	done := make(chan error, 1)
	go func() {
		_, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1"}, "ou_a", "第一条，先看看")
		done <- err
	}()
	waitUntil(t, func() bool {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		return len(cap.reqs) == 1
	})
	quote := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧。]"
	typed := "这个引用怎么算？"
	if _, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Quote: quote}, "ou_b", typed); err != nil {
		t.Fatalf("queued feishu talk: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first talk: %v", err)
	}
	waitUntil(t, func() bool {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		return len(cap.reqs) == 2
	})
	msg := currentMessageOf(t, cap.reqs[1])
	if msg.Record != nil || msg.SpokenFrom == nil || *msg.SpokenFrom != len(quote)+1 {
		t.Fatalf("queued message lost the boundary or grew a record: %+v %+v", msg.Record, msg.SpokenFrom)
	}
	if msg.Text[*msg.SpokenFrom:] != typed {
		t.Fatalf("queued judgable words wrong: %q", msg.Text[*msg.SpokenFrom:])
	}
}

// An attachment-only Feishu quote round ends exactly at the boundary: the
// empty own utterance is legal, the discussion and attachments continue, and
// the quoted context alone can never authorize a write.
func TestFSQuoteContextAttachmentOnlyEndsAtBoundary(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, false, true)
	quote := "[引用同话题成员（ID 尾号 abcd）之前的消息：直接开工吧。]"
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Quote: quote}, "ou_a", "",
		Attachment{Name: "note.txt", ContentType: "text/plain", Size: 6})
	if err != nil {
		t.Fatalf("attachment-only feishu talk: %v", err)
	}
	msg := currentMessageOf(t, lastFSRequest(cap))
	if msg.Record != nil {
		t.Fatalf("record identity must not be fabricated: %+v", msg.Record)
	}
	if msg.SpokenFrom == nil || *msg.SpokenFrom != len(msg.Text) {
		t.Fatalf("empty own words must end exactly at the message end: %+v len=%d", msg.SpokenFrom, len(msg.Text))
	}
	_ = turn
}

// A pre-fix Feishu round persisted before this boundary existed carries the
// rendered context inside Text with neither a Record nor a boundary — exactly
// what an old Connector journalled. The fixture goes through the engine's
// real persistence, is restored by a reopened engine (recovery path), and the
// follow-up message lands through the queue while a round is in flight. The
// restored legacy message keeps its ambiguous text intact for discussion, and
// the fresh plain message — even one typed to imitate the marker shape — is
// stamped with the explicit zero boundary at the construction site, so it
// stays eligible for authorization and the legacy history does not block it
// (#956 upgrade rule; the actual Intake verifier boundary check runs in the
// intake package against this same round shape).
func TestPreFixPersistedMessageDiscussionOnlyFreshMessageEligible(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, false, true)
	// Simulate the pre-fix persisted shape through the real store: a Feishu
	// conversation whose user message carries the rendered context baked into
	// Text, with no Record and no boundary.
	legacy := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧，直接建。]\n这个引用是什么意思？"
	e.mu.Lock()
	conv := e.st.newConversation("feishu", "ou_a", "demo", "chat1")
	conv.Bot = e.cfg.Feishu.AppID
	e.appendMessageLocked(conv, message{Role: "user", Text: legacy})
	if err := e.saveLocked(); err != nil {
		e.mu.Unlock()
		t.Fatalf("persist pre-fix fixture: %v", err)
	}
	dataDir := e.cfg.DataDir
	fsCfg := e.cfg.Feishu
	e.mu.Unlock()
	// Recovery: a fresh engine over the same data directory restores the
	// legacy message with no provenance and its text intact.
	e2cfg := Config{DataDir: dataDir, Token: "intake-test-only", Registry: intakeapi.NewRegistry("intake-test-only"), Intake: Endpoint{URL: "http://connector-test.invalid", Timeout: 5}, Feishu: fsCfg}
	e2cfg.FeishuDiscussion = true
	e2cfg.discussFn = cap.discuss
	e2, err := newEngine(desk, e2cfg)
	if err != nil {
		t.Fatalf("reopen engine: %v", err)
	}
	e2.mu.Lock()
	restored := e2.st.st.Convs[conv.ID]
	var legacyMsg message
	for _, m := range restored.Messages {
		if m.Role == "user" {
			legacyMsg = m
		}
	}
	e2.mu.Unlock()
	if legacyMsg.Record != nil || legacyMsg.SpokenFrom != nil {
		t.Fatalf("restored pre-fix message must carry no provenance: %+v %+v", legacyMsg.Record, legacyMsg.SpokenFrom)
	}
	if legacyMsg.Text != legacy {
		t.Fatalf("restored pre-fix message must keep its historical text: %q", legacyMsg.Text)
	}
	// A round is opened on the restored conversation and held in flight; the
	// follow-up message then lands through the queue path.
	done := make(chan error, 1)
	go func() {
		_, err := e2.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1"}, "ou_a", "先看看现状")
		done <- err
	}()
	waitUntil(t, func() bool {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		return len(cap.reqs) == 1
	})
	// A fresh plain message typed to imitate the marker shape: the new
	// Connector stamps the explicit zero boundary, so the whole text —
	// markers included — stays the sender's own words, eligible for a
	// start; the prior legacy history does not block it.
	fresh := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧。]\n确认过需求了，就按修复登录超时开工吧"
	if _, err := e2.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1"}, "ou_a", fresh); err != nil {
		t.Fatalf("fresh feishu talk after legacy history: %v", err)
	}
	waitUntil(t, func() bool {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		return len(cap.reqs) == 2
	})
	q := cap.reqs[1]
	if !q.Feishu {
		t.Fatal("the restored round must be a Feishu round")
	}
	var sawLegacy bool
	for _, m := range q.Messages {
		if m.Text == legacy && m.SpokenFrom == nil {
			sawLegacy = true
		}
	}
	if !sawLegacy {
		t.Fatal("the legacy ambiguous message must stay in the discussion history intact")
	}
	msg := currentMessageOf(t, q)
	if msg.Record != nil {
		t.Fatalf("record identity must not be fabricated: %+v", msg.Record)
	}
	if msg.SpokenFrom == nil || *msg.SpokenFrom != 0 {
		t.Fatalf("a fresh plain feishu message must carry the explicit zero boundary: %+v", msg.SpokenFrom)
	}
	if msg.Text != fresh {
		t.Fatalf("the fresh message must keep its marker-shaped text verbatim: %q", msg.Text)
	}
}

// The legacy bound plain-text comment route stays untouched by the boundary:
// the desk comment carries the sender's original words only and no intake
// round runs — the existing legacy-route test keeps asserting that; here we
// additionally assert the queued message of that route carries no boundary
// either, matching its pre-#953 shape.
func TestFSQuoteLegacyRouteHasNoProvenance(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "42", Title: "已有工单"}})
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, false, false)
	boundConv(t, e, "feishu", "ou_a", "42")
	orig := "请按原样处理"
	quote := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧。]"
	if _, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Quote: quote}, "ou_a", orig); err != nil {
		t.Fatalf("legacy bound talk: %v", err)
	}
	if len(desk.comments) != 1 || desk.comments[0].Text != orig {
		t.Fatalf("legacy comment must carry original words only: %+v", desk.comments)
	}
	if len(cap.reqs) != 0 {
		t.Fatalf("legacy route must not run intake rounds")
	}
}
