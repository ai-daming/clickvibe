package protocol

import (
	"regexp"
	"time"
)

// DisplayZone is the fixed UTC+08:00 display zone of every server-rendered
// plain text (Feishu notifications, Reply texts). Fixed, configured-free and
// deployment-independent: the time itself states its offset, and the Web
// Console renders WaitNext in the browser's own zone from the structured
// field instead.
var DisplayZone = time.FixedZone("UTC+08:00", 8*3600)

// waitNextLine renders the automatic wait's absolute continuation moment in
// DisplayZone. Only a blocked auto-wait with a structured timestamp renders
// it: human holds and legacy records without the field keep their own
// wording, unchanged.
func (it Item) waitNextLine() string {
	if it.Status != "blocked" || it.WaitKind == "" || it.WaitNext == nil {
		return ""
	}
	verb := "自动重试"
	if it.WaitKind == "checks" {
		verb = "自动复检"
	}
	t := it.WaitNext.In(DisplayZone)
	return "将于 " + t.Format("2006-01-02 15:04:05 -07:00") + " " + verb + "，无需人工介入。"
}

// The short Chinese summaries of the common transient external failures an
// automatic wait arms for. The matched wording is already classified
// transient at its source — nothing here classifies, it only renders — so a
// plain, bounded sentence replaces the raw English error the user would
// otherwise read as a request for manual action. An unmatched cause keeps
// the stored redacted diagnostic verbatim.
var transientSummaries = []struct {
	pattern *regexp.Regexp
	text    string
}{
	// GitHub and model APIs deliver their real temporary limits as 429s
	// (or as 403 rate-limit statements, already filtered at the source).
	{regexp.MustCompile(`(?i)(http[/ ]?429\b|error[:,] ?429\b|rate limit|rate_limited|too many requests)`),
		"触发 API 速率限制，等待限制窗口重置。"},
	// The outage statuses only; 501/505 are permanent refusals that never
	// arm a wait, and bare digits (issue numbers, exit codes) never match.
	{regexp.MustCompile(`(?i)(http[/ ]?(502|503|504|529)\b|error[:,] ?(502|503|504|529)\b|bad gateway|service unavailable|internal server error)`),
		"外部服务暂时不可用（服务端故障），正在等待恢复。"},
	{regexp.MustCompile(`(?i)(timeout|timed? ?out|context deadline exceeded)`),
		"网络请求超时，正在重试。"},
	{regexp.MustCompile(`(?i)(no such host|temporary failure|could not resolve host|connection (refused|reset|was reset)|network is (unreachable|down)|failed to connect|tls handshake|ssl connect|empty reply)`),
		"网络连接暂时失败，正在重试。"},
	{regexp.MustCompile(`(?i)quota`),
		"配额暂时用尽，等待使用窗口重置。"},
}

// TransientSummary renders one bounded, redacted transient failure cause as
// the short Chinese sentence a user reads while the system retries on its
// own. It returns "" when the cause matches no known transient wording —
// the caller then keeps the stored diagnostic instead of inventing one.
func TransientSummary(text string) string {
	for _, s := range transientSummaries {
		if s.pattern.MatchString(text) {
			return s.text
		}
	}
	return ""
}

// transientCause renders the user-facing cause of an automatic wait: the
// short summary when the cause matches a known transient wording, the
// stored redacted diagnostic otherwise. The stored Detail itself always
// keeps the full cause for the audit trail.
func transientCause(detail string) string {
	if s := TransientSummary(detail); s != "" {
		return s
	}
	return detail
}
