package protocol

import (
	"regexp"
	"strings"
)

var credentials = regexp.MustCompile(`(?i)(?:bearer\s+|basic\s+|(?:token|secret|password|authorization|api[_-]?key)\s*["']?\s*[:=]\s*["']?\s*(?:(?:bearer|basic)\s+)?|gh[pousr]_|github_pat_|sk-)[^\s"',;]+|https?://[^/\s@]+@`)

// Diagnostic keeps the phase and cause, without leaking credentials into
// HTTP responses and user-facing errors. It does not shorten archived turns.
func Diagnostic(text string) string {
	msg := strings.Join(strings.Fields(credentials.ReplaceAllString(text, "[redacted]")), " ")
	if r := []rune(msg); len(r) > 400 {
		return string(r[:400]) + "…"
	}
	return msg
}

// DiagnosticTail is the bounded failure summary that keeps the cause's
// END: a long failure log — a model CLI's stderr, a CI job's console —
// carries its real root cause at the very end, so a head truncation keeps
// exactly the padding and loses the one line that decides. The redaction
// and the single-line collapse are the same as Diagnostic's; only the
// kept window differs, and it stays bounded either way.
func DiagnosticTail(text string) string {
	msg := strings.Join(strings.Fields(credentials.ReplaceAllString(text, "[redacted]")), " ")
	if r := []rune(msg); len(r) > 400 {
		return "…" + string(r[len(r)-400:])
	}
	return msg
}

const (
	TeamDiagnosticKind = "team_diagnostic"
	MaxDiagnosticBytes = 8 << 10
)

type ExecutionDiagnostic struct {
	ID     string `json:"id"`
	Phase  string `json:"phase"`
	Detail string `json:"detail"`
	Time   string `json:"time,omitempty"`
}

var claimDiagnosticPath = regexp.MustCompile(`(?i)(?:[^\s"'<>]*[/\\])?[a-f0-9]{48}(?:[/\\][^\s"'<>]*)?`)

// executionDiagnosticLine applies the shared execution-diagnostic
// sanitization, then whitespace is collapsed so the text stays single-line.
//
// The claim-shaped pattern runs last: a configured credential is an exact
// value the caller vouches for, and a valid 64-hex shared token contains a
// 48-hex run that the claim pattern would otherwise consume — turning its
// first 48 characters into [claim] and leaving the final 16 characters
// behind as a leak (#1110). The labeled credential patterns run first, the
// explicit secrets next, and the claim path last still catches every
// claim-shaped path or key that no credential already covered.
func executionDiagnosticLine(text string, secrets ...string) string {
	text = credentials.ReplaceAllString(text, "[redacted]")
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	text = claimDiagnosticPath.ReplaceAllString(text, "[claim]")
	return strings.Join(strings.Fields(text), " ")
}

// ExecutionDiagnosticText renders one bounded, redacted execution
// diagnostic keeping the tail, where a long failure log carries its real
// exit cause.
func ExecutionDiagnosticText(text string, secrets ...string) string {
	msg := executionDiagnosticLine(text, secrets...)
	if r := []rune(msg); len(r) > 400 {
		return "…" + string(r[len(r)-400:])
	}
	return msg
}

// ExecutionDiagnosticSummary renders one bounded, redacted diagnostic
// keeping both ends when text exceeds limit runes: the failure phase stays
// at the head and the actual exit cause stays at the tail. It uses the
// same sanitization as ExecutionDiagnosticText.
func ExecutionDiagnosticSummary(text string, limit int, secrets ...string) string {
	if limit <= 0 {
		return ""
	}
	msg := executionDiagnosticLine(text, secrets...)
	r := []rune(msg)
	if len(r) <= limit {
		return msg
	}
	if limit == 1 {
		return "…"
	}
	head := limit / 3
	tail := limit - head - 1
	return string(r[:head]) + "…" + string(r[len(r)-tail:])
}
