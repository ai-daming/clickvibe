package audit

import (
	"fmt"
	"regexp"
	"strings"
)

// Output bounds. Every untrusted string is rune-truncated before it is
// embedded in a comment body, and the assembled body is bounded again before
// the marker is appended, so one noisy review can never produce a giant post.
const (
	headlineLimit = 280  // decision brief / summary headline
	findingLimit  = 240  // per-finding headline line
	detailLimit   = 900  // per-item evidence paragraph
	causeLimit    = 240  // reconcile cause (mirrors gh stderr summaries)
	gateLimit     = 40   // scope-audit / breaker enum values
	maxBodyRunes  = 6000 // whole comment body, marker excluded

	// Verbatim-transcript redaction bounds. Values shorter than
	// minVerbatimRunes are still redacted, but only at token boundaries so
	// generic short words cannot cause false-positive matches; the per-value
	// length and pattern count are capped to bound CPU on hostile inputs.
	minVerbatimRunes = 12
	maxVerbatimTexts = 200
	maxVerbatimChars = 2000

	markerTaskLimit = 64
	markerKeyLimit  = 120
)

// redactor removes verbatim occurrences of human replies and steering entries
// from audit text. Those transcripts are private to the Feishu/HITL channel
// and must never reach GitHub, even when a reviewer quotes them. Patterns
// always run on the full untruncated text: a length bound taken first would
// leave cut-off excerpts that no longer match.
type redactor struct {
	patterns []redaction
}

// redaction pairs a compiled pattern with its replacement; short private
// values keep their surrounding token boundaries in $1/$2 so only whole
// tokens are replaced.
type redaction struct {
	pattern *regexp.Regexp
	replace string
}

// newRedactor builds the verbatim patterns for a reply text and its steering
// entries. Whole texts and their individual lines are matched whitespace-
// flexibly, so a quoted line survives tab/multiple-space reformatting and
// spans of a multiline entry are caught as a block too.
func newRedactor(reply string, steering []string) *redactor {
	seen := map[string]bool{}
	r := &redactor{}
	add := func(text string) {
		for _, line := range strings.Split(text, "\n") {
			r.addText(line, seen)
		}
		r.addText(text, seen)
	}
	if strings.TrimSpace(reply) != "" {
		add(reply)
	}
	for _, entry := range steering {
		if strings.TrimSpace(entry) != "" {
			add(entry)
		}
	}
	return r
}

func (r *redactor) addText(text string, seen map[string]bool) {
	normalized := strings.Join(strings.Fields(text), " ")
	if normalized == "" || len(normalized) > maxVerbatimChars ||
		len(r.patterns) >= maxVerbatimTexts || seen[normalized] {
		return
	}
	seen[normalized] = true
	quoted := strings.ReplaceAll(regexp.QuoteMeta(normalized), " ", `\s+`)
	if len([]rune(normalized)) < minVerbatimRunes {
		// Short private values stay redacted, but anchored on token
		// boundaries: an embedded run inside a longer word never matches.
		pattern, err := regexp.Compile(`(^|[^A-Za-z0-9_])(?:` + quoted + `)($|[^A-Za-z0-9_])`)
		if err != nil {
			return
		}
		r.patterns = append(r.patterns, redaction{pattern: pattern, replace: "$1[REDACTED]$2"})
		return
	}
	pattern, err := regexp.Compile(quoted)
	if err != nil {
		return
	}
	r.patterns = append(r.patterns, redaction{pattern: pattern, replace: "[REDACTED]"})
}

func (r *redactor) redact(text string) string {
	for _, red := range r.patterns {
		text = red.pattern.ReplaceAllString(text, red.replace)
	}
	return text
}

