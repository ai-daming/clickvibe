package connector

// #672 锁定飞书与本地会话侧的等待通知契约：自动退避等待与真正人工暂停
// 是两种口径，connector 侧只透传 Server 权威渲染的 Detail（waitLine /
// pauseWait 拼好的单行），不自行改写、不二次加前缀、不丢尾部原因。
// 无论 Server 侧文案如何演进（#672 去掉「当前受阻。」前缀、时间改东八区
// 展示），这里的性质都必须成立：回复 = protocol.Item.Reply() 原文。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// waitNoticeCases covers the user-facing wait wordings the Server composes.
// Legacy rows carry a Detail without any structured timestamp (old persisted
// records, or a client that never saw wait_next): the rendering must stay
// stable, not error, and keep the cause line intact.
type waitNoticeCase struct {
	name   string
	item   protocol.Item
	want   []string   // substrings the reply must carry
	absent []string   // substrings that must never appear
	next   *time.Time // structured next retry, as a fresh server arms it
}

// waitNoticeCases covers the user-facing wait wordings the Server composes.
var waitNoticeCases = []waitNoticeCase{
	{
		name: "auto backoff wait (external transient fault)",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "外部服务暂时不可用，自动退避等待（第 2 次，将于 2026-12-22 06:05:09 (UTC+08:00) 自动重试，无需人工介入）：GitHub HTTP 503，服务暂时不可用"},
		want:   []string{"#d1", "外部服务暂时不可用（服务端故障）", "正在等待恢复", "自动退避等待（第 2 次", "自动重试", "无需人工介入"},
		absent: []string{"需要人工处理", "当前受阻", "GitHub HTTP 503"}, // the raw English error never reaches the user
	},
	{
		name: "hosted CI wait (current clock-free query wording)",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "checks",
			Detail: "正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行"},
		want:   []string{"正在等待 CI 检查完成", "无需人工介入", "已查询 2 次"},
		absent: []string{"当前受阻。", "复检"},
	},
	{
		name: "legacy stored hosted CI wait keeps its baked-clock head",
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
		name: "legacy GnuTLS transient disconnect",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "merge: github fetch base: fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated."},
		want:   []string{"网络连接暂时失败，正在重试。"},
		absent: []string{"当前受阻", "GnuTLS", "unable to access", "non-properly terminated"},
	},
	{
		name: "legacy wait line without structured timestamp",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "外部服务暂时不可用，自动退避等待（第 1 次），无需人工介入：读取 GitHub 失败"},
		want:   []string{"自动退避等待", "无需人工介入", "读取 GitHub 失败"},
		absent: []string{"需要人工处理"},
	},
	// #672 F5 round 8 probes: the bare recognized cause keeps the explicit
	// automatic, no-human wording (WaitKind is the authority); the older
	// comma-shaped legacy head keeps its count while only the cause is
	// summarized; a bare unmatched cause stays verbatim.
	{
		name: "bare legacy 503 cause states automatic retry",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "gh: upstream outage (HTTP 503)"},
		want:   []string{"正在自动退避重试，暂无需人工介入", "外部服务暂时不可用（服务端故障）"},
		absent: []string{"当前受阻", "需要人工处理", "HTTP 503"},
	},
	{
		name: "legacy comma head keeps count, cause summarized",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "外部服务暂时不可用，自动退避等待（第 1 次），无需人工介入：gh: upstream outage (HTTP 503)"},
		want:   []string{"自动退避等待（第 1 次）", "无需人工介入", "外部服务暂时不可用（服务端故障）"},
		absent: []string{"当前受阻", "HTTP 503"},
	},
	{
		name: "bare unmatched cause stays verbatim",
		item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "读取 GitHub 失败"},
		want:   []string{"正在自动退避重试，暂无需人工介入", "读取 GitHub 失败"},
		absent: []string{"当前受阻", "需要人工处理"},
	},
}

