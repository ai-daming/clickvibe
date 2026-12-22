package protocol

import (
	"strings"
	"testing"
)

func TestStatusReply(t *testing.T) {
	for status, want := range map[string]string{"running": "", "starting": "启动", "available": "等待 Team 领取", "blocked": "受阻", "approval": "等待批准合并", "needs_input": "等待你的答复", "paused": "暂停", "cancelled": "取消", "closed": "已完成", "queue": "合并队列中等待按序合入"} {
		x := Item{Status: status, Issue: Issue{ID: "541"}, Detail: "具体原因", PR: PR{URL: "https://example.org/pr/1", Merged: status == "closed"}}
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
	waitLine := "正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 2 次，将于 2026-12-22 09:50:03 自动复检）：必需检查 “apps” 尚未上报或仍在运行"
	x := Item{Status: "blocked", WaitKind: "checks", Issue: Issue{ID: "558"}, Detail: waitLine}
	got := x.Reply()
	if n := strings.Count(got, "正在等待 CI 检查完成"); n != 1 {
		t.Fatalf("the CI wait sentence appears exactly once: %d in %q", n, got)
	}
	if !strings.Contains(got, "第 2 次") || !strings.Contains(got, "2026-12-22 09:50:03") {
		t.Fatalf("the wait line's count and absolute next check stay visible: %q", got)
	}
	fallback := Item{Status: "blocked", WaitKind: "checks", Issue: Issue{ID: "558"}}
	if fb := fallback.Reply(); !strings.Contains(fb, "正在等待 CI 检查完成") {
		t.Fatalf("a Detail-less checks wait keeps the sentence: %q", fb)
	}
	other := Item{Status: "blocked", Issue: Issue{ID: "558"}, Detail: "外部服务暂时不可用"}
	if got := other.Reply(); !strings.Contains(got, "当前受阻") || !strings.Contains(got, "外部服务暂时不可用") {
		t.Fatalf("a non-checks block keeps its wording: %q", got)
	}
}
