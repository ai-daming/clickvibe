package protocol

import (
	"regexp"
	"strings"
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
	if it.WaitText != "" || it.Status != "blocked" || it.WaitKind == "" || it.WaitNext == nil {
		return ""
	}
	// A current clock-free checks wait already carries the schedule inside
	// its heading (waitLineWithNext); a second sentence would state the
	// moment twice.
	if it.checksHeadEmbedsNext() {
		return ""
	}
	verb := "自动重试"
	if it.WaitKind == "checks" {
		verb = "自动查询状态"
	}
	t := it.WaitNext.In(DisplayZone)
	return "将于 " + t.Format("2006-01-02 15:04:05 -07:00") + " " + verb + "，无需人工介入。"
}

// checksWaitHeads lists the current clock-free checks wait heads (the
// automatic-merge one and the approval one). Only these render the schedule
// from the structured WaitNext inside their heading; legacy heads keep their
// own verbatim wording and the standalone continuation sentence.
var checksWaitHeads = []string{
	"正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 ",
	"正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（已查询 ",
}

// splitCurrentChecksHead splits a current clock-free checks wait line into
// its fixed prefix through the query counter, the exact numeric count, and
// the cause after the head. Only the generated shape matches: legacy re-check
// or baked-clock heads and malformed diagnostics fall through unchanged.
func splitCurrentChecksHead(detail string) (prefix, count, rest string, ok bool) {
	for _, p := range checksWaitHeads {
		if !strings.HasPrefix(detail, p) {
			continue
		}
		tail := detail[len(p):]
		i := strings.Index(tail, " 次）：")
		if i <= 0 {
			continue
		}
		n := tail[:i]
		digits := true
		for _, r := range n {
			if r < '0' || r > '9' {
				digits = false
				break
			}
		}
		if !digits {
			continue
		}
		return p, n, tail[i+len(" 次）："):], true
	}
	return "", "", "", false
}

// checksHeadEmbedsNext reports whether this item's stored wait line begins
// with a current clock-free checks head whose rendered heading carries the
// schedule from WaitNext.
func (it Item) checksHeadEmbedsNext() bool {
	if it.Status != "blocked" || it.WaitKind != "checks" || it.WaitNext == nil {
		return false
	}
	_, _, _, ok := splitCurrentChecksHead(Diagnostic(it.Detail))
	return ok
}

// waitLineWithNext renders the user-facing wait line of a blocked automatic
// wait. For a current clock-free checks wait with a structured WaitNext, the
// schedule moves inside the heading, so the visible notice reads exactly
// "正在等待 CI 检查完成，...（已查询 N 次，将于 <时间> 自动查询状态）：" — the
// issue's requested shape — while the persisted Detail stays clock-free.
// Legacy heads keep their verbatim stored wording and the standalone
// continuation sentence; a missing WaitNext renders the stored line alone.
func waitLineWithNext(detail, kind string, next *time.Time) string {
	rendered := waitCause(detail)
	if kind == "checks" && next != nil {
		if prefix, count, rest, ok := splitCurrentChecksHead(rendered); ok {
			t := next.In(DisplayZone)
			return prefix + count + " 次，将于 " + t.Format("2006-01-02 15:04:05 -07:00") + " 自动查询状态）：" + rest
		}
	}
	return rendered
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
