package server

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The wait line is the authoritative display projection of an automatic
// wait: a common transient cause — the GitHub HTTP 503 of issue #672 —
// renders as the short Chinese summary beside the automatic-retry sentence,
// never as the raw English error a user would read as a request for manual
// action. The stored wait record keeps the full redacted cause; only the
// display projection is summarized. An unmatched cause stays verbatim, and
// a genuine hosted-CI wait keeps its own wording.
func TestWaitLine672ProjectsTransientSummary(t *testing.T) {
	t.Parallel()
	reason := "github list comments: gh: No server is currently available to service your request. Sorry about that. Please try resubmitting your request and contact us if the problem persists. (HTTP 503)"
	w := &extWait{Kind: "remote", Count: 2, Next: time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC), Reason: reason}
	line := waitLine(w)
	if !strings.Contains(line, "第 2 次") || !strings.Contains(line, "无需人工介入") {
		t.Fatalf("count and the automatic nature stay queryable: %q", line)
	}
	if !strings.Contains(line, "外部服务暂时不可用（服务端故障）") || strings.Contains(line, "HTTP 503") {
		t.Fatalf("the display projection renders the transient summary: %q", line)
	}
	// The full redacted cause stays in the persisted wait record — the
	// audit trail and the recovering Server never lose the root cause.
	if !strings.Contains(w.Reason, "HTTP 503") || !strings.Contains(w.Reason, "github list comments") {
		t.Fatalf("the stored reason keeps the raw redacted cause: %q", w.Reason)
	}
	// The projected line passes Reply unchanged: the summary text matches no
	// transient pattern, so no second substitution and no lost count.
	it := p.Item{Status: "blocked", WaitKind: w.Kind, WaitNext: &w.Next, Detail: line}
	reply := it.Reply()
	if !strings.Contains(reply, "第 2 次") || strings.Contains(reply, "HTTP 503") || !strings.Contains(reply, "+08:00") {
		t.Fatalf("the reply carries the summary line, the count and the zoned retry time: %q", reply)
	}
	// A genuine hosted-CI wait and a human pause keep their own wording —
	// the projection never rewrites them.
	if ci := waitLine(&extWait{Kind: "checks", Count: 1, Reason: reason}); !strings.Contains(ci, "正在等待 CI 检查完成") || strings.Contains(ci, "HTTP 503") {
		t.Fatalf("a genuine CI wait keeps its wording with the summarized cause: %q", ci)
	}
	if !strings.Contains(p.Item{Status: "blocked", Detail: "审批被拒绝。"}.Reply(), "当前受阻") {
		t.Fatal("a human block still reads as blocked")
	}
}
