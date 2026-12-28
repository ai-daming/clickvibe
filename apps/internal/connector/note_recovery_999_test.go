package connector

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// flakyRelayDesk lets a comment write land while its receipt read fails for
// a bounded number of calls: the send outcome is unknown to the sender but
// the desk already holds the comment — exactly the state a real recovery
// entry must reconcile.
type flakyRelayDesk struct {
	*mockDesk
	commentReceiptLost bool
	failReads          int
	writes             atomic.Int64 // 引擎 goroutine 写、测试 goroutine 读
}

func (d *flakyRelayDesk) Comment(ctx context.Context, project, issue string, c protocol.Comment) error {
	d.writes.Add(1)
	err := d.mockDesk.Comment(ctx, project, issue, c)
	if err == nil && d.commentReceiptLost {
		return errors.New("connection reset while awaiting comment receipt")
	}
	return err
}

func (d *flakyRelayDesk) Discussion(ctx context.Context, project, issue string) (protocol.Item, []protocol.Comment, error) {
	if d.failReads > 0 {
		d.failReads--
		return protocol.Item{}, nil, errors.New("desk read timed out")
	}
	return d.mockDesk.Discussion(ctx, project, issue)
}

func relayRecoveryDesk(t *testing.T) (*flakyRelayDesk, *Engine, string, string, *dialog.Response) {
	t.Helper()
	md := newMockDesk()
	md.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1001", Title: "t"}})
	resp := &dialog.Response{Question: ""}
	e, convID, _, issueID := relayEngine(t, md, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}
	desk := &flakyRelayDesk{mockDesk: md}
	e.mu.Lock()
	e.desk = desk
	e.mu.Unlock()
	return desk, e, convID, issueID, resp
}

// 真实 Web 恢复入口：评论已落库但回读暂时失败（结果不明 503）后，用户
// 在 Web 端重发同一段输入——startRoundLocked 会生成新的触发消息 ID——
// 恢复入口先查该次写入结果并发现回执，不重发第二条；此后新的独立同文
// 请求仍正常发送第二条。
func TestRelayWebRecoveryRetryKeepsOneComment(t *testing.T) {
	desk, e, convID, issueID, _ := relayRecoveryDesk(t)
	desk.commentReceiptLost = true
	desk.failReads = 1
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: relayText}); err == nil {
		t.Fatalf("first attempt must report the unknown outcome")
	}
	cs, _ := desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 1 {
		t.Fatalf("write landed once despite the lost receipt, got %d: %+v", len(cs), cs)
	}
	// Web 正常恢复入口：同文重发（新触发消息 ID）只对账，不再写入。
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: relayText}); err != nil {
		t.Fatalf("web recovery retry: %v", err)
	}
	cs, _ = desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 1 {
		t.Fatalf("recovery retry must keep exactly one comment, got %d: %+v", len(cs), cs)
	}
	// 独立的同文新请求：新事件，正常发送第二条。
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: relayText}); err != nil {
		t.Fatalf("independent request: %v", err)
	}
	cs, _ = desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 2 {
		t.Fatalf("independent same-text request must send again, got %d comments", len(cs))
	}
}

// 飞书事件入口的发送身份：同一次投递的消息以 Feishu MsgID 作为触发消息
// 身份进入讨论轮，转交事件据此派生稳定的请求标识。
func TestRelayFeishuTriggerCarriesMsgID(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1001", Title: "t"}})
	resp := &dialog.Response{}
	e, convID, _, issueID := relayEngine(t, desk, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}
	// Route the Feishu chat to the bound conversation the way the webhook
	// entry's trusted topic binding does: feishu kind, this bot, this chat.
	e.mu.Lock()
	conv := e.st.st.Convs[convID]
	conv.Kind, conv.Bot, conv.Chat = "feishu", e.cfg.Feishu.AppID, "oc_r"
	e.st.st.Feishu["oc_r\x00alice"] = convID
	e.mu.Unlock()
	if _, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc_r", OpenID: "alice", MsgID: "om_relay1"}, "alice", "顺便告诉团队，"+relayText); err != nil {
		t.Fatalf("feishu relay talk: %v", err)
	}
	e.mu.Lock()
	var triggerID string
	for _, m := range e.st.st.Convs[convID].Messages {
		if m.Role == "user" && strings.Contains(m.Text, relayText) {
			triggerID = m.ID
		}
	}
	e.mu.Unlock()
	if triggerID != "om_relay1" {
		t.Fatalf("trigger message identity = %q, want the Feishu MsgID", triggerID)
	}
	_, round := noteRound("alice", "demo", issueID, "om_relay1")
	cs, _ := desk.Comments(context.Background(), "demo", issueID)
	if len(cs) != 1 || cs[0].RequestID != round {
		t.Fatalf("relay identity must derive from the Feishu MsgID, got %+v", cs)
	}
}
