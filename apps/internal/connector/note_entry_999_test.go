package connector

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// relayRoundScript is the real-intake model CLI for one controlled-relay
// entry sequence: the discussion invoke for the HEIC round calls
// cv_ticket_note with the verbatim designated text, the isolated relay-intent
// qualification invoke (its prompt carries the <<<RELAY marker) grants the
// authorization, and any other round answers as a plain question.
func relayRoundScript(issue string) []string {
	args := `{"issue":"` + issue + `","text":"上传还要支持 HEIC"}`
	body := `P=$(mktemp); cat > "$P"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif grep -q 'HEIC' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":` + args + `}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '已按你的要求准备转交。'
else
  printf '该工单进行中，等你确认选方案 A 还是方案 B。'
fi
`
	return []string{"/bin/sh", "-c", body, "relay", issue}
}

// issueTestShellQuoteLocal embeds a JSON fragment into a single-quoted shell
// word.
func issueTestShellQuoteLocal(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\\''`) + "'"
}

// relayTodo asserts the desk's waiting todo state: the same open question
// (QuestionID) on the item plus exactly the original waiting comment with
// its A/B options — a relay sequence must never clear or rewrite it.
func relayTodo(t *testing.T, desk *mockDesk, project, issueID string, before protocol.Item, beforeComments int) {
	t.Helper()
	items, err := desk.Items(context.Background(), project)
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	var cur *protocol.Item
	for i := range items {
		if items[i].Issue.ID == issueID {
			cur = &items[i]
		}
	}
	if cur == nil {
		t.Fatalf("todo item for #%s disappeared", issueID)
	}
	if cur.QuestionID != before.QuestionID || cur.Status != before.Status {
		t.Fatalf("todo state changed: QuestionID %q->%q Status %q->%q", before.QuestionID, cur.QuestionID, before.Status, cur.Status)
	}
	cs, err := desk.Comments(context.Background(), project, issueID)
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	if len(cs) != beforeComments {
		t.Fatalf("desk comments = %d, want %d: %+v", len(cs), beforeComments, cs)
	}
}

func relayTodoSeed(t *testing.T, desk *mockDesk, project, issueID string) protocol.Item {
	t.Helper()
	item := protocol.Item{Project: project, Issue: protocol.Issue{ID: issueID, Title: "上传格式扩展"}, Status: "needs_input", QuestionID: "q-ab"}
	desk.mu.Lock()
	desk.items[project] = append(desk.items[project], item)
	desk.mu.Unlock()
	if err := desk.Comment(context.Background(), project, issueID, protocol.Comment{Role: "lead", RequestID: "lead-q1", QuestionID: "q-ab", Options: []string{"方案 A", "方案 B"}, Text: "上传格式选择方案 A 还是方案 B？"}); err != nil {
		t.Fatalf("seed waiting comment: %v", err)
	}
	return item
}

// 同一工单「询价 → 自然语言转交 HEIC → 明确答复选方案 B」三连，全部走真实
// HTTP /talk 入口与真实 Intake 服务（脚本化模型），待办前后状态真断言：
// 询价与答复零新增评论、转交只发指定内容，待办问题与选项评论全程不变。
func TestRelayEntrySequenceWebHTTP(t *testing.T) {
		desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1", Title: "已有相似工单"}})
	cfg := testConfig(t, "")
	cfg.setModel(t, draftScript(duplicateDraftJSON("d1")))
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Later rounds swap the model on the engine's own config, exactly like
	// the Feishu fixtures do; the handler wraps this engine.
	setModel := func(argv []string) { h.eng.cfg.setModel(t, argv) }
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	// 建单与确认：真实 HTTP 入口的完整用户旅程。
	body, _ := json.Marshal(map[string]any{"project": "demo", "text": "登录超时需要修复"})
	res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("talk: %d %s", res.StatusCode, raw)
	}
	var turn Turn
	json.Unmarshal(raw, &turn)
	ack, _ := json.Marshal(map[string]any{"conversation_id": turn.ConversationID, "version": 1, "ack": []string{"d1"}})
	res, raw = c.do("POST", "/api/conversations/confirm", "application/json", string(ack), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("confirm: %d %s", res.StatusCode, raw)
	}
	var created struct {
		Issue protocol.Issue
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.Issue.ID == "" {
		t.Fatalf("created issue: %s %v", raw, err)
	}
	issueID := created.Issue.ID
	convID := turn.ConversationID

	// 现有明确待办：工单上等待方案 A/B 的问题与选项评论。
	todo := relayTodoSeed(t, desk, "demo", issueID)

	talk := func(text string) Turn {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"conversation_id": convID, "project": "demo", "text": text})
		res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(b), "alice")
		if res.StatusCode != 200 {
			t.Fatalf("talk %q: %d %s", text, res.StatusCode, raw)
		}
		var turn Turn
		if err := json.Unmarshal(raw, &turn); err != nil {
			t.Fatalf("decode turn: %v", err)
		}
		return turn
	}

	// 1) 询价：零新增评论，待办不变。
	setModel(draftScript("该工单进行中，等你确认选方案 A 还是方案 B。"))
	turn = talk("这个工单现在什么状态？")
	if !strings.Contains(turn.Reply, "方案 A") {
		t.Fatalf("inquiry reply: %q", turn.Reply)
	}
	relayTodo(t, desk, "demo", issueID, todo, 1)

	// 2) 自然语言转交 HEIC：只发送指定内容，待办不变。
	setModel(relayRoundScript(issueID))
	turn = talk("顺便告诉团队，上传还要支持 HEIC")
	cs, _ := desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 2 {
		t.Fatalf("relay round comments = %d, want exactly the specified one added: %+v", len(cs), cs)
	}
	relay := cs[len(cs)-1]
	if relay.Role != "user" || relay.Text != "上传还要支持 HEIC" || !strings.HasPrefix(relay.RequestID, noteRequestIDPrefix) {
		t.Fatalf("relay comment wrong: %+v", relay)
	}
	if relay.QuestionID != "" || relay.ExpectedWaitID != nil || len(relay.Options) > 0 {
		t.Fatalf("relay comment carries todo credentials: %+v", relay)
	}
	relayTodo(t, desk, "demo", issueID, todo, 2)

	// 3) 明确答复选方案 B：普通讨论轮零评论，待办问题原样保留。
	setModel(draftScript("好的，已按方案 B 记录。"))
	turn = talk("选方案 B")
	if !strings.Contains(turn.Reply, "方案 B") {
		t.Fatalf("answer reply: %q", turn.Reply)
	}
	relayTodo(t, desk, "demo", issueID, todo, 2)
}

// 同一三连场景走真实飞书 webhook 事件入口；转交那次先经历「写入已落、
// 回读暂失败」的结果不明，再以新消息从飞书正常恢复入口重试，仍只有一条。
func TestRelayEntrySequenceFeishuHTTP(t *testing.T) {
	ft := newFeishuTest(t, `{"title":"修复登录超时","body":"## Goal\n- 修复"}`, nil)
	if res, _ := ft.postEvent(fsMsgBody("evt-e1", "om-e1", "", "oc-e", "p2p", "user", fsOIDA, "登录超时需要修复")); res != 200 {
		t.Fatalf("draft message: %d", res)
	}
	ft.feishu.waitReply(t)
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", "{}", true))
	if res, _ := ft.postEvent(fsMsgBody("evt-e2", "om-e2", "", "oc-e", "p2p", "user", fsOIDA, "就按刚才这个做吧")); res != 200 {
		t.Fatalf("confirm message: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已创建 Issue") {
		t.Fatalf("confirm reply: %q", req.text)
	}
	ft.eng.mu.Lock()
	var issueID, convID string
	for id, conv := range ft.eng.st.st.Convs {
		if conv.IssueID != "" {
			issueID, convID = conv.IssueID, id
		}
	}
	ft.eng.mu.Unlock()
	if issueID == "" {
		t.Fatalf("no bound conversation after confirm")
	}
	todo := relayTodoSeed(t, ft.desk, "demo", issueID)

	// waitIdle blocks until the conversation's round goroutine fully wound
	// down, so the desk swap below never races the hub's finishing reads.
	waitIdle(t, ft.eng, convID)
	post := func(evtID, msgID, text string) {
		t.Helper()
		if res, _ := ft.postEvent(fsMsgBody(evtID, msgID, "", "oc-e", "p2p", "user", fsOIDA, text)); res != 200 {
			t.Fatalf("event %s: %d", msgID, res)
		}
	}

	// 1) 询价：零新增评论，待办不变。
	ft.eng.cfg.setModel(t, draftScript("该工单进行中，等你确认选方案 A 还是方案 B。"))
	post("evt-e3", "om-e3", "这个工单现在什么状态？")
	if r := ft.feishu.waitReply(t); !strings.Contains(r.text, "方案 A") {
		t.Fatalf("inquiry reply: %q", r.text)
	}
	relayTodo(t, ft.desk, "demo", issueID, todo, 1)

	// 2) 转交 HEIC：写入已落但回读暂失败 → 结果不明（不盲目重发）。
	ft.eng.cfg.setModel(t, relayRoundScript(issueID))
	waitIdle(t, ft.eng, convID)
	flaky := &flakyRelayDesk{mockDesk: ft.desk, commentReceiptLost: true, failReads: 1}
	ft.eng.mu.Lock()
	ft.eng.desk = flaky
	ft.eng.mu.Unlock()
	post("evt-e4", "om-e4", "顺便告诉团队，上传还要支持 HEIC")
	ft.feishu.waitReply(t) // 结果不明的有界提示
	cs, _ := ft.desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 2 {
		t.Fatalf("first relay attempt comments = %d, want the landed write only: %+v", len(cs), cs)
	}

	// 飞书正常恢复入口：新消息同文重试，先查该次写入结果，仍只有一条。
	flaky.commentReceiptLost, flaky.failReads = false, 0
	post("evt-e5", "om-e5", "顺便告诉团队，上传还要支持 HEIC")
	if r := ft.feishu.waitReply(t); !strings.Contains(r.text, "转交") {
		t.Fatalf("recovery reply missing relay receipt: %q", r.text)
	}
	cs, _ = ft.desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 2 {
		t.Fatalf("feishu recovery retry comments = %d, want still one relay comment: %+v", len(cs), cs)
	}
	relayTodo(t, ft.desk, "demo", issueID, todo, 2)

	// 3) 明确答复选方案 B：普通讨论轮零评论，待办保留。
	ft.eng.cfg.setModel(t, draftScript("好的，已按方案 B 记录。"))
	post("evt-e6", "om-e6", "选方案 B")
	if r := ft.feishu.waitReply(t); !strings.Contains(r.text, "方案 B") {
		t.Fatalf("answer reply: %q", r.text)
	}
	relayTodo(t, ft.desk, "demo", issueID, todo, 2)
}

func waitIdle(t *testing.T, e *Engine, convID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.mu.Lock()
		busy := e.st.st.Convs[convID].busy
		e.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("conversation %s never went idle", convID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
