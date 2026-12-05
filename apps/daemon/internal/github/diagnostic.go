package github

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Typed gh CLI failure diagnostics — the source-diagnostic link of the #224
// failure chain: source diagnostic → task context → central bounded
// redaction → versioned safe event or typed live rendering → claim →
// transport → sanitized failure.
//
// One explicit contract, never inferred from textual prefixes:
//   - Error() is useful, bounded and secret-redacted, and ordinary
//     formatting (%v, %+v, %q) can only ever render that same text.
//   - The raw pre-redaction stderr stays in memory solely for egress
//     consumers, is exposed only via Diagnostic.Stderr, and only when the
//     capture is bounded AND complete (StderrState() == SourceComplete).
//     Truncated or proxy-mutated captures are labelled clearly and never
//     handed off.
//   - PersistLabel() is the only string intended for durable records; it is
//     a deterministic fixed-vocabulary classification with no dynamic
//     stderr material and needs no further redaction.

// Invocation modes.
const (
	// ModeRead marks idempotent commands that runReadOnly may replay within
	// its bounded retry budget.
	ModeRead = "read"
	// ModeSingle marks single-shot commands: every write, and any command
	// whose replay could duplicate irreversible remote side effects.
	ModeSingle = "single-shot"
)

// Stderr source integrity labels reported by Diagnostic.StderrState.
const (
	// SourceComplete: the capture is bounded and intact — for a killed
	// process only a line-terminated capture proves the final record was
	// fully written; Stderr() hands the intact pre-redaction source to the
	// consumer.
	SourceComplete = "stderr-complete"
	// SourceTruncated: the capture was cut short (oversized output, or an
	// in-flight capture without its terminating newline); no source is
	// handed off.
	SourceTruncated = "stderr-truncated"
	// SourceMutated: proxy credential redaction already altered the capture,
	// so the intact pre-redaction source no longer exists.
	SourceMutated = "stderr-mutated"
	// SourceUnavailable: no stderr was captured at all.
	SourceUnavailable = "stderr-unavailable"
)

// stderrSourceLimit bounds the raw pre-redaction stderr handed to egress
// consumers via Diagnostic.Stderr. Larger captures keep their redacted
// Error() summary but are marked SourceTruncated and never handed off.
const stderrSourceLimit = 8 * 1024

const (
	redacted = "[REDACTED]"
)

// The CLI credential classes (issue #224): every credential RedactDiagnostic
// removes from gh stderr. They live here because they are shared verbatim
// with the outbound privacy envelope (internal/audit), which unions the same
// byte ranges into its own sweep on ITS normalized original before mutation,
// folding or truncation — see CredentialSpans. Every span covers ONLY the
// sensitive value: safe keys, auth schemes and URL schemes stay outside the
// spans as ordinary text, so no replacement can ever re-insert a prefix over
// another detector's match.
var (
	// credentialSeparator matches the whitespace class the outbound envelope
	// folds, so separators hidden behind control-space folds still read.
	credentialSeparator = `[\s\v\p{Z}\x{0085}]*`
	// credentialValueSpacing is the spacing that may follow an auth-scheme
	// word before its value, including Unicode spaces.
	credentialValueSpacing = `[\s\v\p{Z}\x{0085}]+`
	// A quoted credential may contain spaces or escaped delimiters. If its
	// closing quote is missing, the value extends to the end of the capture.
	credentialQuotedValue     = `"(?:[^"\\]|\\[\s\S])*(?:"|\\?\z)|'(?:[^'\\]|\\[\s\S])*(?:'|\\?\z)|` + "`[^`]*(?:`|$)"
	credentialKeyQuote        = "[\"'`]?"
	credentialValue           = `(?:` + credentialQuotedValue + `|\[REDACTED\]|[A-Za-z0-9._~+/=-]+)`
	credentialAssignmentValue = `(?:` + credentialQuotedValue + `|\[REDACTED\]|[A-Za-z0-9._~+/:=%@-]+)`

	// gh OAuth tokens (ghp_/gho_/ghu_/ghs_/ghr_ prefixes) and fine-grained
	// PATs, including suffixes that contain underscores. The whole token is
	// the secret.
	ghTokenPattern = regexp.MustCompile(`(?:gh[pousr]|github_pat)_[A-Za-z0-9_]+`)
	// Authorization material: a bare auth-scheme word or an Authorization
	// (any casing/quoting) assignment, with an optional inner scheme word.
	credentialAuthHeader = regexp.MustCompile(`(?im)\b(?:bearer` + credentialValueSpacing + `|authorization` + credentialKeyQuote + credentialSeparator + `[:=]` + credentialSeparator + `(?:(?:bearer|basic|token)` + credentialValueSpacing + `)?)(` + credentialAssignmentValue + `)`)
	// Qualified/bare token assignments (api_token=, "SERVICE_TOKEN":, …).
	credentialTokenAssign = regexp.MustCompile(`(?im)\b(?:[a-z][a-z0-9_-]*[_-])?token` + credentialKeyQuote + credentialSeparator + `[:=]` + credentialSeparator + `(` + credentialAssignmentValue + `)`)
	// The "token <value>" scheme form; bare single words are screened
	// against the diagnosis whitelist at span time.
	credentialTokenScheme = regexp.MustCompile(`(?im)\btoken` + credentialValueSpacing + `(` + credentialValue + `)`)
	// URL userinfo for the CLI/proxy scheme families.
	credentialURLUserinfo = regexp.MustCompile(`(?i)\b(?:https?|socks5h?)://([^/\s?#"<>]+)@`)
)

