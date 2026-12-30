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
	if !strings.Contains(got, "\n将于 2026-12-22 14:05:09 +08:00 自动重试，无需人工介入。") {
		t.Fatalf("the reply renders the display-zone retry moment in its own sentence: %q", got)
	}

	x.WaitKind = "checks"
	x.Detail = "正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行"
	got = x.Reply()
	// The requested visible notice places the schedule inside the heading;
	// no separate continuation sentence repeats it.
	if !strings.Contains(got, "（已查询 2 次，将于 2026-12-22 14:05:09 +08:00 自动查询状态）：") || strings.Contains(got, "\n将于 ") || strings.Contains(got, "复检") {
		t.Fatalf("a checks wait embeds the schedule in its heading: %q", got)
	}
	// A checks wait without the structured timestamp renders without a time.
	x.WaitNext = nil
	if got = x.Reply(); strings.Contains(got, "将于 ") || !strings.Contains(got, "已查询 2 次") {
		t.Fatalf("no structured timestamp means no rendered time: %q", got)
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

// TestTransientSummaryRegressionMatrix pins the one-source contract: every
// wording class TransientWording classifies gets the matching Chinese
// summary, including the production GnuTLS/Ubuntu and macOS DNS phrasings,
// while the deterministic refusals (including certificate/TLS configuration
// and a 503 riding a billing refusal) keep their precedence and never
// summarize as transient.
func TestTransientSummaryRegressionMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		text string
		want string // required summary fragment; "" means no summary
	}{
		// Rate limits: HTTP/CLI statuses and the remote's explicit statements.
		{"http 429", "gh: HTTP 429: Too Many Requests (rate limit exceeded)", "速率限制"},
		{"error 429", "API Error: 429 {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\"}}", "速率限制"},
		{"secondary rate limit on 403", "HTTP 403: You have exceeded a secondary rate limit", "速率限制"},
		{"graphql rate limit already exceeded", "merge: github get issue: GraphQL: API rate limit already exceeded for user ID 287653203.", "速率限制"},
		{"graphql rate limit already exceeded on 403", "gh: HTTP 403: GraphQL: API rate limit already exceeded for user ID 287653203.", "速率限制"},
		{"too many requests", "gh: too many requests", "速率限制"},
		{"rate_limited", "stream error: RATE_LIMITED; please retry", "速率限制"},
		// Outages and temporary unavailability.
		{"http 500", "gh: HTTP 500: Internal Server Error", "服务端故障"},
		{"error 500", "api error: 500 Internal Server Error", "服务端故障"},
		{"http 502", "gh: HTTP 502: Server Error", "服务端故障"},
		{"http 503", "gh: HTTP 503: Service Unavailable", "服务端故障"},
		{"http 504", "gh: HTTP 504: Gateway Time-out", "服务端故障"},
		{"http 529", "server error 529 overloaded_error", "服务端故障"},
		{"bad gateway", "git fetch failed: bad gateway", "服务端故障"},
		{"temporarily unavailable", "the service is temporarily unavailable, try again later", "服务端故障"},
		{"temporary unavailable", "service temporary unavailable", "服务端故障"},
		// Timeouts, including the hyphenated Gateway Time-out wording.
		{"workspace routing discovery timeout", "ERROR: workspace routing discovery timed out", "模型调用阶段，工作区路由发现超时"},
		{"workspace routing timeout beats generic timeout", "request timed out: workspace routing discovery timed out", "模型调用阶段，工作区路由发现超时"},
		{"gateway time-out", "Gateway Time-out", "超时"},
		{"timed out", "command timed out after 120000 ms", "超时"},
		{"timeout", "net/http: TLS handshake timeout", "超时"},
		{"i/o timeout", "dial tcp 140.82.112.5:443: i/o timeout", "超时"},
		{"context deadline", "context deadline exceeded (Client.Timeout exceeded while awaiting headers)", "超时"},
		// Ubuntu git/libcurl-gnutls transient TLS disconnects.
		{"gnutls non-properly terminated", "merge: github fetch base: fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated.", "网络连接"},
		{"gnutls recv error", "fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS recv error (-54): Error in the pull function.", "网络连接"},
		// DNS and connection failures on macOS, Linux and libcurl.
		{"macos dns", "dial tcp: lookup api.github.com: nodename nor servname provided, or not known", "网络连接"},
		{"linux dns", "dial tcp: lookup api.github.com: Temporary failure in name resolution", "网络连接"},
		{"no such host", "Get \"https://api.github.com\": dial tcp: lookup api.github.com: no such host", "网络连接"},
		{"could not resolve host", "fatal: unable to access 'https://github.com/acme/demo.git/': Could not resolve host: github.com", "网络连接"},
		{"error connecting to", "gh: error connecting to api.github.com (check your internet connection or github.api configuration)", "网络连接"},
		{"connection refused", "dial tcp 140.82.112.5:443: connect: connection refused", "网络连接"},
		{"connection reset", "read tcp 10.0.0.2:52344->140.82.112.5:443: read: connection reset by peer", "网络连接"},
		{"connection was reset", "fatal: unable to access 'https://github.com/acme/demo.git/': OpenSSL SSL_read: Connection was reset, errno 54", "网络连接"},
		{"failed to connect", "curl: (7) Failed to connect to github.com port 443: Connection refused", "网络连接"},
		{"ssl connect error", "curl: (35) SSL connect error", "网络连接"},
		{"empty reply", "curl: (52) Empty reply from server", "网络连接"},
		{"network unreachable", "connect: network is unreachable", "网络连接"},
		{"network down", "connect: network is down", "网络连接"},
		// Temporary quota / usage windows that reset, whether named quota or
		// limit.
		{"quota reset", "monthly quota reached; your quota will reset on the 1st at 00:00 UTC", "配额"},
		{"limit reset", "usage limit reached. your limit will reset at 3pm", "配额"},
		// Precedence and fallbacks: permanent, certificate, billing and
		// manual wording never become a transient summary.
		{"billing beats 503", "gh: HTTP 503 while billing reports your billing quota is exhausted", ""},
		{"auth beats 429", "API Error: 429 invalid API key", ""},
		{"bare 403 refusal", "gh: HTTP 403: Forbidden", ""},
		{"graphql limit beats auth", "GraphQL: API rate limit already exceeded (HTTP 401: Bad credentials)", ""},
		{"graphql limit beats billing", "GraphQL: API rate limit already exceeded (billing quota exhausted)", ""},
		{"certificate refusal", "fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: The certificate is not trusted.", ""},
		{"tls fatal alert", "fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: A TLS fatal alert has been received.", ""},
		{"ssl certificate problem", "curl: (35) SSL connect error: SSL certificate problem: unable to get local issuer certificate", ""},
		{"permission refusal", "timeout: HTTP 503 reading /tmp/lead.lines.n: permission denied", ""},
		{"routing timeout with permission refusal", "workspace routing discovery timed out; permission denied", ""},
		{"bare issue number", "依赖 #503 未完成", ""},
		{"manual CI cause", "必需检查 “apps” 尚未上报或仍在运行", ""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := TransientSummary(tc.text)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("TransientSummary(%q) = %q, want no summary", tc.text, got)
				}
				if TransientWording(tc.text) {
					t.Fatalf("TransientWording(%q) = true, want refusal/fallback", tc.text)
				}
				return
			}
			if !TransientWording(tc.text) {
				t.Fatalf("TransientWording(%q) = false, want recognized transient", tc.text)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("TransientSummary(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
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