var (
	// GitHub OAuth tokens (ghp_/gho_/ghu_/ghs_/ghr_) and fine-grained PATs,
	// including suffixes containing underscores.
	auditTokenPattern = regexp.MustCompile(`(?:gh[pousr]|github_pat)_[A-Za-z0-9_]+`)
	// Bearer/basic/token authorization material, short values included.
	auditAuthPattern = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+[A-Za-z0-9._~+/=-]+`)
	// URL-embedded credentials (https://user:pass@host).
	auditURLCredentialPattern = regexp.MustCompile(`(?i)((?:https?|ssh|git)://)[^\s:@/]+:[^\s@/]+@`)
	// key=value / key: value secret assignments, quoted values included.
	auditKVSecretPattern = regexp.MustCompile(`(?i)\b(api[-_]?key|secret|password|passwd|passphrase|token|access[-_]?token|auth[-_]?token|client[-_]?secret|private[-_]?key|credentials?)\b(\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;'")\]]+)`)
	// Sensitive local absolute paths; repo-relative references are preserved.
	auditAbsPathPattern = regexp.MustCompile(`(?i)/(?:home|users|root|tmp|var|private|mnt|media|srv|opt|etc|data)/[^\s"'<>()\[\]{};,]+`)
	// Windows user-profile and temp paths.
	auditWinPathPattern = regexp.MustCompile(`(?i)[a-z]:\\(?:users|windows|temp)[^\s"'<>()\[\]{};,]*`)
	// Home-relative paths.
	auditTildePathPattern = regexp.MustCompile(`~/[^\s"'<>()\[\]{};,]+`)
)

// redactSecrets strips credential-shaped material: GitHub tokens, bearer and
// basic auth values, URL userinfo, key/value secret assignments, and sensitive
// local absolute paths. Repo-relative file references are left intact.
func redactSecrets(text string) string {
	text = auditTokenPattern.ReplaceAllString(text, "[REDACTED]")
	text = auditAuthPattern.ReplaceAllString(text, "$1 [REDACTED]")
	text = auditURLCredentialPattern.ReplaceAllString(text, "$1[REDACTED]@")
	text = auditKVSecretPattern.ReplaceAllString(text, "$1$2[REDACTED]")
	text = auditAbsPathPattern.ReplaceAllStringFunc(text, redactPath)
	text = auditWinPathPattern.ReplaceAllStringFunc(text, redactPath)
	text = auditTildePathPattern.ReplaceAllStringFunc(text, redactPath)
	return text
}

// redactPath replaces a sensitive local path, keeping sentence punctuation
// that the greedy match happened to swallow.
func redactPath(path string) string {
	if strings.HasSuffix(path, ".") {
		return "[REDACTED]."
	}
	return "[REDACTED]"
}

var (
	auditFencePattern = regexp.MustCompile("`{3,}")
	auditEscaper      = strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"@", "&#64;",
	)
)

// escapeMarkdown neutralizes hostile markup in untrusted text: HTML is
// escaped so it renders as plain text and cannot inject tags or close the
// audit marker, @mentions are rewritten to an inert entity so a crafted
// finding cannot page unrelated users, and long backtick runs cannot open a
// code fence that would swallow the rest of the comment.
func escapeMarkdown(text string) string {
	return auditFencePattern.ReplaceAllString(auditEscaper.Replace(text), "''")
}

// stripControls removes control characters (C0 except newline and tab, DEL,
// and the C1 range) so no terminal escape or invisible control can ride into
// a comment body or a log line; newline and tab survive for downstream
// folding.
func stripControls(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f:
			return -1
		}
		return r
	}, text)
}

// quote prepares one untrusted string for the comment body: control
// characters are dropped, verbatim private transcripts are removed first (on
// the full text, before any truncation), credential forms are redacted,
// hostile markup and mentions are escaped, and the result is rune-bounded.
func quote(r *redactor, text string, limit int) string {
	return bound(escapeMarkdown(redactSecrets(r.redact(stripControls(text)))), limit)
}

// sanitizeCause folds an error into a single-line, redacted, bounded summary
// safe for both the warning log and the GitHub body. Private transcripts are
// removed before the length bound — truncating first would strand cut-off
// excerpts no pattern can match — and it never returns a bare exit code
// without the underlying diagnostic text.
func sanitizeCause(r *redactor, err error) string {
	if err == nil {
		return ""
	}
	return bound(redactSecrets(r.redact(logField(err.Error()))), causeLimit)
}

// logField renders text for one warning line: control-free and collapsed to
// a single line.
func logField(text string) string {
	return singleLine(stripControls(text))
}

// singleLine collapses all whitespace runs so log lines stay one line.
func singleLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// bound rune-truncates text with an ellipsis marker.
func bound(text string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit]) + "..."
}

// canonicalMarkerField reduces dynamic marker text to a fixed safe charset so
// a crafted task ID or milestone key can never terminate the HTML comment
// early, carry whitespace, or forge another field.
func canonicalMarkerField(value string, limit int) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-', r == '_', r == '.', r == ':', r == '/', r == '=':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return bound(b.String(), limit)
}

var auditSHAPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// canonicalSHA keeps only well-formed lowercase hex SHA references; anything
// else (empty, truncated snapshots, injected text) reports as unknown.
func canonicalSHA(sha string) string {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if !auditSHAPattern.MatchString(sha) {
		return "unknown"
	}
	return sha
}

// prLink composes the canonical https://github.com pull URL from the
// validated repo handle and PR number only; snapshot URLs are never blended
// in. It returns "" when the repo or PR identity is unusable.
func prLink(repoOwnerName string, prNumber int) string {
	owner, name, ok := strings.Cut(strings.TrimSpace(repoOwnerName), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || prNumber <= 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, name, prNumber)
}