// CredentialSpan is one credential-class match on the exact text passed to
// CredentialSpans: the absolute byte range [Start,End) of the SENSITIVE
// VALUE only — safe keys, schemes and surrounding prose are never part of a
// span, and every consumer substitutes the same fixed placeholder, so no
// safe prefix can be re-inserted over another detector's match.
type CredentialSpan struct {
	Start, End int
}

// CredentialSpans returns every CLI credential-class value on text —
// Authorization variants, complete quoted and qualified token assignments
// (multiword and escaped content included), token schemes, GitHub token
// prefixes and URL userinfo — as byte ranges on the ORIGINAL input.
// Consumers that must judge or render the same text through another pipeline
// (the audit privacy envelope's single-sweep edit set) use these ranges
// instead of re-deriving their own credential classes, so exactly one
// credential vocabulary exists. Overlapping ranges are the caller's to
// union.
func CredentialSpans(text string) []CredentialSpan {
	var spans []CredentialSpan
	add := func(start, end int) {
		if start < 0 || end > len(text) || start >= end {
			return
		}
		spans = append(spans, CredentialSpan{start, end})
	}
	// valueSpan returns the span of one credential VALUE match: the quote
	// delimiters of a quoted form are syntax, not secret, and stay outside
	// the span so the rendered evidence keeps them readable.
	valueSpan := func(start, end int) (int, int) {
		if end > start {
			if q := text[start]; q == '"' || q == '\'' || q == '`' {
				if text[end-1] == q {
					return start + 1, end - 1
				}
			}
		}
		return start, end
	}
	for _, loc := range credentialURLUserinfo.FindAllStringSubmatchIndex(text, -1) {
		add(loc[2], loc[3])
	}
	for _, loc := range credentialAuthHeader.FindAllStringSubmatchIndex(text, -1) {
		s, e := valueSpan(loc[2], loc[3])
		add(s, e)
	}
	for _, loc := range credentialTokenAssign.FindAllStringSubmatchIndex(text, -1) {
		s, e := valueSpan(loc[2], loc[3])
		add(s, e)
	}
	for _, loc := range credentialTokenScheme.FindAllStringSubmatchIndex(text, -1) {
		value := text[loc[2]:loc[3]]
		// Quoted values always redact, consumed whole (delimiters stay
		// outside the span). A bare single word following "token" can be
		// part of the diagnosis or instructions; only words outside the
		// whitelist are credentials, and a trailing sentence period is not
		// part of the secret — it stays readable.
		if strings.ContainsAny(value, "\"'`") {
			s, e := valueSpan(loc[2], loc[3])
			add(s, e)
			continue
		}
		trimmed := strings.TrimRight(value, ".")
		if schemeWordIsDiagnosis(strings.ToLower(trimmed)) {
			continue
		}
		add(loc[2], loc[2]+len(trimmed))
	}
	for _, loc := range ghTokenPattern.FindAllStringIndex(text, -1) {
		add(loc[0], loc[1])
	}
	return spans
}

// schemeWordIsDiagnosis reports whether a bare word after "token" is
// diagnosis prose rather than a credential.
func schemeWordIsDiagnosis(word string) bool {
	switch word {
	case "", "-", "=", "and", "before", "can", "cannot", "could", "expired", "expires",
		"for", "from", "has", "if", "in", "invalid", "is", "missing", "must", "not", "or",
		"rejected", "required", "revoked", "should", "to", "was", "when", "will", "with":
		return true
	}
	return false
}