// waitNoticeItems instantiates the cases and adds the #672 post-fix server
// shape: the stored Detail carries no clock time; the moment travels on
// WaitNext and Reply renders it in the display zone.
func waitNoticeItems() []waitNoticeCase {
	utcNext := time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC) // 14:05:09 +08:00
	out := append([]waitNoticeCase(nil), waitNoticeCases...)
	out = append(out,
		waitNoticeCase{
			name: "auto backoff with structured next retry (fresh server)",
			item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
				Detail: "外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：gh: HTTP 503: service unavailable"},
			want:   []string{"外部服务暂时不可用（服务端故障）", "将于 2026-12-22 14:05:09 +08:00 自动重试，无需人工介入。"},
			absent: []string{"当前受阻", "06:05:09", "HTTP 503"},
			next:   &utcNext,
		},
		waitNoticeCase{
			name: "checks wait with structured next status query",
			item: protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "checks",
				Detail: "正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行"},
			want:   []string{"已查询 2 次，将于 2026-12-22 14:05:09 +08:00 自动查询状态）：", "无需人工介入"},
			absent: []string{"当前受阻", "复检", "\n将于 "},
			next:   &utcNext,
		},
	)
	for i := range out {
		if out[i].next != nil {
			n := *out[i].next
			out[i].item.WaitNext = &n
		}
	}
	return out
}

// TestTalkWaitNoticePassThrough drives the real bound-issue Talk path: the
// reply the user sees must be exactly the protocol rendering of the item —
// the connector adds no prefix, drops nothing, and invents no wording.
func TestTalkWaitNoticePassThrough(t *testing.T) {
	for _, tc := range waitNoticeItems() {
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
	for _, tc := range waitNoticeItems() {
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
			item := tc.item
			item.Issue = issue
			ft.desk.addItem("demo", item)
			// The status answer is the fixed template on the development
			// route (the issue page's explicit send); a topic's plain text
			// is a private Intake round since #999 and never renders it.
			ft.eng.mu.Lock()
			var convUser string
			for _, cv := range ft.eng.st.st.Convs {
				if cv.IssueID == issue.ID {
					convUser = cv.User
				}
			}
			ft.eng.mu.Unlock()
			dt, derr := ft.eng.Talk(t.Context(), TalkInput{Project: "demo", User: convUser, Issue: issue.ID, Text: "现在什么情况？"})
			if derr != nil {
				t.Fatal(derr)
			}
			got := dt.Reply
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
			// A legacy item without a structured timestamp carries the stored
			// line verbatim (or its transient summary); a fresh item renders the
			// structured WaitNext, so its exact output is asserted by tc.want and
			// tc.absent above.
			if tc.next == nil {
				want := tc.item.Detail
				if tc.item.Status == "blocked" && tc.item.WaitKind != "" {
					if s := protocol.TransientSummary(tc.item.Detail); s != "" {
						want = s
					}
				}
				if !strings.Contains(got, want) {
					t.Fatalf("feishu reply must carry the server wait rendering %q: %q", want, got)
				}
			}
			if tc.next != nil && !strings.Contains(got, "将于 2026-12-22 14:05:09 +08:00") {
				t.Fatalf("feishu reply must render the structured moment in the display zone: %q", got)
			}
		})
	}
}

// TestFeishuTopicNoticeEmbedsChecksScheduleInHeading drives the server-to-
// Feishu topic notice path: a server comment generated from Item.Reply()
// lands in the bound Feishu topic with the checks schedule inside the heading
// and no second schedule sentence.
func TestFeishuTopicNoticeEmbedsChecksScheduleInHeading(t *testing.T) {
	d, f, _, _ := doneSetup(t)
	next := time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC) // 14:05:09 +08:00
	item := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "7"}, Status: "blocked", WaitKind: "checks", WaitNext: &next,
		Detail: "正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行"}
	d.send(item, protocol.Comment{Role: "server", Text: item.Reply(), RequestID: "wait-ci-1"})
	got := f.waitReply(t).text
	for _, want := range []string{
		"正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次，将于 2026-12-22 14:05:09 +08:00 自动查询状态）：必需检查 “apps” 尚未上报或仍在运行",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("feishu topic notice %q missing %q", got, want)
		}
	}
	for _, absent := range []string{"复检", "\n将于 "} {
		if strings.Contains(got, absent) {
			t.Fatalf("feishu topic notice %q must not contain %q", got, absent)
		}
	}
}

