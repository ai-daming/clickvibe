package connector

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// discussionEngine constructs an engine with explicit #952 channel opt-ins.
func discussionEngine(t *testing.T, desk *mockDesk, fn discussFunc, web, fs bool) *Engine {
	t.Helper()
	e := stubEngine(t, desk, fn, t.TempDir())
	e.cfg.WebDiscussion = web
	e.cfg.FeishuDiscussion = fs
	return e
}

// boundConv creates a conversation already associated with the given issues;
// the first association occupies the legacy single-binding fields.
func boundConv(t *testing.T, e *Engine, kind, user string, ids ...string) *conversation {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	chat := ""
	if kind == "feishu" {
		chat = "chat1"
	}
	c := e.st.newConversation(kind, user, "demo", chat)
	if kind == "feishu" {
		c.Bot = e.cfg.Feishu.AppID
	}
	c.IssueID, c.IssueURL = ids[0], "https://example.test/demo/issues/"+ids[0]
	for _, id := range ids[1:] {
		c.associateIssue(id, "https://example.test/demo/issues/"+id, e.st.now())
	}
	return c
}

// Web opt-in: a bound conversation keeps running Intake rounds with the
// associated issue context, and ordinary questions never become desk
// comments.
func TestWebOptInContinuesDiscussionOnBoundConversation(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "42", Title: "已合并的任务"}})
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "产品、测试与模型已覆盖。"}
	}}
	e := discussionEngine(t, desk, cap.discuss, true, false)
	c := boundConv(t, e, "web", "alice", "42", "43")
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "产品完成度如何？"})
	if err != nil {
		t.Fatalf("bound talk: %v", err)
	}
	if turn.Question == "" {
		t.Fatalf("expected intake round, got %+v", turn)
	}
	cap.mu.Lock()
	q := cap.reqs[len(cap.reqs)-1]
	n := len(cap.reqs)
	cap.mu.Unlock()
	// The request carries the persisted association scope; Intake verifies
	// each ID with its own authenticated reads.
	if len(q.Issues) != 2 || q.Issues[0] != "42" || q.Issues[1] != "43" {
		t.Fatalf("request issues = %v, want persisted [42 43]", q.Issues)
	}
	if len(desk.comments) != 0 {
		t.Fatalf("提问不得写评论: %+v", desk.comments)
	}
	// 同一对话再次发言，关联保留。
	if _, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "刚才问了什么？"}); err != nil {
		t.Fatalf("second round: %v", err)
	}
	cap.mu.Lock()
	got := len(cap.reqs)
	cap.mu.Unlock()
	if got != n+1 {
		t.Fatalf("expected one more intake round, got %d", got)
	}
	if len(desk.comments) != 0 {
		t.Fatalf("追问不得写评论: %+v", desk.comments)
	}
	e.mu.Lock()
	ids := e.st.st.Convs[c.ID].issueIDs()
	e.mu.Unlock()
	if len(ids) != 2 || ids[0] != "42" || ids[1] != "43" {
		t.Fatalf("associations must survive discussion rounds: %v", ids)
	}
}

// Legacy default: a bound Web conversation still refuses the model route.
func TestWebLegacyDefaultRefusesBoundTalk(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, false, false)
	c := boundConv(t, e, "web", "alice", "42")
	_, err := e.Talk(context.Background(), TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "继续"})
	if err == nil || !strings.Contains(err.Error(), "会话已绑定") {
		t.Fatalf("legacy must refuse bound talk, got %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.reqs) != 0 {
		t.Fatalf("legacy must not run intake rounds, got %d", len(cap.reqs))
	}
}