// ApplyCredentialSpans substitutes every span with the fixed placeholder in
// one left-to-right union sweep: overlapping ranges collapse, and the text
// outside the spans — keys, schemes, prose — is preserved verbatim.
func ApplyCredentialSpans(text string, spans []CredentialSpan) string {
	if len(spans) == 0 {
		return text
	}
	sorted := make([]CredentialSpan, len(spans))
	copy(sorted, spans)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Start != sorted[j].Start {
			return sorted[i].Start < sorted[j].Start
		}
		return sorted[i].End > sorted[j].End
	})
	var b strings.Builder
	cursor := 0
	cur := sorted[0]
	emit := func(span CredentialSpan) {
		b.WriteString(text[cursor:span.Start])
		b.WriteString(redacted)
		cursor = span.End
	}
	for _, next := range sorted[1:] {
		if next.Start < cur.End {
			if next.End > cur.End {
				cur.End = next.End
			}
			continue
		}
		emit(cur)
		cur = next
	}
	emit(cur)
	b.WriteString(text[cursor:])
	return b.String()
}

// Diagnostic is the typed, egress-safe view of one gh invocation failure or
// cancellation. Both concrete failure kinds of the package implement it, so
// consumers can errors.As it out of any returned error chain.
type Diagnostic interface {
	error
	// Mode reports the invocation mode (ModeRead or ModeSingle).
	Mode() string
	// Attempt reports the 1-based invocation attempt the failure belongs to.
	Attempt() int
	// ExitCode reports the gh process exit status; exited is false when the
	// process did not exit on its own (spawn failure or cancellation kill).
	ExitCode() (code int, exited bool)
	// Cancelled reports the governing context cause (context.Canceled or
	// context.DeadlineExceeded); nil when the process itself failed.
	Cancelled() error
	// StderrState labels the integrity of the captured stderr source.
	StderrState() string
	// Stderr hands off the bounded, COMPLETE, pre-redaction stderr source.
	// complete is true only for SourceComplete captures; the consumer owns
	// central bounded redaction from there. The source never appears in
	// Error(), ordinary formatting or persistence.
	Stderr() (source string, complete bool)
	// PersistLabel returns the deterministic fixed-vocabulary classification
	// of the failure — the single persistence contract. It contains no
	// dynamic stderr material and needs no further redaction.
	PersistLabel() string
}

// cliFailure reports a gh invocation aborted by its context (F18): while the
// process ran, or while a read-only backoff was waiting between attempts. It
// keeps the context identity (Unwrap), the last known exit status, and the
// latest bounded redacted stderr as local detail.
type cliFailure struct {
	mode    string
	attempt int
	cancel  error // context.Canceled or context.DeadlineExceeded
	exit    int   // last attempt's exit status when exited
	exited  bool
	state   string // capture integrity (Source* constants)
	source  string // raw bounded stderr; nonempty only when state == SourceComplete
	summary string // bounded redacted stderr of the last attempt or capture
}

func (e *cliFailure) Error() string {
	text := fmt.Sprintf("gh %s attempt %d interrupted: %v", e.mode, e.attempt, e.cancel)
	if e.exited {
		text += fmt.Sprintf(" (last attempt exited with status %d", e.exit)
		if e.summary != "" {
			text += ": " + e.summary
		}
		text += ")"
	} else if e.summary != "" {
		text += " (captured stderr: " + e.summary + ")"
	}
	return text
}

// Unwrap preserves the context identity for errors.Is.
func (e *cliFailure) Unwrap() error { return e.cancel }

// Format pins every verb to the bounded redacted Error text so the raw
// stderr source can never ride ordinary formatting or persistence.
func (e *cliFailure) Format(s fmt.State, verb rune) {
	fmt.Fprintf(s, fmt.FormatString(s, verb), e.Error())
}

func (e *cliFailure) Mode() string          { return e.mode }
func (e *cliFailure) Attempt() int          { return e.attempt }
func (e *cliFailure) StderrState() string   { return e.state }
func (e *cliFailure) ExitCode() (int, bool) { return e.exit, e.exited }
func (e *cliFailure) Cancelled() error      { return e.cancel }

