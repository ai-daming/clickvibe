package connector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Web HTTP 层的评论写入回执丢失场景（补 #999 Failure Path 的 Web 端入口级
// 证据，与 TestRelayEntrySequenceWebHTTP 同一真实 HTTP 入口）：真实 POST
// /api/conversations/talk 的转交轮先经历「评论已落库、回执回读暂失败」——
// 用户收到有界脱敏的 503 提示且输入仍保留在原对话；重复发起同一个待核对
// 动作（同文重发，新触发消息 ID）先查工单发现已有回执，不再写入，桌面
// 上始终只有那一条转交评论。替身如实：flakyRelayDesk 为记录型 Host 替身
// （写入计数 + 可注入的回执丢失/回读失败），模型为脚本化 CLI。
func TestRelayWebHTTPReceiptLostKeepsInputThenReconciles(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1", Title: "已有相似工单"}, Status: "needs_input", QuestionID: "q-cd"})
	// flaky 全程包住 desk（初始关闭，只切布尔开关），避免轮次中途换指针
	// 与 hub 收尾读的竞态（同 TestRelayEntrySequenceFeishuHTTP 的处理）。
	flaky := &flakyRelayDesk{mockDesk: desk}
	cfg := testConfig(t, "")
	cfg.setModel(t, draftScript(duplicateDraftJSON("d1")))
	h, err := New(flaky, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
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
	issueID, convID := created.Issue.ID, turn.ConversationID
	todo := relayTodoSeed(t, desk, "demo", issueID)

	// 1) 转交轮遭遇「写入已落、回读暂失败」：HTTP 503、有界脱敏提示、
	// 输入仍保留在原对话；桌面上恰好一次写入（评论已落）。
	setModel(relayRoundScript(t, issueID))
	flaky.commentReceiptLost, flaky.failReads = true, 1
	relayBody, _ := json.Marshal(map[string]any{"conversation_id": convID, "project": "demo", "text": "顺便告诉团队，上传还要支持 HEIC"})
	res, raw = c.do("POST", "/api/conversations/talk", "application/json", string(relayBody), "alice")
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("receipt-lost relay must be 503, got %d %s", res.StatusCode, raw)
	}
	var errBody map[string]string
	if err := json.Unmarshal(raw, &errBody); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, raw)
	}
	if errBody["phase"] != "转交" {
		t.Fatalf("error phase = %q, want 转交 (%s)", errBody["phase"], raw)
	}
	if !strings.Contains(errBody["error"], "转交结果未知") || !strings.Contains(errBody["error"], "重发同一内容") {
		t.Fatalf("503 prompt must be bounded and actionable: %q", errBody["error"])
	}
	if n := flaky.writes.Load(); n != 1 {
		t.Fatalf("receipt-lost relay desk writes = %d, want exactly the landed write", n)
	}
	cs, err := desk.Comments(context.Background(), "demo", issueID)
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	if len(cs) != 2 {
		t.Fatalf("comments after lost receipt = %d, want seed + landed write: %+v", len(cs), cs)
	}
	if !strings.HasPrefix(cs[len(cs)-1].RequestID, noteRequestIDPrefix) {
		t.Fatalf("landed relay comment must carry a note request id: %+v", cs[len(cs)-1])
	}
	h.eng.mu.Lock()
	kept := false
	for _, m := range h.eng.st.st.Convs[convID].Messages {
		if m.Role == "user" && strings.Contains(m.Text, "上传还要支持 HEIC") {
			kept = true
		}
	}
	h.eng.mu.Unlock()
	if !kept {
		t.Fatalf("relay input must stay in the conversation after the 503")
	}
	relayTodo(t, desk, "demo", issueID, todo, 2)

	// 2) 重复发起同一个待核对动作（同一 HTTP 入口、同文重发，新触发消息
	// ID）：先查工单发现已有回执，零新增写入，仍只有一条转交评论。
	flaky.commentReceiptLost, flaky.failReads = false, 0
	res, raw = c.do("POST", "/api/conversations/talk", "application/json", string(relayBody), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("recovery retry: %d %s", res.StatusCode, raw)
	}
	if n := flaky.writes.Load(); n != 1 {
		t.Fatalf("recovery retry must reconcile before any write, desk writes = %d", n)
	}
	cs, err = desk.Comments(context.Background(), "demo", issueID)
	if err != nil {
		t.Fatalf("Comments after retry: %v", err)
	}
	if len(cs) != 2 {
		t.Fatalf("recovery retry comments = %d, want still one relay comment: %+v", len(cs), cs)
	}
	relayTodo(t, desk, "demo", issueID, todo, 2)
}