// ConvView reports continued_discussion only when Web is opted in; the
// issues array includes the legacy first binding.
func TestConvViewContinuedDiscussionAndIssues(t *testing.T) {
	on := discussionEngine(t, newMockDesk(), nil, true, false)
	off := discussionEngine(t, newMockDesk(), nil, false, false)
	ids := map[*Engine]string{}
	for _, e := range []*Engine{on, off} {
		c := boundConv(t, e, "web", "alice", "42", "43")
		ids[e] = c.ID
	}
	vOn, err := on.Conversation("alice", ids[on])
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if !vOn.ContinuedDiscussion {
		t.Fatal("opted-in view must report continued_discussion")
	}
	if len(vOn.Issues) != 2 || vOn.Issues[0].ID != "42" || vOn.Issues[1].ID != "43" {
		t.Fatalf("issues view = %+v, want [42 43]", vOn.Issues)
	}
	vOff, err := off.Conversation("alice", ids[off])
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if vOff.ContinuedDiscussion {
		t.Fatal("legacy view must not report continued_discussion")
	}
	if len(vOff.Issues) != 2 {
		t.Fatalf("legacy view still lists associations, got %+v", vOff.Issues)
	}
}

// An unbound owner-private conversation also reports continued_discussion
// when Web is opted in: its ordinary message may create and then discuss,
// and after an outage the history is the reconciliation surface. Off-channel
// legacy views keep omitting the flag. Includes the first-message disabled/
// kept case: the input is journalled with a stable id and the view still
// reports the flag so the client can settle the message from history.
func TestConvViewUnboundContinuedDiscussionAfterKeptInput(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, true, false)
	e.cfg.Intake.URL = ""
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "第一次提问"})
	status, phase := phaseOf(t, err)
	if status != 503 || phase != "discuss" {
		t.Fatalf("expected 503/discuss, got %d/%s (%v)", status, phase, err)
	}
	if turn.ConversationID != "" || turn.Reply != "" || turn.Question != "" || turn.Item != nil {
		t.Fatalf("disabled first message must not return a turn: %+v", turn)
	}
	e.mu.Lock()
	var convID string
	for id, cv := range e.st.st.Convs {
		if cv.User == "alice" {
			convID = id
		}
	}
	e.mu.Unlock()
	if convID == "" {
		t.Fatal("conversation must exist")
	}
	v, err := e.Conversation("alice", convID)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if !v.ContinuedDiscussion {
		t.Fatal("unbound opted-in view must report continued_discussion")
	}
	var kept bool
	for _, m := range v.Messages {
		if m.Role == "user" && m.Text == "第一次提问" && m.ID != "" {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("kept input must be visible in history: %+v", v.Messages)
	}
	if len(v.Issues) != 0 {
		t.Fatalf("unbound view must carry no issues, got %+v", v.Issues)
	}
	// Off-channel legacy: an unbound conversation still talks normally, and
	// the view keeps omitting the flag.
	legacy := discussionEngine(t, newMockDesk(), cap.discuss, false, false)
	lt, err := legacy.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "legacy 提问"})
	if err != nil {
		t.Fatalf("legacy talk: %v", err)
	}
	lv, err := legacy.Conversation("alice", lt.ConversationID)
	if err != nil {
		t.Fatalf("legacy conversation: %v", err)
	}
	if lv.ContinuedDiscussion {
		t.Fatal("legacy unbound view must not report continued_discussion")
	}
}

// Feishu opt-in: ordinary text in a bound topic is an Intake round with the
// verified issue context — never a desk comment, also when Intake is down.
func TestFeishuOptInDiscussionNoPublicComment(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "42", Title: "已合并的任务"}})
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "已按工单 #42 的情况回答。"}
	}}
	e := discussionEngine(t, desk, cap.discuss, false, true)
	c := boundConv(t, e, "feishu", "ou_a", "42")
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Root: "r1"}, "ou_a", "这个工单测试覆盖了吗？")
	if err != nil {
		t.Fatalf("bound feishu talk: %v", err)
	}
	if turn.Question == "" {
		t.Fatalf("expected intake round, got %+v", turn)
	}
	cap.mu.Lock()
	q := cap.reqs[len(cap.reqs)-1]
	cap.mu.Unlock()
	if len(q.Issues) != 1 || q.Issues[0] != "42" {
		t.Fatalf("request issues = %v, want [42]", q.Issues)
	}
	if q.Feishu != true {
		t.Fatal("feishu round must keep its channel flag")
	}
	if len(desk.comments) != 0 {
		t.Fatalf("普通消息不得退化为公开评论: %+v", desk.comments)
	}
	if c.Root != "r1" {
		t.Fatalf("topic root must stay recorded, got %q", c.Root)
	}
}