func (e *cliFailure) Stderr() (string, bool) {
	if e.state == SourceComplete {
		return e.source, true
	}
	return "", false
}

func (e *cliFailure) PersistLabel() string {
	exit := "none"
	if e.exited {
		exit = strconv.Itoa(e.exit)
	}
	return fmt.Sprintf("gh mode=%s attempt=%d cancel=%s exit=%s stderr=%s",
		e.mode, e.attempt, cancelKind(e.cancel), exit, stderrToken(e.state))
}

// readAbortFailure composes the typed abort for a read-only loop
// cancellation: the context identity rides Unwrap and the latest failed
// attempt rides as evidence (exit status, redacted bounded stderr, intact
// source when captured). fallbackDetail fills the summary only when no
// attempt evidence exists (e.g. a spawn failure before the first gh run).
func readAbortFailure(attempt int, cancel error, last *commandError, fallbackDetail string) *cliFailure {
	abort := &cliFailure{
		mode: ModeRead, attempt: attempt, cancel: cancel,
		state: SourceUnavailable, summary: fallbackDetail,
	}
	if last != nil {
		abort.attempt = last.attempt
		abort.exit, abort.exited = last.code, true
		abort.state, abort.source, abort.summary = last.state, last.source, last.detail
	}
	return abort
}

// cancelKind folds a context cause into the fixed persistence vocabulary.
func cancelKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "unknown"
	}
}

// Diagnostic implementation for exit failures. commandError stays the
// upstream type; its local Error() formatting is unchanged.

func (e *commandError) Mode() string          { return e.mode }
func (e *commandError) Attempt() int          { return e.attempt }
func (e *commandError) StderrState() string   { return e.state }
func (e *commandError) ExitCode() (int, bool) { return e.code, true }
func (e *commandError) Cancelled() error      { return nil }

func (e *commandError) Stderr() (string, bool) {
	if e.state == SourceComplete {
		return e.source, true
	}
	return "", false
}

func (e *commandError) PersistLabel() string {
	class := "permanent"
	if e.retryable() {
		class = "transient"
	}
	return fmt.Sprintf("gh mode=%s attempt=%d exit=%d stderr=%s class=%s",
		e.mode, e.attempt, e.code, stderrToken(e.state), class)
}

// stderrToken folds a source integrity label into the compact fixed
// vocabulary used by PersistLabel.
func stderrToken(state string) string {
	switch state {
	case SourceComplete:
		return "complete"
	case SourceTruncated:
		return "truncated"
	case SourceMutated:
		return "mutated"
	default:
		return "unavailable"
	}
}

// Format pins every verb to the bounded redacted Error text; see cliFailure.
func (e *commandError) Format(s fmt.State, verb rune) {
	fmt.Fprintf(s, fmt.FormatString(s, verb), e.Error())
}

var (
	_ Diagnostic    = (*commandError)(nil)
	_ Diagnostic    = (*cliFailure)(nil)
	_ fmt.Formatter = (*commandError)(nil)
	_ fmt.Formatter = (*cliFailure)(nil)
)

// sourceIntegrity classifies a finished invocation's raw stderr capture and
// returns the hand-off source when it is bounded AND intact. Proxy credential
// redaction counts as mutation: the intact pre-redaction source no longer
// exists and must not be approximated.
func (c *Client) sourceIntegrity(raw string) (state, source string) {
	if strings.TrimSpace(raw) == "" {
		return SourceUnavailable, ""
	}
	if c.Proxy.RedactURLCredentials(raw) != raw {
		return SourceMutated, ""
	}
	if len(raw) > stderrSourceLimit {
		return SourceTruncated, ""
	}
	return SourceComplete, raw
}

// partialCaptureIntegrity classifies an in-flight capture. A killed process
// cannot prove it finished writing: gh composes diagnostics line by line, so
// only a bounded, line-terminated capture may hand off as a complete record.
// Unterminated, oversized or already proxy-redacted captures stay
// metadata-only. Only sourceIntegrity may award SourceComplete to a finished
// invocation.
func (c *Client) partialCaptureIntegrity(raw string) (state, source string) {
	if strings.TrimSpace(raw) == "" {
		return SourceUnavailable, ""
	}
	if c.Proxy.RedactURLCredentials(raw) != raw {
		return SourceMutated, ""
	}
	if len(raw) > stderrSourceLimit || !strings.HasSuffix(raw, "\n") {
		return SourceTruncated, ""
	}
	return SourceComplete, raw
}
