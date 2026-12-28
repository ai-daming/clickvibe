package connector

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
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
//
// The scratch file is minted inside the fixture's own writable directory
// (dump, under t.TempDir()); a bare mktemp would target the ambient TMPDIR,
// which is restricted in the managed worker environment. Every invoke's full
// prompt is appended to dump, so a failure keeps its input evidence.
func relayRoundScript(t *testing.T, issue string) []string {
	t.Helper()
	dump := filepath.Join(t.TempDir(), "relay-prompt.log")
	args := `{"issue":"` + issue + `","text":"上传还要支持 HEIC"}`
	body := `set -eu
P=$(mktemp "$(dirname "$1")/p.XXXXXX"); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif grep -q 'HEIC' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":` + args + `}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '已按你的要求准备转交。'
else
  printf '该工单进行中，等你确认选方案 A 还是方案 B。'
fi
rm -f "$P"
`
	return []string{"/bin/sh", "-c", body, "relay", dump}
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
// HTTP 入口与真实 Intake 服务（脚本化模型），待办前后状态真断言：询价零评论
// 零操作、转交只发指定内容（评论写入，无操作）、明确答复走 Web 待办选项
// 的真实答复入口（POST /api/actions，绑定问题凭据），只结束该问题，
// 另一工单的未决待办全程不变。
func TestRelayEntrySequenceWebHTTP(t *testing.T) {
	// 已有相似工单：同一工单携带另一条未决问题（q-cd），作为不变量对照
	// （单一 item，otherTodo 断言它存在且状态不变）。
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1", Title: "已有相似工单"}, Status: "needs_input", QuestionID: "q-cd"})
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
	if err := desk.Comment(context.Background(), "demo", "d1", protocol.Comment{Role: "lead", RequestID: "lead-q2", QuestionID: "q-cd", Options: []string{"丙", "丁"}, Text: "相似工单选丙还是丁？"}); err != nil {
		t.Fatalf("seed other todo: %v", err)
	}
	otherTodo := func() {
		t.Helper()
		items, err := desk.Items(context.Background(), "demo")
		if err != nil {
			t.Fatalf("Items: %v", err)
		}
		var cur *protocol.Item
		for i := range items {
			if items[i].Issue.ID == "d1" && items[i].QuestionID == "q-cd" {
				cur = &items[i]
			}
		}
		if cur == nil {
			t.Fatalf("other todo disappeared")
		}
		if cur.Status != "needs_input" {
			t.Fatalf("other todo status changed: %+v", *cur)
		}
		for _, a := range desk.acts {
			if a.Issue == "d1" {
				t.Fatalf("other todo received an action: %+v", a)
			}
		}
	}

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

	// 1) 询价：零新增评论、零工单操作，待办不变。
	setModel(draftScript("该工单进行中，等你确认选方案 A 还是方案 B。"))
	turn = talk("这个工单现在什么状态？")
	if !strings.Contains(turn.Reply, "方案 A") {
		t.Fatalf("inquiry reply: %q", turn.Reply)
	}
	relayTodo(t, desk, "demo", issueID, todo, 1)
	desk.mu.Lock()
	actsAfterInquiry := len(desk.acts)
	desk.mu.Unlock()
	if actsAfterInquiry != 0 {
		t.Fatalf("inquiry produced %d desk acts, want 0", actsAfterInquiry)
	}
	otherTodo()

	// 2) 自然语言转交 HEIC：只发送指定内容，待办不变。
	setModel(relayRoundScript(t, issueID))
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
	desk.mu.Lock()
	actsAfterRelay := len(desk.acts)
	desk.mu.Unlock()
	if actsAfterRelay != 0 {
		t.Fatalf("relay must stay a comment write, got %d desk acts", actsAfterRelay)
	}
	otherTodo()

	// 3) 明确答复选方案 B：Web 待办选项的真实答复入口（POST /api/actions）
	// 绑定问题凭据（question_id + expected_wait_id + expected_status），
	// 只结束该问题对应的待办；转交评论与选项评论原样保留，其他待办不变。
	ans, _ := json.Marshal(map[string]any{
		"project": "demo", "issue": issueID, "action": "reply", "text": "方案 B",
		"question_id": "q-ab", "expected_wait_id": "q-ab", "expected_status": "needs_input",
		"request_id": "web-ans-b",
	})
	res, raw = c.do("POST", "/api/actions", "application/json", string(ans), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("answer action: %d %s", res.StatusCode, raw)
	}
	desk.mu.Lock()
	acts := append([]protocol.Action(nil), desk.acts...)
	desk.mu.Unlock()
	if len(acts) != 1 {
		t.Fatalf("answer must be exactly one desk act, got %+v", acts)
	}
	a := acts[0]
	if a.Action != "reply" || a.Text != "方案 B" || a.QuestionID != "q-ab" ||
		a.ExpectedWaitID == nil || *a.ExpectedWaitID != "q-ab" ||
		a.ExpectedStatus != "needs_input" || a.Source != "web" || a.Actor != "web:basic:alice" {
		t.Fatalf("answer act bindings wrong: %+v", a)
	}
	relayTodo(t, desk, "demo", issueID, todo, 2)
	otherTodo()
}

// 同一三连场景走真实飞书 webhook 事件入口；转交那次先经历「写入已落、
// 回读暂失败」的结果不明，再以新消息从飞书正常恢复入口重试，仍只有一条。
func TestRelayEntrySequenceFeishuHTTP(t *testing.T) {
	ft := newFeishuTest(t, `{"title":"修复登录超时","body":"## Goal\n- 修复"}`, nil)
	// flaky 全程包住 desk（初始关闭）：只在轮次间切换开关，不在 hub
	// goroutine 可能仍在读 e.desk 时换指针，避免与审计读竞态。
	flaky := &flakyRelayDesk{mockDesk: ft.desk}
	ft.eng.mu.Lock()
	ft.eng.desk = flaky
	ft.eng.mu.Unlock()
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

	// Bind the conversation to a topic root, the way a topic-rooted p2p
	// conversation carries one; the answer card below binds that same root.
	ft.eng.mu.Lock()
	ft.eng.st.st.Convs[convID].Root = "oc-e"
	ft.eng.mu.Unlock()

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
	ft.eng.cfg.setModel(t, relayRoundScript(t, issueID))
	waitIdle(t, ft.eng, convID)
	flaky.commentReceiptLost, flaky.failReads = true, 1
	post("evt-e4", "om-e4", "顺便告诉团队，上传还要支持 HEIC")
	ft.feishu.waitReply(t) // 结果不明的有界提示
	cs, _ := ft.desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 2 {
		t.Fatalf("first relay attempt comments = %d, want the landed write only: %+v", len(cs), cs)
	}
	if n := flaky.writes.Load(); n != 1 {
		t.Fatalf("first relay attempt desk writes = %d, want 1", n)
	}

	// 飞书正常恢复入口：同一 webhook 的新事件（evt-e5/om-e5）同文重试，
	// 先查该次写入结果并发现回执，不再写入，仍只有一条。
	flaky.commentReceiptLost, flaky.failReads = false, 0
	post("evt-e5", "om-e5", "顺便告诉团队，上传还要支持 HEIC")
	if r := ft.feishu.waitReply(t); !strings.Contains(r.text, "转交") {
		t.Fatalf("recovery reply missing relay receipt: %q", r.text)
	}
	if n := flaky.writes.Load(); n != 1 {
		t.Fatalf("recovery retry must reconcile before any write, desk writes = %d", n)
	}
	cs, _ = ft.desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 2 {
		t.Fatalf("feishu recovery retry comments = %d, want still one relay comment: %+v", len(cs), cs)
	}
	relayTodo(t, ft.desk, "demo", issueID, todo, 2)

	// 3) 明确答复选方案 B：飞书签名卡片的真实回调入口（同一 webhook，
	// card.action.trigger）。卡片按钮绑定它展示时的待办凭据（状态与
	// wait_id，即活跃问题），点击后只产生一条绑定该问题的答复操作；
	// 该操作在 Server 写入时只结束对应待办（见 server 包 #950 状态机线：
	// TestCommentQuestionIDAnswersExactLiveQuestion 等），转交评论与选项
	// 评论原样保留，不产生任何新的转交写入。
	bind := cardBind{App: "cli_x", Project: "demo", Issue: issueID,
		Root: "oc-e", Status: "needs_input", WaitID: "q-ab", Action: "reply"}.signed(ft.feishu.secret)
	value, _ := json.Marshal(bind)
	var bindMapAny map[string]any
	json.Unmarshal(value, &bindMapAny)
	cardBody, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{"event_id": "evt-e6", "event_type": fsCardEvent, "token": "vtok-1", "app_id": "cli_x"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_a"},
			"action":   map[string]any{"value": bindMapAny, "form_value": map[string]any{"feedback": "方案 B"}},
			"context":  map[string]any{"open_chat_id": "oc-e", "open_message_id": "om-e6"},
		},
	})
	if res, raw := ft.postEvent(string(cardBody)); res != 200 {
		t.Fatalf("card callback: %d %s", res, raw)
	}
	acts := waitActs(t, ft.desk, 1)
	if len(acts) != 1 {
		t.Fatalf("answer must be exactly one desk act, got %+v", acts)
	}
	a := acts[0]
	if a.Action != "reply" || a.Text != "方案 B" || a.QuestionID != "" ||
		a.ExpectedWaitID == nil || *a.ExpectedWaitID != "q-ab" ||
		a.ExpectedStatus != "needs_input" || a.Source != "feishu" || a.Actor != "feishu:ou_a" ||
		a.RequestID != "card-evt-e6" {
		t.Fatalf("answer card act bindings wrong: %+v", a)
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
