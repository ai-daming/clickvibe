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
