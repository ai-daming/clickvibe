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
		verb = "自动查询状态"
	}
	t := it.WaitNext.In(DisplayZone)
	return "将于 " + t.Format("2006-01-02 15:04:05 -07:00") + " " + verb + "，无需人工介入。"
}

// TransientSummary renders one bounded, redacted transient failure cause as
// the short Chinese sentence a user reads while the system retries on its
// own. It reads the same classification table and precedence as
// TransientWording (transient.go), so every recognized transient class has a
// Chinese summary and a permanent or certificate refusal never gets one. An
// unmatched cause yields "" — the caller then keeps the stored redacted
// diagnostic instead of inventing one.
func TransientSummary(text string) string {
	return transientSummary(text)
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

// waitAutoFallback is the standalone automatic-wait sentence for a blocked
// auto-wait whose Detail has no real generated wait-line head (see
// splitWaitHead). WaitKind is the authority — the sentence always states
// that the system retries on its own and that no human action is needed.
// When the bare cause itself is a recognized transient external failure
// (TransientSummary), the external-backoff wording is used whatever the
// wait kind: a checks wait whose re-check attempt hit an HTTP 503 is an
// external outage, not a normal CI wait, and must not claim the checks are
// merely pending. A cause matching no transient class keeps the kind's own
// wording — a genuine checks wait still reads as waiting for CI.
func waitAutoFallback(kind, detail string) string {
	if TransientSummary(detail) != "" {
		return "外部服务暂时不可用，正在自动退避重试，暂无需人工介入。"
	}
	if kind == "checks" {
		return "正在等待 CI 检查完成，通过后自动合入，无需人工介入。"
	}
	return "外部服务暂时不可用，正在自动退避重试，暂无需人工介入。"
}

var waitHeadRe = regexp.MustCompile(`^(?:` +
	`外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 \d+ 次）：|` +
	`外部服务暂时不可用，自动退避等待（第 \d+ 次，将于 \d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?: \(UTC\+\d{2}:\d{2}\))? 自动重试，无需人工介入）(?:：|: )|` +
	`外部服务暂时不可用，自动退避等待（第 \d+ 次），无需人工介入：|` +
	`正在等待 CI 检查完成，通过后自动合入，无需人工介入（(?:第 \d+ 次复检|已查询 \d+ 次)）：|` +
	`正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 \d+ 次，将于 \d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?: \(UTC\+\d{2}:\d{2}\))? 自动复检）(?:：|: )|` +
	`正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（(?:第 \d+ 次复检|已查询 \d+ 次)）：|` +
	`正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（第 \d+ 次，将于 \d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?: \(UTC\+\d{2}:\d{2}\))? 自动复检）(?:：|: ))`)

// splitWaitHead recognizes a persisted wait line's head only at the very
// start of the diagnostic and only in a shape the server has actually
// generated (see waitHeadRe): the current clock-free query head, its older
// stored re-check wording, the legacy head with its baked-in clock, or the
// older trailing-marker head. A marker
// like 无需人工介入 appearing anywhere else — inside a diagnostic body, an
// upstream message quoting it, whatever — never makes a wait line: a
// Detail that does not begin with a real generated head is a bare cause,
// and the caller (item.go) states the automatic semantics from WaitKind.
// The head is returned verbatim — its own counter and baked clock text
// stay exactly as stored, never re-guessed in another timezone.
func splitWaitHead(detail string) (head, cause string, ok bool) {
	loc := waitHeadRe.FindStringIndex(detail)
	if loc == nil || loc[0] != 0 {
		return "", "", false
	}
	return detail[:loc[1]], detail[loc[1]:], true
}

// waitCause renders the user-facing text of a blocked automatic wait's
// stored Detail. A persisted wait line begins with a real generated head
// (waitHeadRe); only the cause after its separator is summarized and the
// head — retry count, any baked-in clock text — is kept verbatim, so an
// old 503 record still reads as an automatic retry with its count, not as
// a bare cause. A current Detail whose cause is already the Chinese
// summary passes through unchanged, so the automatic wording is never
// duplicated. A Detail without a real generated head — including one that
// merely mentions 无需人工介入 mid-body — is judged whole as a bare cause;
// the caller (item.go) states the automatic semantics from WaitKind.
// Whatever the shape, the raw cause stays in the stored Detail for the
// audit trail.
func waitCause(detail string) string {
	if head, cause, ok := splitWaitHead(detail); ok {
		if s := TransientSummary(cause); s != "" {
			return head + s
		}
		return detail
	}
	return transientCause(detail)
}