// Feishu legacy default: bound topic keeps posting ordinary text as a
// comment through boundTurnLocked.
func TestFeishuLegacyDefaultStillComments(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "42", Title: "已有工单"}})
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, false, false)
	boundConv(t, e, "feishu", "ou_a", "42")
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1"}, "ou_a", "补充信息")
	if err != nil {
		t.Fatalf("legacy bound feishu talk: %v", err)
	}
	if turn.Item == nil {
		t.Fatalf("legacy path returns the desk status, got %+v", turn)
	}
	if len(desk.comments) != 1 {
		t.Fatalf("legacy must comment once, got %+v", desk.comments)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.reqs) != 0 {
		t.Fatal("legacy must not run intake rounds")
	}
}

// 讨论服务停用时保留输入：opted-in channel keeps the message in history and
// never posts it as a public comment.
type downCase struct {
	kind string
	web  bool
	fs   bool
	talk func(e *Engine, id string) error
}

func TestDiscussionDownKeepsInputWithoutComment(t *testing.T) {
	for _, tc := range []downCase{
		{kind: "web", web: true, talk: func(e *Engine, id string) error {
			_, err := e.Talk(context.Background(), TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: "继续"})
			return err
		}},
		{kind: "feishu", fs: true, talk: func(e *Engine, id string) error {
			_, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1"}, "ou_a", "继续")
			return err
		}},
	} {
		desk := newMockDesk()
		e := discussionEngine(t, desk, nil, tc.web, tc.fs)
		// Remove the Intake endpoint: discussion service down.
		e.cfg.Intake = Endpoint{}
		user := "alice"
		if tc.kind == "feishu" {
			user = "ou_a"
		}
		c := boundConv(t, e, tc.kind, user, "42")
		err := tc.talk(e, c.ID)
		if err == nil || !strings.Contains(err.Error(), "讨论未启用") {
			t.Fatalf("%s: expected disabled error, got %v", tc.kind, err)
		}
		e.mu.Lock()
		msgs := len(e.st.st.Convs[c.ID].Messages)
		e.mu.Unlock()
		if msgs == 0 {
			t.Fatalf("%s: 输入必须保留在会话历史里", tc.kind)
		}
		if len(desk.comments) != 0 {
			t.Fatalf("%s: 服务停用不得退化为公开评论: %+v", tc.kind, desk.comments)
		}
	}
}

// The request always carries the conversation's own persisted association
// scope — never a topic owner's or another participant's context — and the
// engine performs no desk reads for it under the lock.
func TestRequestIssuesCarryPersistedScope(t *testing.T) {
	desk := newMockDesk()
	desk.itemGate = make(chan struct{})
	close(desk.itemGate)
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, true, false)
	c := boundConv(t, e, "web", "alice", "42", "43")
	_, err := e.Talk(context.Background(), TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "进行中吗？"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.reqs) == 0 {
		t.Fatal("round must run")
	}
	if q := cap.reqs[len(cap.reqs)-1]; len(q.Issues) != 2 || q.Issues[0] != "42" || q.Issues[1] != "43" {
		t.Fatalf("request issues = %v, want persisted [42 43]", q.Issues)
	}
}

// A group participant's ordinary message in a bound topic never inherits the
// owner's association or authority: their conversation stays unassociated,
// the round carries no issue scope, and no desk comment is written.
func TestFeishuParticipantNoInheritedContext(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "已有工单"}})
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "收到。"}
	}}
	e := discussionEngine(t, desk, cap.discuss, false, true)
	// The topic owner's conversation is bound to d1.
	boundConv(t, e, "feishu", "ou_a", "d1")
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1", Root: "om_root1"}, "ou_b", "我也遇到了")
	if err != nil {
		t.Fatalf("participant talk: %v", err)
	}
	if turn.Question == "" {
		t.Fatalf("expected intake round, got %+v", turn)
	}
	cap.mu.Lock()
	q := cap.reqs[len(cap.reqs)-1]
	cap.mu.Unlock()
	if len(q.Issues) != 0 {
		t.Fatalf("participant round must not inherit issue scope, got %v", q.Issues)
	}
	e.mu.Lock()
	var pc *conversation
	for _, c := range e.st.st.Convs {
		if c.User == "ou_b" {
			pc = c
		}
	}
	ids := pc.issueIDs()
	e.mu.Unlock()
	if len(ids) != 0 {
		t.Fatalf("participant conversation must stay unassociated, got %v", ids)
	}
	if len(desk.comments) != 0 {
		t.Fatalf("ordinary text must not become a desk comment: %+v", desk.comments)
	}
}

