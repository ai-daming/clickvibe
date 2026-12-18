package intake

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// URL credentials (https://user:pw@host/) and Authorization bearer tokens
// are always redacted, whether or not they were configured as secrets.
var (
	urlCredRe     = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/@\s]+@`)
	bearerRe      = regexp.MustCompile(`(?i)(Authorization[\s:]*Bearer\s+)[^\s,;"']+`)
	sensitiveKVRe = regexp.MustCompile(`(?i)\b(password|passwd|pwd|token|secret|api[_-]?key|access[_-]?key)\s*[:=]\s*[^\s&;,]+`)
)

// maxCauseRunes bounds every user-visible failure cause.
const maxCauseRunes = 300

// redact collapses a failure cause to a single bounded line with every
// configured secret replaced. Raw transport text (URLs, credentials, multi
// line output) must never reach a user or a chat.
func redact(text string, secrets []string) string {
	out := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r == 0 {
			return ' '
		}
		return r
	}, text)
	for _, s := range secrets {
		if s != "" {
			out = strings.ReplaceAll(out, s, "[已脱敏]")
		}
	}
	out = sensitiveKVRe.ReplaceAllString(out, "$1=[已脱敏]")
	out = urlCredRe.ReplaceAllString(out, "$1[已脱敏]@")
	out = bearerRe.ReplaceAllString(out, "$1[已脱敏]")
	if utf8.RuneCountInString(out) > maxCauseRunes {
		r := []rune(out)
		out = string(r[:maxCauseRunes]) + "…"
	}
	return out
}

// phaseErr marks the lifecycle stage of a failure plus the HTTP status it
// maps to. Its message is already bounded and redacted by construction.
type phaseErr struct {
	phase  string
	msg    string
	status int
}

func (e *phaseErr) Error() string { return e.phase + ": " + e.msg }

func failf(phase, format string, args ...any) error {
	return &phaseErr{phase: phase, msg: fmt.Sprintf(format, args...), status: 500}
}

func failStatus(status int, phase, format string, args ...any) error {
	return &phaseErr{phase: phase, msg: fmt.Sprintf(format, args...), status: status}
}

// causef builds a bounded, redacted, single-line cause from raw error text.
func causef(phase string, secrets []string, err error) error {
	return &phaseErr{phase: phase, msg: redact(err.Error(), secrets)}
}

// errMessage renders an error for JSON responses, making sure unknown error
// types still render bounded and single-line.
func errMessage(err error, secrets []string) string {
	if err == nil {
		return ""
	}
	return redact(err.Error(), secrets)
}
