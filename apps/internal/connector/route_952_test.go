package connector

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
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
	// #43 is unknown to the desk: only verified associations reach Intake.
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
	if len(q.Issues) != 1 || q.Issues[0] != "42" {
		t.Fatalf("request issues = %v, want [42] only (verified)", q.Issues)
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

// A failed desk read never poisons the request: the verified association
// stays, the unreadable one drops out, and the round still runs.
func TestRequestIssuesOnlyVerified(t *testing.T) {
	desk := newMockDesk()
	desk.itemGate = make(chan struct{})
	close(desk.itemGate)
	cap := &captureStub{}
	e := discussionEngine(t, desk, cap.discuss, true, false)
	c := boundConv(t, e, "web", "alice", "42")
	_, err := e.Talk(context.Background(), TalkInput{ConversationID: c.ID, Project: "demo", User: "alice", Text: "进行中吗？"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.reqs) == 0 {
		t.Fatal("round must run")
	}
	if q := cap.reqs[len(cap.reqs)-1]; len(q.Issues) != 0 {
		t.Fatalf("unknown issue must be dropped from the request, got %v", q.Issues)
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
	first, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound)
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
	second, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn2.DevRound)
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
	turn, err := e.StartDevelopment(context.Background(), "alice", c.ID, "any-round")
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