// Real create chain, real model scripts: a second explicit start on an
// opted-in conversation appends one more association instead of refusing;
// the legacy default still replies without creating.
func TestStartDevelopmentSecondIssueAppendsAssociation(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, readyScript("范围已经清楚了。"), t.TempDir())
	e.cfg.WebDiscussion = true
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || !turn.ReadyToDevelop || turn.DevRound == "" {
		t.Fatalf("ready round: %+v %v", turn, err)
	}
	e.cfg.setModel(t, createScript(t, "修复登录超时", testDraftBody, ""))
	first, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, "")
	if err != nil || first.Item == nil {
		t.Fatalf("first start: %+v %v", first, err)
	}
	e.mu.Lock()
	id := e.st.st.Convs[first.ConversationID].IssueID
	e.mu.Unlock()
	if id != first.Item.Issue.ID {
		t.Fatalf("legacy first binding must stay: %q vs %q", id, first.Item.Issue.ID)
	}
	// New ready round, then a second explicit start.
	e.cfg.setModel(t, readyScript("第二个范围也清楚了。"))
	turn2, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "再加一个：统一日志格式"})
	if err != nil || !turn2.ReadyToDevelop || turn2.DevRound == "" {
		t.Fatalf("second ready round: %+v %v", turn2, err)
	}
	e.cfg.setModel(t, createScript(t, "统一日志格式", testDraftBody, ""))
	second, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn2.DevRound, "")
	if err != nil || second.Item == nil {
		t.Fatalf("second start: %+v %v", second, err)
	}
	if second.Item.Issue.ID == first.Item.Issue.ID {
		t.Fatal("second start must create a distinct issue")
	}
	e.mu.Lock()
	ids := e.st.st.Convs[turn.ConversationID].issueIDs()
	e.mu.Unlock()
	if len(ids) != 2 || ids[0] != first.Item.Issue.ID || ids[1] != second.Item.Issue.ID {
		t.Fatalf("associations = %v, want first then second", ids)
	}
	if len(desk.created) != 2 {
		t.Fatalf("expected exactly two creates, got %+v", desk.created)
	}
}

// Legacy default: a repeated explicit start on a bound conversation never
// creates a second issue.
func TestStartDevelopmentLegacyStillRefusesBound(t *testing.T) {
	desk := newMockDesk()
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "范围已经清楚了。", Ready: true}
	}}
	e := discussionEngine(t, desk, cap.discuss, false, false)
	c := boundConv(t, e, "web", "alice", "42")
	turn, err := e.StartDevelopment(context.Background(), "alice", c.ID, "any-round", "")
	if err != nil {
		t.Fatalf("legacy start on bound conv: %v", err)
	}
	if !strings.Contains(turn.Reply, "无需重复开工") {
		t.Fatalf("legacy reply = %q", turn.Reply)
	}
	if len(desk.created) != 0 {
		t.Fatalf("legacy must not create, got %+v", desk.created)
	}
}

