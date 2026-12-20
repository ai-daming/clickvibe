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
