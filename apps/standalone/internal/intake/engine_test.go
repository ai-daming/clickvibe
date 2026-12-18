package intake

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

const testDraftJSON = `{"title":"修复登录超时","body":"## Problem & Evidence\n- unknown\n\n## Goal\n- 修复登录超时\n\n## Non-goals\n- 无\n\n## Acceptance Criteria\n- [ ] 登录不再超时\n\n## Dependencies\n- None\n\nArchitecture impact: none"}`

// duplicateDraftJSON returns testDraftJSON augmented with a machine-provided
// "duplicates" array of issue IDs, simulating model-judged duplicates.
func duplicateDraftJSON(ids ...string) string {
	buf, _ := json.Marshal(ids)
	return `{"duplicates":` + string(buf) + `,` + strings.TrimPrefix(testDraftJSON, "{")
}

func draftScript(reply string) []string {
	if !strings.HasPrefix(reply, "{") {
		return []string{"/bin/sh", "-c", `cat >/dev/null; printf '%s' "$1"`, "question", reply}
	}
	return []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_draft","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 草稿已交给你确认。`, "draft", reply}
}

func mustEngine(t *testing.T, desk *mockDesk, argv []string, dataDir string) *Engine {
	t.Helper()
	cfg := Config{DataDir: dataDir, Model: argv, ModelTimeout: 10}
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return e
}

func TestTalkDraftAndConfirm(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "修复登录超时问题"}})
	e := mustEngine(t, desk, draftScript(duplicateDraftJSON("d1")), "")

	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "登录总是超时，需要修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if turn.Draft == nil || turn.Draft.Version != 1 {
		t.Fatalf("expected draft v1, got %+v", turn)
	}
	if len(turn.Draft.Duplicates) != 1 || turn.Draft.Duplicates[0].ID != "d1" {
		t.Fatalf("expected duplicate d1, got %+v", turn.Draft.Duplicates)
	}

	// Confirm without acknowledging duplicates must be refused.
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "相似") {
		t.Fatalf("expected dedup ack error, got %v", err)
	}

	issue, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, []string{"d1"})
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if issue.ID == "" {
		t.Fatal("expected created issue")
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected one create, got %d", len(desk.created))
	}

	// Same version confirmed again must be idempotent.
	again, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, []string{"d1"})
	if err != nil || again.ID != issue.ID {
		t.Fatalf("idempotent confirm failed: %v %v", again, err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("duplicate create observed: %d", len(desk.created))
	}
}

func TestTalkFollowUpVersionExpiry(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn1, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "第一个需求"})
	if err != nil {
		t.Fatalf("talk1: %v", err)
	}
	turn2, err := e.Talk(context.Background(), TalkInput{ConversationID: turn1.ConversationID, Project: "demo", User: "alice", Text: "再改一下标题"})
	if err != nil {
		t.Fatalf("talk2: %v", err)
	}
	if turn2.Draft == nil || turn2.Draft.Version != 2 {
		t.Fatalf("expected draft v2, got %+v", turn2)
	}
	if _, err := e.Confirm(context.Background(), "alice", turn1.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "过期") {
		t.Fatalf("expected version expiry error, got %v", err)
	}
	issue, err := e.Confirm(context.Background(), "alice", turn1.ConversationID, 2, nil)
	if err != nil {
		t.Fatalf("confirm v2: %v", err)
	}
	if issue.ID == "" {
		t.Fatal("expected issue")
	}
}

func TestConfirmCrossUserForbidden(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if _, err := e.Confirm(context.Background(), "bob", turn.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "无权") {
		t.Fatalf("expected ownership error, got %v", err)
	}
	conv, err := e.Conversation("bob", turn.ConversationID)
	if err == nil || conv != nil {
		t.Fatal("expected conversation read to be forbidden for bob")
	}
}

func TestDirectCreateIdempotent(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, nil, "")
	i1, err := e.DirectCreate(context.Background(), "demo", "标题", "正文")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	i2, err := e.DirectCreate(context.Background(), "demo", "标题", "正文")
	if err != nil || i2.ID != i1.ID {
		t.Fatalf("expected idempotent create: %v %v", i2, err)
	}
	i3, err := e.DirectCreate(context.Background(), "demo", "标题", "正文二")
	if err != nil || i3.ID == i1.ID {
		t.Fatalf("expected distinct issue: %v", i3)
	}
	if len(desk.created) != 2 {
		t.Fatalf("expected two creates, got %d", len(desk.created))
	}
}

func TestConfirmConcurrentDoubleClick(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	var wg sync.WaitGroup
	ids := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			is, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil)
			if err != nil {
				t.Errorf("confirm %d: %v", i, err)
				return
			}
			ids[i] = is.ID
		}(i)
	}
	wg.Wait()
	if ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("concurrent confirms diverged: %v", ids)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected single create, got %d", len(desk.created))
	}
}

func TestDeskFailureSanitizedAndRetry(t *testing.T) {
	desk := newMockDesk()
	desk.createErr = errors.New("git remote: token=s3cret password=sup3rsecret rejected\nsecond line\nthird line of noise https://user:pw@host/ and Authorization: Bearer brt_abc.def")
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	_, err = e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil)
	if err == nil {
		t.Fatal("expected desk error")
	}
	msg := err.Error()
	for _, leak := range []string{"s3cret", "sup3rsecret", "user:pw@host", "brt_abc.def", "\n"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("cause leaked %q: %q", leak, msg)
		}
	}
	if !strings.Contains(msg, "[已脱敏]") {
		t.Fatalf("expected redaction marker: %q", msg)
	}
	if !strings.Contains(msg, "建单") {
		t.Fatalf("phase missing: %q", msg)
	}
	// Retry with the same stable request ID must reuse it after the desk heals.
	desk.mu.Lock()
	desk.createErr = nil
	desk.mu.Unlock()
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil); err != nil {
		t.Fatalf("retry confirm: %v", err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected one create after retry, got %d", len(desk.created))
	}
}

func TestModelDisabledTalk(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, nil, "")
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err == nil || !strings.Contains(err.Error(), "模型未配置") {
		t.Fatalf("expected disabled-model error, got %v", err)
	}
	// Direct create still works with the model disabled.
	if _, err := e.DirectCreate(context.Background(), "demo", "t", "b"); err != nil {
		t.Fatalf("direct create: %v", err)
	}
}

func TestQuestionTurn(t *testing.T) {
	desk := newMockDesk()
	q := `目标分支是什么？`
	e := mustEngine(t, desk, draftScript(q), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if turn.Draft != nil || turn.Question == "" {
		t.Fatalf("expected question turn, got %+v", turn)
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	issue, err := e.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}

	e2 := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	conv, err := e2.Conversation("alice", turn.ConversationID)
	if err != nil || conv == nil {
		t.Fatalf("conversation lost after restart: %v", err)
	}
	if conv.IssueID != issue.ID {
		t.Fatalf("issue binding lost: %q", conv.IssueID)
	}
	// The recorded confirm still dedups after restart.
	again, err := e2.Confirm(context.Background(), "alice", turn.ConversationID, 1, nil)
	if err != nil || again.ID != issue.ID {
		t.Fatalf("confirm after restart not idempotent: %v %v", again, err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected single create across restart, got %d", len(desk.created))
	}
}

func TestDirectCreateValidation(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, nil, "")
	if _, err := e.DirectCreate(context.Background(), "", "t", "b"); err == nil {
		t.Fatal("expected project required")
	}
	if _, err := e.DirectCreate(context.Background(), "demo", "", "b"); err == nil {
		t.Fatal("expected title required")
	}
	long := strings.Repeat("长", 400)
	if _, err := e.DirectCreate(context.Background(), "demo", long, "b"); err == nil {
		t.Fatal("expected title bound")
	}
}

func TestFeishuConversationBinding(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc_1", Root: "om_1"}, "ou_a", "需求")
	if err != nil {
		t.Fatalf("talkByFeishu: %v", err)
	}
	turn2, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc_1", Root: "om_1"}, "ou_a", "补充说明")
	if err != nil || turn2.ConversationID != turn.ConversationID {
		t.Fatalf("expected same conversation: %v vs %v", turn2.ConversationID, turn.ConversationID)
	}
	// A different sender in the same chat gets an independent conversation.
	turn3, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc_1", Root: "om_2"}, "ou_b", "需求")
	if err != nil || turn3.ConversationID == turn.ConversationID {
		t.Fatalf("expected separate conversation per sender: %v", turn3.ConversationID)
	}
	if _, err := e.Confirm(context.Background(), "ou_b", turn.ConversationID, 1, nil); err == nil {
		t.Fatal("expected cross-user confirm refusal for feishu conversation")
	}
}

// The bound reply is the desk's fixed status template for every status but
// running, where the Lead answers in the thread itself and the reply stays
// empty. The user's words always reach the issue as one comment; no action
// ever runs.
func TestBoundTalkStatusTemplates(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		item  protocol.Item
		want  []string
		empty bool
	}{
		{"running", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running"}, nil, true},
		{"available", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "available"}, []string{"#d1", "等待 Team 领取"}, false},
		{"needs_input", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input", Detail: "缺少测试账号"}, []string{"#d1", "正在等待你的答复", "缺少测试账号"}, false},
		{"approval", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "approval", PR: protocol.PR{URL: "https://pr"}}, []string{"#d1", "等待批准合并", "https://pr"}, false},
		{"paused", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"}, []string{"#d1", "已暂停"}, false},
		{"closed", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "closed"}, []string{"#d1", "已关闭"}, false},
		{"done", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "closed", PR: protocol.PR{Merged: true, URL: "https://pr"}}, []string{"#d1", "已完成", "https://pr"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			desk := newMockDesk()
			desk.addItem("demo", tc.item)
			e := mustEngine(t, desk, nil, "")
			e.mu.Lock()
			c := e.st.newConversation("web", "alice", "demo", "")
			c.IssueID = "d1"
			e.mu.Unlock()
			// The bound status template is served on the issue page address;
			// the old private conversation_id path is refused instead.
			turn, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: c.IssueID, User: "alice", Text: "怎么样了？"})
			if err != nil {
				t.Fatal(err)
			}
			if turn.Item == nil || turn.Item.Issue.ID != "d1" {
				t.Fatalf("expected the desk item, got %+v", turn.Item)
			}
			if tc.empty {
				if turn.Reply != "" {
					t.Fatalf("a running issue must not reply, got %q", turn.Reply)
				}
			}
			for _, w := range tc.want {
				if !strings.Contains(turn.Reply, w) {
					t.Fatalf("reply %q missing %q", turn.Reply, w)
				}
			}
			if len(desk.comments) != 1 || desk.comments[0].Text != "怎么样了？" || desk.comments[0].Role != "user" {
				t.Fatalf("comment: %+v", desk.comments)
			}
			if len(desk.acts) != 0 {
				t.Fatal(desk.acts)
			}
		})
	}
}

// After a successful create, a failed status read must neither re-create
// nor invent a status: the reply reports the create honestly and says the
// status is unconfirmed.
func TestCreateStatusReadFailureIsHonest(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, discussionModel(t), "")
	fd := &failDesk{mockDesk: desk, itemErr: errors.New("desk unavailable\nauth failed with s3cret")}
	e.desk = fd
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "按这个方案开始吧"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected one create, got %d", len(desk.created))
	}
	if turn.Item == nil || turn.Item.Issue.ID != desk.created[0].ID || turn.Item.Status != "" {
		t.Fatalf("expected the created item without an invented status: %+v", turn.Item)
	}
	if !strings.Contains(turn.Reply, "已创建 Issue") || !strings.Contains(turn.Reply, "状态暂时无法确认") || strings.Contains(turn.Reply, "s3cret") {
		t.Fatalf("honest create reply: %q", turn.Reply)
	}
	// The recorded confirm keeps the retry idempotent: no second create.
	if _, err := e.Confirm(ctx, "alice", turn.ConversationID, 1, nil); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("a status failure must not re-create: %d", len(desk.created))
	}
}