// Opted-in reuse appends a further association; legacy reuse on a bound
// conversation still refuses.
func TestReuseOnBoundConversationByOptIn(t *testing.T) {
	newBound := func(e *Engine) *conversation {
		return boundConv(t, e, "web", "alice", "42")
	}
	for _, tc := range []struct {
		name    string
		web     bool
		wantErr string
		wantIDs []string
	}{
		{name: "legacy", web: false, wantErr: "会话已绑定"},
		{name: "opted-in", web: true, wantIDs: []string{"42", "d1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desk := newMockDesk()
			desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "修复登录超时"}})
			e := discussionEngine(t, desk, func(context.Context, dialog.Request) (dialog.Response, error) {
				return dialog.Response{Draft: &dialog.Draft{
					Version: 2, RequestID: "r2",
					Title:      "修复登录超时",
					Body:       "## Problem & Evidence\n- unknown\n\n## Goal\n- 修复\n\n## Non-goals\n- 无\n\n## Acceptance Criteria\n- [ ] 不再超时\n\n## Dependencies\n- None\nArchitecture impact: none",
					Duplicates: []Duplicate{{ID: "d1", Title: "修复登录超时"}},
				}}, nil
			}, tc.web, false)
			c := newBound(e)
			// A confirmable draft v2 with candidate d1, as the round above
			// would have produced; construct it directly through the same
			// state the round writes.
			e.mu.Lock()
			c.NextVersion = 3
			c.Drafts = append(c.Drafts, draft{Version: 2, RequestID: "r2", At: time.Now(),
				Title:      "修复登录超时",
				Body:       "## Problem & Evidence\n- unknown\n\n## Goal\n- 修复\n\n## Non-goals\n- 无\n\n## Acceptance Criteria\n- [ ] 不再超时\n\n## Dependencies\n- None\nArchitecture impact: none",
				Duplicates: []Duplicate{{ID: "d1", Title: "修复登录超时"}}})
			c.Confirmable = 2
			e.mu.Unlock()
			iss, err := e.Reuse(context.Background(), "alice", c.ID, 2, "d1")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected %q refusal, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil || iss.ID != "d1" {
				t.Fatalf("reuse: %v %v", iss, err)
			}
			e.mu.Lock()
			ids := e.st.st.Convs[c.ID].issueIDs()
			e.mu.Unlock()
			if len(ids) != len(tc.wantIDs) || ids[0] != tc.wantIDs[0] || ids[1] != tc.wantIDs[1] {
				t.Fatalf("associations = %v, want %v", ids, tc.wantIDs)
			}
		})
	}
}

// cardHubWith builds the real Feishu card harness with explicit #952 opt-ins
// and a stubbed discuss round.
func cardHubWith(t *testing.T, fake *cardFake, cap *captureStub, fs bool) (*feishuHub, *mockDesk) {
	t.Helper()
	desk := newMockDesk()
	desk.projects = []string{"demo"}
	cfg := Config{
		DataDir: t.TempDir(), Token: "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	cfg.discussFn = cap.discuss
	cfg.FeishuDiscussion = fs
	cfg.Feishu = FeishuConfig{
		BaseURL: fake.server(t).URL, AppID: "cli_card", AppSecret: "card-secret", VerificationToken: "vtok-card",
		Project: "demo", AllowedUsers: []string{"ou_a", "ou_b", "ou_app"}, Approvers: []string{"ou_app"},
	}
	eng, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return newFeishuHub(eng, cfg.Feishu), desk
}

// The real「开始开发」card callback on an opted-in, already-bound conversation
// reaches the engine and runs the authorized start round with the
// conversation's persisted issue scope.
func TestStartCardCallbackSecondIssue(t *testing.T) {
	fake := newCardFake()
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "本轮没有可建工单的内容。"}
	}}
	h, desk := cardHubWith(t, fake, cap, true)
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	h.eng.mu.Lock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root1" {
			c.DevRound = "round2"
		}
	}
	h.eng.mu.Unlock()
	b := cardBind{App: "cli_card", Project: "demo", Root: "om_root1", Round: "round2", Action: "start"}.signed("card-secret")
	resp := h.handleCardAction(cardEvent(t, "ev-s2", "cli_card", "oc_g", "om_c2", "ou_a", bindMap(t, b), nil))
	if !wantToast(resp, "success", "已受理") {
		t.Fatalf("callback toast: %+v", resp)
	}
	// The engine executed the authorized round (not a routing refusal).
	res := waitChan(t, fake.patches)
	if !strings.Contains(res.cardRaw, "尚未创建 Issue") {
		t.Fatalf("expected the engine's own answer on the card, got: %s", res.cardRaw)
	}
	cap.mu.Lock()
	q := cap.reqs[len(cap.reqs)-1]
	cap.mu.Unlock()
	if q.Event() != dialog.TriggerStart {
		t.Fatalf("callback must run a start round, got %q", q.Event())
	}
	if len(q.Issues) != 1 || q.Issues[0] != "d1" {
		t.Fatalf("start round issues = %v, want [d1]", q.Issues)
	}
	if len(desk.created) != 0 {
		t.Fatalf("refused round must not create: %+v", desk.created)
	}
}

