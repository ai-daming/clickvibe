package protocol

import (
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

// waitLineHead is the separator every persisted wait line — legacy or
// current — puts between its head and its cause. The head carries the
// retry count and the automatic, no-human wording; the cause follows it.
const waitLineHead = "）："

// waitCause renders the user-facing text of a blocked automatic wait's
// stored Detail. A persisted wait line is "head）：cause": the head states
// the retry count and that the system retries on its own, and only the
// cause after the separator is summarized. Splitting keeps the legacy
// head — with its own baked-in clock text, which is never re-guessed or
// re-rendered in another timezone — so an old 503 record still reads as
// an automatic retry with its count, not as a bare cause; a current Detail
// whose cause is already the Chinese summary passes through unchanged, so
// the automatic wording is never duplicated. A Detail without the wait
// line shape (a bare cause on very old records) is judged whole. Whatever
// the shape, the raw cause stays in the stored Detail for the audit trail.
func waitCause(detail string) string {
	if i := strings.Index(detail, waitLineHead); i >= 0 && strings.Contains(detail[:i], "无需人工介入") {
		if s := TransientSummary(detail[i+len(waitLineHead):]); s != "" {
			return detail[:i+len(waitLineHead)] + s
		}
		return detail
	}
	return transientCause(detail)
}
