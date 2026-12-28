package protocol

import (
	"strings"
	"testing"
	"time"
)

func TestStatusReply(t *testing.T) {
	for status, want := range map[string]string{"running": "", "starting": "启动", "available": "等待 Team 领取", "blocked": "受阻", "approval": "等待批准合并", "needs_input": "等待你的答复", "paused": "暂停", "cancelled": "取消", "closed": "已完成", "queue": "合并队列中等待按序合入"} {
		x := Item{Status: status, Issue: Issue{ID: "541"}, Detail: "具体原因", PR: PR{URL: "https://example.org/pr/1", Merged: status == "closed"}}
		if status == "needs_input" {
			x.Result = &ResultFact{Kind: ResultNeedsInput, WaitID: "q", Question: x.Detail}
		}
		got := x.Reply()
		if status == "running" && got != "" || !strings.Contains(got, want) || status != "running" && !strings.Contains(got, "#541") {
			t.Fatal(status, got)
		}
		if status == "needs_input" && !strings.Contains(got, x.Detail) || status == "closed" && !strings.Contains(got, x.PR.URL) || status == "queue" && !strings.Contains(got, x.Detail) {
			t.Fatal(got)
		}
		if !strings.Contains(x.Created(), "#541") {
			t.Fatal(x.Created())
		}
	}
}

// A hosted-CI wait renders exactly once: the persisted wait line in Detail
// is the single authoritative rendering, the description never pastes its
// own copy of the sentence beside it, and an item without a Detail keeps
// the sentence as the fallback.
func TestBlockedChecksReplyDoesNotDuplicateWaitSentence(t *testing.T) {
	t.Parallel()
	next := time.Date(2026, 12, 22, 1, 50, 3, 0, time.UTC) // 09:50:03 +08:00
	waitLine := "正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行"
	x := Item{Status: "blocked", WaitKind: "checks", Issue: Issue{ID: "558"}, Detail: waitLine, WaitNext: &next}
	got := x.Reply()
	if n := strings.Count(got, "正在等待 CI 检查完成"); n != 1 {
		t.Fatalf("the CI wait sentence appears exactly once: %d in %q", n, got)
	}
	for _, want := range []string{"已查询 2 次", "2026-12-22 09:50:03 +08:00", "自动查询状态"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the wait line's query count and absolute next query stay visible: %q", got)
		}
	}
	// The requested visible notice places ，将于 <时间> 自动查询状态 inside
	// the heading, and no separate sentence repeats the schedule.
	if !strings.Contains(got, "（已查询 2 次，将于 2026-12-22 09:50:03 +08:00 自动查询状态）：") || strings.Contains(got, "\n将于 ") {
		t.Fatalf("the schedule renders inside the heading: %q", got)
	}
	if strings.Contains(got, "复检") {
		t.Fatalf("a normal CI wait never reads as a re-run: %q", got)
	}
	fallback := Item{Status: "blocked", WaitKind: "checks", Issue: Issue{ID: "558"}}
	if fb := fallback.Reply(); !strings.Contains(fb, "正在等待 CI 检查完成") || strings.Contains(fb, "复检") {
		t.Fatalf("a Detail-less checks wait keeps the sentence: %q", fb)
	}
	legacy := Item{Status: "blocked", WaitKind: "checks", Issue: Issue{ID: "558"},
		Detail: "正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 2 次，将于 2026-12-22 09:50:03 自动复检）：必需检查 “apps” 尚未上报或仍在运行"}
	if lg := legacy.Reply(); strings.Count(lg, "正在等待 CI 检查完成") != 1 || !strings.Contains(lg, "第 2 次") || !strings.Contains(lg, "2026-12-22 09:50:03") {
		t.Fatalf("a legacy stored wait line keeps its head and baked time: %q", lg)
	}
	other := Item{Status: "blocked", Issue: Issue{ID: "558"}, Detail: "外部服务暂时不可用"}
	if got := other.Reply(); !strings.Contains(got, "当前受阻") || !strings.Contains(got, "外部服务暂时不可用") {
		t.Fatalf("a non-checks block keeps its wording: %q", got)
	}
}
