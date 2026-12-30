package connector

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// #1143: a Web requirement conversation is only a weak record of the issues
// it produced or adopted. Server lifecycle notices are never appended to it
// — neither through the legacy single-binding field nor through the multi
// issue links — and the weak record itself stays intact after the desk
// fires, including across a full restart of the connector.
func TestWebDiscussionConvNoExecutionNotices(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, "")
	cfg.Feishu = FeishuConfig{} // 清空飞书凭据，确保 notifyDesk 的唯一订阅槽不被飞书注册抢占
	cfg.DataDir = dir
	d := &notifyDesk{mockDesk: newMockDesk()}
	h, err := New(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The engine still observes desk issue events (settlement wake); the
	// Web notice delivery itself is gone (#1143).
	if d.send == nil {
		t.Fatal("engine must still register a desk issue-event observer")
	}
	e := h.eng
	e.mu.Lock()
	c := e.st.newConversation("web", "alice", "demo", "")
	c.associateIssue("42", "https://example.test/demo/issues/42", e.st.now())
	c.associateIssue("43", "https://example.test/demo/issues/43", e.st.now())
	legacy := e.st.newConversation("web", "bob", "demo", "")
	legacy.IssueID = "42" // 存量状态文件：仅写有旧单字段
	dev := e.st.newConversation("development", "carol", "demo", "")
	dev.IssueID = "42"
	if err := e.saveLocked(); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()

	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "42"}}
	d.send(it, protocol.Comment{Role: "server", Text: "本次执行结束", RequestID: "finish-id"})
	d.send(it, protocol.Comment{Role: "server", ID: "feishu-card", Text: "只更新点过的卡片"})
	d.send(it, protocol.Comment{Role: "lead", Text: "Lead 的答复"})

	e.mu.Lock()
	for name, conv := range map[string]*conversation{"multi": c, "legacy": legacy, "dev": dev} {
		if len(conv.Messages) != 0 {
			e.mu.Unlock()
			t.Fatalf("%s 会话不得收到执行期通知: %+v", name, conv.Messages)
		}
	}
	if links := c.issueLinks(); len(links) != 2 || links[0].ID != "42" || links[1].ID != "43" {
		e.mu.Unlock()
		t.Fatalf("弱关联必须原样保留: %#v", links)
	}
	if links := legacy.issueLinks(); len(links) != 1 || links[0].ID != "42" {
		e.mu.Unlock()
		t.Fatalf("存量仅 IssueID 的弱关联必须原样保留: %#v", links)
	}
	e.mu.Unlock()

	// Weak records survive a full restart and still surface in the views.
	h2, err := New(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := h2.eng.Conversation("alice", c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Issues) != 2 || v.Issues[0].ID != "42" || v.Issues[1].ID != "43" {
		t.Fatalf("重启后 ConvView 弱关联 = %+v, want [42 43]", v.Issues)
	}
	if len(v.Messages) != 0 {
		t.Fatalf("重启后需求对话不得出现执行期通知: %+v", v.Messages)
	}
	vl, err := h2.eng.Conversation("bob", legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(vl.Issues) != 1 || vl.Issues[0].ID != "42" {
		t.Fatalf("存量仅 IssueID 视图 = %+v, want [42]", vl.Issues)
	}
	if len(vl.Messages) != 0 {
		t.Fatalf("存量会话不得出现执行期通知: %+v", vl.Messages)
	}
}
