package connector

// #672 锁定飞书与本地会话侧的等待通知契约：自动退避等待与真正人工暂停
// 是两种口径，connector 侧只透传 Server 权威渲染的 Detail（waitLine /
// pauseWait 拼好的单行），不自行改写、不二次加前缀、不丢尾部原因。
// 无论 Server 侧文案如何演进（#672 去掉「当前受阻。」前缀、时间改东八区
// 展示），这里的性质都必须成立：回复 = protocol.Item.Reply() 原文。

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// waitNoticeCases covers the user-facing wait wordings the Server composes.
// Legacy rows carry a Detail without any structured timestamp (old persisted
// records, or a client that never saw wait_next): the rendering must stay
// stable, not error, and keep the cause line intact.
var waitNoticeCases = []struct {
	name   string
	item   protocol.Item
	want   []string // substrings the reply must carry
	absent []string // substrings that must never appear
}{
	{
		name: "auto backoff wait (external transient fault)",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "外部服务暂时不可用，自动退避等待（第 2 次，将于 2026-12-22 06:05:09 (UTC+08:00) 自动重试，无需人工介入）：GitHub HTTP 503，服务暂时不可用"},
		want:   []string{"#d1", "自动退避等待", "无需人工介入", "GitHub HTTP 503"},
		absent: []string{"需要人工处理"},
	},
	{
		name: "hosted CI wait (genuine checks verdict)",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "checks",
			Detail: "正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 2 次，将于 2026-12-22 09:50:03 (UTC+08:00) 自动复检）：必需检查 “apps” 尚未上报或仍在运行"},
		want:   []string{"正在等待 CI 检查完成", "无需人工介入", "自动复检"},
		absent: []string{"当前受阻。"},
	},
	{
		name: "genuine human pause after backoff exhausted",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "paused",
			Detail: "自动等待 6 次后仍未恢复，已暂停等待人工处理：GitHub HTTP 503，服务持续不可用。可通过恢复入口继续（系统会先核对实际远端状态再继续交付链，不重复已完成的写入），或取消任务。"},
		want:   []string{"已暂停等待人工处理", "恢复入口继续"},
		absent: []string{"无需人工介入"},
	},
	{
		name: "legacy wait line without structured timestamp",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "外部服务暂时不可用，自动退避等待（第 1 次），无需人工介入：读取 GitHub 失败"},
		want:   []string{"自动退避等待", "无需人工介入", "读取 GitHub 失败"},
		absent: []string{"需要人工处理"},
	},
}

// TestTalkWaitNoticePassThrough drives the real bound-issue Talk path: the
// reply the user sees must be exactly the protocol rendering of the item —
// the connector adds no prefix, drops nothing, and invents no wording.
func TestTalkWaitNoticePassThrough(t *testing.T) {
	for _, tc := range waitNoticeCases {
		t.Run(tc.name, func(t *testing.T) {
			desk := newMockDesk()
			desk.addItem("demo", tc.item)
			e := mustEngine(t, desk, nil, "")
			e.mu.Lock()
			c := e.st.newConversation("web", "alice", "demo", "")
			c.IssueID = "d1"
			e.mu.Unlock()
			turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "d1", User: "alice", Text: "怎么样了？"})
			if err != nil {
				t.Fatal(err)
			}
			if turn.Item == nil {
				t.Fatal("expected the desk item back")
			}
			if turn.Reply != tc.item.Reply() {
				t.Fatalf("reply must be the protocol rendering verbatim:\n got %q\nwant %q", turn.Reply, tc.item.Reply())
			}
			for _, w := range tc.want {
				if !strings.Contains(turn.Reply, w) {
					t.Fatalf("reply %q missing %q", turn.Reply, w)
				}
			}
			for _, w := range tc.absent {
				if strings.Contains(turn.Reply, w) {
					t.Fatalf("reply %q must not contain %q", turn.Reply, w)
				}
			}
		})
	}
}

// TestFeishuWaitNoticeReachesChat walks the full webhook path: a bound
// development conversation asks for status while the issue sits in an
// automatic backoff wait, then in a genuine human pause — each answer the
// Feishu chat actually receives must carry the Server's authoritative line.
func TestFeishuWaitNoticeReachesChat(t *testing.T) {
	for _, tc := range waitNoticeCases {
		t.Run(tc.name, func(t *testing.T) {
			ft := newFeishuTest(t, testDraftJSON, nil)
			send := func(id, text string) string {
				t.Helper()
				if status, _ := ft.postEvent(fsMsgBody("ev"+id, id, "", "oc-n", "p2p", "user", fsOIDA, text)); status != 200 {
					t.Fatalf("webhook status %d", status)
				}
				return ft.feishu.waitReply(t).text
			}
			if got := send("n1", "先看看方案"); !strings.Contains(got, "草稿 v1") {
				t.Fatal(got)
			}
			ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", "{}", true))
			if got := send("n2", "可以开工了"); !strings.Contains(got, "已创建 Issue") {
				t.Fatal(got)
			}
			// The issue enters the wait state under test; the model must
			// never run again — the answer is the fixed status template.
			issue := ft.desk.created[0]
			ft.desk.addItem("demo", protocol.Item{Issue: issue, Status: tc.item.Status,
				WaitKind: tc.item.WaitKind, Detail: tc.item.Detail})
			ft.eng.cfg.setModel(t, []string{"/bin/sh", "-c", "echo unexpected-model-round >&2; exit 42"})
			got := send("n3", "现在什么情况？")
			for _, w := range tc.want {
				w = strings.Replace(w, "#d1", "#"+issue.ID, 1)
				if !strings.Contains(got, w) {
					t.Fatalf("feishu reply %q missing %q", got, w)
				}
			}
			for _, w := range tc.absent {
				if strings.Contains(got, w) {
					t.Fatalf("feishu reply %q must not contain %q", got, w)
				}
			}
			if !strings.Contains(got, tc.item.Detail) {
				t.Fatalf("feishu reply must carry the server wait line verbatim: %q", got)
			}
		})
	}
}
