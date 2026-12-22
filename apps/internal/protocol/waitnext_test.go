package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// An automatic wait never reads as "当前受阻": the reply states the system
// is retrying on its own, renders the common transient causes as the short
// Chinese summary instead of the raw English error, and appends the next
// retry in the fixed display zone from the structured WaitNext field.
func TestAutoWaitReplyRendersRetryAndSummary(t *testing.T) {
	t.Parallel()
	next := time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC)
	x := Item{
		Status:   "blocked",
		WaitKind: "merge",
		Detail:   "外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：github list comments: gh: No server is currently available to service your request. Sorry about that. (HTTP 503)",
		WaitNext: &next,
		Issue:    Issue{ID: "637"},
	}
	got := x.Reply()
	if strings.Contains(got, "当前受阻") {
		t.Fatalf("an automatic wait never reads as 当前受阻: %q", got)
	}
	if !strings.Contains(got, "外部服务暂时不可用（服务端故障）") || strings.Contains(got, "No server is currently available") {
		t.Fatalf("the raw English error is rendered as the short summary: %q", got)
	}
	// 06:05:09 UTC is 14:05:09 in the fixed display zone — the moment the
	// East-eight user actually reads, with its explicit offset.
	if !strings.Contains(got, "2026-12-22 14:05:09 +08:00") || !strings.Contains(got, "自动重试，无需人工介入") {
		t.Fatalf("the reply renders the display-zone retry moment: %q", got)
	}

	x.WaitKind = "checks"
	if got = x.Reply(); !strings.Contains(got, "自动复检") {
		t.Fatalf("a checks wait names the re-check: %q", got)
	}
}

// A blocked status without an automatic wait keeps the human-to-do wording,
// and an automatic wait without the structured timestamp (a legacy reader's
// view of a new record, or an old record) renders without a time and
// without error.
func TestReplyCompatWithoutAutoWaitOrWaitNext(t *testing.T) {
	t.Parallel()
	genuine := Item{Status: "blocked", Issue: Issue{ID: "640"}, Detail: "依赖 #602 未完成"}
	if got := genuine.Reply(); !strings.Contains(got, "当前受阻") || strings.Contains(got, "自动重试") {
		t.Fatalf("a genuine block keeps its wording: %q", got)
	}
	auto := Item{Status: "blocked", WaitKind: "publish", Issue: Issue{ID: "640"},
		Detail: "外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 1 次）：dial tcp: connection refused"}
	got := auto.Reply()
	if strings.Contains(got, "将于") || strings.Contains(got, "+08:00") {
		t.Fatalf("no structured timestamp means no rendered time: %q", got)
	}
	if !strings.Contains(got, "网络连接暂时失败") {
		t.Fatalf("the summary still renders from the stored cause: %q", got)
	}
	// A cause matching no known transient wording keeps the stored
	// redacted diagnostic verbatim.
	odd := Item{Status: "blocked", WaitKind: "model", Issue: Issue{ID: "640"}, Detail: "必需检查 “apps” 尚未上报或仍在运行"}
	if got := odd.Reply(); !strings.Contains(got, "必需检查 “apps” 尚未上报或仍在运行") {
		t.Fatalf("an unmatched cause keeps the stored diagnostic: %q", got)
	}
}

// WaitNext marshals as the RFC3339 wait_next field, omitted on records
// without one — the Web Console contract.
func TestWaitNextJSONContract(t *testing.T) {
	t.Parallel()
	next := time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC)
	b, err := json.Marshal(Item{Status: "blocked", WaitKind: "merge", WaitNext: &next})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"wait_next":"2026-12-22T06:05:09Z"`) {
		t.Fatalf("wait_next marshals as RFC3339: %s", b)
	}
	b, err = json.Marshal(Item{Status: "paused"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "wait_next") {
		t.Fatalf("wait_next is omitted without an automatic wait: %s", b)
	}
}

// The transient summaries cover the failure classes the automatic backoff
// actually arms for; anything else yields no summary.
func TestTransientSummaryClasses(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"gh: HTTP 429: rate limit exceeded":                   "速率限制",
		"gh: HTTP 503":                                        "服务端故障",
		"git fetch failed: bad gateway":                       "服务端故障",
		"dial tcp: lookup api.github.com: no such host":       "网络连接",
		"context deadline exceeded":                           "超时",
		"command timed out after 120000 ms":                   "超时",
		"quota window reset":                                  "配额",
		"必需检查 “apps” 尚未上报":                                    "",
		"HTTP 401: Bad credentials":                           "",
		"github list comments: HTTP 503: service unavailable": "服务端故障",
	} {
		if got := TransientSummary(text); !strings.Contains(got, want) || want == "" && got != "" {
			t.Fatalf("%q: got %q, want %q", text, got, want)
		}
	}
	// Bare digits never match — issue numbers and exit codes print as bare
	// digits too.
	if got := TransientSummary("依赖 #503 未完成"); got != "" {
		t.Fatalf("bare digits never classify: %q -> %q", "依赖 #503 未完成", got)
	}
}