// Legacy default: the same callback on a bound conversation never finds a
// startable conversation and creates nothing.
func TestStartCardCallbackLegacyRefusesBound(t *testing.T) {
	fake := newCardFake()
	cap := &captureStub{}
	h, desk := cardHubWith(t, fake, cap, false)
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	h.eng.mu.Lock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root1" {
			c.DevRound = "round2"
		}
	}
	h.eng.mu.Unlock()
	b := cardBind{App: "cli_card", Project: "demo", Root: "om_root1", Round: "round2", Action: "start"}.signed("card-secret")
	// The legacy filter no longer recognizes the bound conversation, so the
	// callback is refused before any round runs.
	if resp := h.handleCardAction(cardEvent(t, "ev-s3", "cli_card", "oc_g", "om_c3", "ou_a", bindMap(t, b), nil)); !wantToast(resp, "error", "仅原提出人") {
		t.Fatalf("legacy must refuse the bound conversation, got: %+v", resp)
	}
	fake.assertNoCard(t)
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.reqs) != 0 {
		t.Fatal("legacy must not run any round")
	}
	if len(desk.created) != 0 {
		t.Fatalf("legacy must not create: %+v", desk.created)
	}
}

// A second associated issue's action card reaches the same original topic
// with that exact issue bound; legacy routing sends nothing.
func TestSecondIssueCardReachesOriginalTopic(t *testing.T) {
	for _, tc := range []struct {
		name string
		fs   bool
		want bool
	}{{name: "legacy", fs: false, want: false}, {name: "opted-in", fs: true, want: true}} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newCardFake()
			cap := &captureStub{}
			h, desk := cardHubWith(t, fake, cap, tc.fs)
			bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
			if tc.fs {
				h.eng.mu.Lock()
				for _, c := range h.eng.st.st.Convs {
					if c.Root == "om_root1" {
						c.associateIssue("d2", "https://example.test/demo/issues/d2", h.eng.st.now())
					}
				}
				h.eng.mu.Unlock()
			}
			item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d2"}, Status: "needs_input",
				Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Question: "选 A 还是 B？", WaitID: "w-d2"}})
			ok, err := h.sendActions(context.Background(), "om_root1", "k-d2", item)
			if err != nil {
				t.Fatalf("sendActions: %v", err)
			}
			if !tc.want {
				if ok {
					t.Fatal("legacy must not deliver a second-issue card")
				}
				fake.assertNoCard(t)
				return
			}
			if !ok {
				t.Fatal("opted-in channel must deliver the second-issue card")
			}
			p := waitChan(t, fake.cards)
			buttons := cardButtons(t, p.cardRaw)
			b, okb := buttons["reply"]
			if !okb || b.Issue != "d2" || b.WaitID != "w-d2" {
				t.Fatalf("card must bind the exact second issue d2 and its wait: %+v", b)
			}
		})
	}
}

// Explicit feedback keeps its exact authorized target on an opted-in
// channel: the card reply action writes the desk reply for that issue while
// ordinary text stays private.
func TestFeishuOptInExplicitReplyTargetsDesk(t *testing.T) {
	fake := newCardFake()
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "收到。"}
	}}
	h, desk := cardHubWith(t, fake, cap, true)
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Question: "选 A 还是 B？", WaitID: "w-d1"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(context.Background(), "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	if resp := h.handleCardAction(cardEvent(t, "ev-r1", "cli_card", "oc_g", "om_c1", "ou_a", bindMap(t, buttons["reply"]), map[string]any{"feedback": "答复 B"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("accept toast: %+v", resp)
	}
	acts := waitActs(t, desk, 1)
	a := acts[0]
	if a.Action != "reply" || a.Issue != "d1" || strings.TrimSpace(a.Text) != "答复 B" {
		t.Fatalf("explicit reply must target d1 exactly, got %+v", a)
	}
}
