package intakeagent

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode"
)

var repoRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

var (
	diagnosticURL        = regexp.MustCompile(`(?i)(?:https?|socks5h?)://[^\s"'<>]+`)
	diagnosticToken      = regexp.MustCompile(`(?i)\b(?:(?:gh[pousr]|github_pat)_[a-z0-9_]+|(?:bearer|basic)\s+[a-z0-9._~+/=-]+)`)
	diagnosticAssignment = regexp.MustCompile(`(?i)\b(?:authorization|cookie|[a-z0-9_-]*(?:token|secret|password|api[_-]?key))\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s,;]+)`)
)

// envPrefixes that would make gh fall back to generic user credentials or
// ambient git/github behaviour; they are all replaced deterministically so
// only explicitly configured values are visible to the child process.
type limitedBuffer struct {
	b             []byte
	limit         int64
	limitExceeded bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if int64(len(l.b))+int64(len(p)) > l.limit {
		l.limitExceeded = true
		// Retain the leading bytes even when a single write blows past the
		// limit, so a safe stderr prefix survives for diagnostics; the
		// truncated tail is sanitized (incomplete trailing line dropped via
		// ghTruncatedDiagnostic) before it can reach any rendered error.
		if room := l.limit - int64(len(l.b)); room > 0 {
			l.b = append(l.b, p[:room]...)
			return int(room), io.ErrShortWrite
		}
		return 0, io.ErrShortWrite
	}
	l.b = append(l.b, p...)
	return len(p), nil
}

func (l *limitedBuffer) String() string { return string(l.b) }

// ghTruncatedDiagnostic renders a single-line redacted diagnostic from
// output that was captured only up to a hard byte limit. Everything after
// the last newline (the incomplete trailing line, cut mid-stream by the
// limit) is dropped before redaction so a secret split at the truncation
// boundary can never be partially rendered; when no complete line was
// captured, nothing is rendered at all.
func ghTruncatedDiagnostic(detail string) string {
	if i := strings.LastIndexByte(detail, '\n'); i >= 0 {
		detail = detail[:i+1]
	} else {
		detail = ""
	}
	return ghDiagnostic(detail)
}

func ghDiagnostic(detail string) string {
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if secret := os.Getenv(key); secret != "" {
			detail = strings.ReplaceAll(detail, secret, "[REDACTED]")
		}
	}
	detail = diagnosticURL.ReplaceAllString(detail, "[URL]")
	detail = diagnosticToken.ReplaceAllString(detail, "[REDACTED]")
	detail = diagnosticAssignment.ReplaceAllString(detail, "[REDACTED]")
	detail = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, detail)
	detail = strings.Join(strings.Fields(detail), " ")
	const maxRunes = 240
	if runes := []rune(detail); len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return detail
}

func validRepo(repo string) error {
	if !repoRe.MatchString(repo) {
		return fmt.Errorf("invalid repo id %q", repo)
	}
	return nil
}
