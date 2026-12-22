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

func ExecutionDiagnosticText(text string, secrets ...string) string {
	text = claimDiagnosticPath.ReplaceAllString(text, "[claim]")
	text = credentials.ReplaceAllString(text, "[redacted]")
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return DiagnosticTail(text)
}