// TestWaitNextJSONBackwardCompatibility pins the wire contract the Web
// Console and any other client relies on: wait_next travels as an RFC3339
// timestamp with its zone, stays absent on items without a structured
// moment, and an old payload without the field unmarshals into a nil
// WaitNext whose rendering never errors.
func TestWaitNextJSONBackwardCompatibility(t *testing.T) {
	utcNext := time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC)
	fresh := protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote", WaitNext: &utcNext}
	raw, err := json.Marshal(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"wait_next":"2026-12-22T06:05:09Z"`) {
		t.Fatalf("wait_next must be a zoned RFC3339 timestamp, got %s", raw)
	}
	var back protocol.Item
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.WaitNext == nil || !back.WaitNext.Equal(utcNext) {
		t.Fatalf("wait_next round-trips: %+v", back.WaitNext)
	}
	var legacy protocol.Item
	if err := json.Unmarshal([]byte(`{"project":"demo","issue":{"id":"d1"},"status":"blocked","wait_kind":"remote","detail":"外部服务暂时不可用"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.WaitNext != nil {
		t.Fatalf("a payload without wait_next keeps nil: %+v", legacy.WaitNext)
	}
	if reply := legacy.Reply(); strings.Contains(reply, "将于") {
		t.Fatalf("legacy rendering never invents a retry moment: %q", reply)
	}
}

// #672 F5：真实的飞书 webhook 回复路径（/feishu/webhook → hub →
// TalkByFeishu → Item.Reply → fake Feishu 回信）收到旧格式 503 自动退避
// Detail（无结构化 WaitNext）时，用户看到的回信必须保留 head——重试计数
// 与自动重试、无需人工介入说明——并把原始英文原因换成简短中文摘要。
func TestFeishuWebhookLegacy503WaitLineKeepsHeadAndCount(t *testing.T) {
	ft := newFeishuTest(t, "", func(d *mockDesk) {
		d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "blocked", WaitKind: "remote",
			Detail: "外部服务暂时不可用，自动退避等待（第 2 次，将于 2026-12-22 06:05:09 自动重试，无需人工介入）：github list comments: gh: No server is currently available to service your request. Sorry about that. Please try resubmitting your request and contact us if the problem persists. (HTTP 503)"})
	})
	// Seed the p2p conversation already bound to the blocked issue, as an
	// older client's persisted state would carry it.
	ft.eng.mu.Lock()
	c := ft.eng.st.newConversation("feishu", fsIdentity("p2p", "oc-d", "", "ou_a"), "demo", "oc-d")
	c.Bot = ft.eng.cfg.Feishu.AppID
	c.IssueID = "d1"
	ft.eng.mu.Unlock()
	var convUser string
	ft.eng.mu.Lock()
	for _, cv := range ft.eng.st.st.Convs {
		if cv.IssueID == "d1" {
			convUser = cv.User
		}
	}
	ft.eng.mu.Unlock()
	dt, err := ft.eng.Talk(t.Context(), TalkInput{Project: "demo", User: convUser, Issue: "d1", Text: "怎么样了？"})
	if err != nil {
		t.Fatal(err)
	}
	req := struct{ text string }{text: dt.Reply}
	for _, want := range []string{
		"#d1",
		"自动退避等待（第 2 次",
		"将于 2026-12-22 06:05:09 自动重试",
		"无需人工介入",
		"外部服务暂时不可用（服务端故障）",
	} {
		if !strings.Contains(req.text, want) {
			t.Fatalf("feishu reply = %q, want it to keep %q", req.text, want)
		}
	}
	for _, absent := range []string{"当前受阻", "HTTP 503", "github list comments", "Sorry about that"} {
		if strings.Contains(req.text, absent) {
			t.Fatalf("feishu reply = %q, must not leak %q", req.text, absent)
		}
	}
}
