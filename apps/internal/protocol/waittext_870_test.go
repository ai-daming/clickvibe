package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestReplyUsesServerWaitText870(t *testing.T) {
	next := time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC)
	const (
		detail = "当前无法确认领取资格，稍后核对：HTTP 503"
		text   = detail + "\n计划检查：2026-12-22 14:05:09 +08:00"
		url    = "https://example.test/pull/7"
	)
	item := Item{Issue: Issue{ID: "7"}, Status: "blocked", Detail: detail,
		WaitKind: "remote", WaitNext: &next, WaitText: text, PR: PR{URL: url}}
	if got, want := item.Reply(), "#7 "+text+"\n"+url; got != want {
		t.Fatalf("Reply = %q, want %q", got, want)
	}
	raw, err := json.Marshal(item)
	if err != nil || strings.Contains(string(raw), "计划检查") {
		t.Fatalf("the Feishu projection must stay out of the console JSON: %s %v", raw, err)
	}
}
