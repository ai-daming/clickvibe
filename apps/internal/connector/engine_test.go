package connector

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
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
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_draft","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 草稿已交给你确认。`, "draft", reply}
}

func mustEngine(t *testing.T, desk *mockDesk, argv []string, dataDir string) *Engine {
	t.Helper()
	cfg := testIntake(t, argv)
	cfg.DataDir = dataDir
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return e
}

func TestDirectCreateWithoutModel(t *testing.T) {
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
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err == nil || !strings.Contains(err.Error(), "模型未配置") {
		t.Fatalf("expected disabled-model error, got %v", err)
	}
	// Direct create still works with the model disabled.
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
		{"needs_input", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input", Detail: "缺少测试账号", Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q", Question: "缺少测试账号"}}, []string{"#d1", "正在等待你的答复", "缺少测试账号"}, false},
		{"approval", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "approval", PR: protocol.PR{URL: "https://pr"}}, []string{"#d1", "等待批准合并", "https://pr"}, false},
		{"paused", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused"}, []string{"#d1", "已暂停"}, false},
		{"closed", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "closed"}, []string{"#d1", "已关闭"}, false},
		{"done", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "closed", PR: protocol.PR{Merged: true, URL: "https://pr"}}, []string{"#d1", "已完成", "https://pr"}, false},
		// The blocked checks wait speaks through the persisted wait line in
		// Detail — a genuine CI wait and an external fault each read as what
		// they are, with no duplicated wait sentence beside the line (#663).
		{"checks wait", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "checks",
			Detail: "正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行"},
			[]string{"#d1", "正在等待 CI 检查完成", "apps", "已查询 2 次"}, false},
		{"checks fault", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "checks",
			Detail: "外部服务暂时不可用，自动退避等待（第 3 次，将于 2026-12-22 10:20:20 自动重试，无需人工介入）：gh: HTTP 429: rate limit exceeded"},
			[]string{"#d1", "速率限制"}, false},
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
			if tc.name == "checks wait" && (strings.Count(turn.Reply, "正在等待 CI 检查完成") != 1 || strings.Contains(turn.Reply, "复检")) {
				t.Fatalf("the wait sentence must appear exactly once and never read as a re-run: %q", turn.Reply)
			}
			if tc.name == "checks fault" && strings.Contains(turn.Reply, "正在等待 CI 检查完成") {
				t.Fatalf("a faulted checks wait never reads as a healthy CI wait: %q", turn.Reply)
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
