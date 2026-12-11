package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// Typed CLI failure diagnostics — the source-diagnostic link of the #224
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
//     The outbound privacy envelope judges the intact original.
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
	// SourceComplete: stderr reached EOF within the evidence size limit.
	// Interrupted processes also need a terminating newline.
	SourceComplete = "stderr-complete"
	// SourceTruncated: stderr exceeded the limit, the pipe was forcibly
	// closed, or an interrupted process left an unterminated line.
	SourceTruncated = "stderr-truncated"
	// SourceUnavailable: no stderr was captured at all.
	SourceUnavailable = "stderr-unavailable"
)

// stderrSourceLimit bounds the raw pre-redaction stderr handed to egress
// consumers via Diagnostic.Stderr. Larger captures keep their redacted
// Error() summary but are marked SourceTruncated and never handed off.
const stderrSourceLimit = 8 * 1024

// ProcessCapture retains bounded, intact stderr for the privacy envelope.
type ProcessCapture struct {
	state  string // Source* integrity label
	source string // intact pre-redaction stderr; nonempty only when complete
}

// Format pins every verb to fixed safe metadata so the intact source can
// never ride ordinary or recursive formatting.
func (c ProcessCapture) Format(s fmt.State, verb rune) {
	fmt.Fprintf(s, fmt.FormatString(s, verb), "stderr "+stderrToken(c.state))
}

// StderrCapture detects whether exec drained stderr to EOF. exec.Wait can
// return ExitError even when WaitDelay forcibly closes the pipe.
type StderrCapture struct {
	buffer  bytes.Buffer
	drained bool
}

func (c *StderrCapture) Write(p []byte) (int, error) { return c.buffer.Write(p) }

// ReadFrom records whether copying finished at EOF.
func (c *StderrCapture) ReadFrom(r io.Reader) (int64, error) {
	n, err := c.buffer.ReadFrom(r)
	c.drained = err == nil
	return n, err
}

// Output returns the recorded bytes for local redaction and classification.
func (c *StderrCapture) Output() string { return c.buffer.String() }

// Format pins every verb to fixed safe metadata so the collected bytes can
// never ride ordinary or recursive formatting.
func (c StderrCapture) Format(s fmt.State, verb rune) {
	fmt.Fprintf(s, fmt.FormatString(s, verb), "stderr capture")
}

// Capture checks EOF, size and line termination before retaining evidence.
func (c *StderrCapture) Capture(interrupted bool) ProcessCapture {
	raw := c.Output()
	switch {
	case strings.TrimSpace(raw) == "":
		return ProcessCapture{state: SourceUnavailable}
	case !c.drained || len(raw) > stderrSourceLimit || (interrupted && !strings.HasSuffix(raw, "\n")):
		return ProcessCapture{state: SourceTruncated}
	default:
		return ProcessCapture{state: SourceComplete, source: raw}
	}
}

// State reports the capture's integrity label (Source* constants).
func (c ProcessCapture) State() string { return c.state }

// Source hands off the bounded, intact, pre-redaction stderr; complete is
// true only for SourceComplete captures.
func (c ProcessCapture) Source() (source string, complete bool) {
	if c.state == SourceComplete {
		return c.source, true
	}
	return "", false
}

// Token folds the capture's integrity label into the compact fixed
// vocabulary used by PersistLabel.
func (c ProcessCapture) Token() string { return stderrToken(c.state) }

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
	// credentialKeyQuote wraps a quoted key ("authorization":, 'MY_TOKEN':).
	credentialKeyQuote = `["'` + "`" + `]?`
	// credentialPlainValue anchors one opaque unquoted value at the value
	// boundary: its first rune is an ordinary opaque byte — not whitespace,
	// a quote that could open a quoted form, or list/bracket punctuation.
	// The rest of the value is walked by scanPlainCredential: interior
	// OPENING punctuation belongs to the value (`prefix(opaqueParenTail)`,
	// `a[b`), a recognized bracket pair is consumed balanced through its
	// closing delimiter (as the pre-reset audit grammar did), and
	// whitespace, quotes, list punctuation or an unbalanced closing
	// delimiter end it. Non-ASCII text (秘密値) belongs to the value.
	credentialPlainValue = regexp.MustCompile(`\A[^\s\v\p{Z}\x{0085}"'` + "`" + `,;()\[\]{}<>]`)

	// Key candidates (issue #224): key discovery is separate from value
	// parsing. Each pattern matches ONLY the credential key plus its
	// separator; parseCredentialValue then reads the value at the candidate
	// boundary. A candidate whose value slot holds the next key — an empty
	// chained field, inline adjacent or across a line break — yields no
	// span, so rejecting it cannot skip the match that owns the real value.
	// Assignments allow a qualified prefix ending in _ or -, for example
	// ACCESS_TOKEN, SERVICE_API_KEY and "prod-api-key".
	credentialAssignmentKey  = `(?:[a-z0-9_-]*[_-])?(?:token|api[_-]?key)`
	credentialKeyName        = credentialAssignmentKey + `|` + privateKeyName
	credentialPrivateKey     = regexp.MustCompile(`(?i)\b` + privateKeyName + credentialKeyQuote + credentialSeparator + `[:=]`)
	credentialAuthHeaderKey  = regexp.MustCompile(`(?im)\b(?:bearer` + credentialValueSpacing + `|authorization` + credentialKeyQuote + credentialSeparator + `[:=])`)
	credentialAssignKey      = regexp.MustCompile(`(?im)\b` + credentialAssignmentKey + credentialKeyQuote + credentialSeparator + `[:=]`)
	credentialTokenSchemeKey = regexp.MustCompile(`(?im)\btoken` + credentialValueSpacing)
	// The egress-only standalone Basic scheme (audit-only coverage; see
	// BasicCredentialSpans).
	credentialBasicSchemeKey = regexp.MustCompile(`(?im)\bbasic` + credentialValueSpacing)
	// credentialInnerScheme consumes the auth-scheme words an Authorization
	// value may be introduced with; the chain repeats so empty schemes stay
	// out of the value slot.
	credentialInnerScheme = regexp.MustCompile(`(?i)\A(?:(?:bearer|basic|token)` + credentialValueSpacing + `)+`)
	// credentialNextKey recognizes the next UNQUOTED credential key sitting
	// directly in a candidate's value slot (any casing, qualified or bare);
	// quoted keys chain through parseCredentialValue's quoted branch.
	credentialNextKey = regexp.MustCompile(`(?i)\A["'` + "`" + `]?` + credentialSeparator + `(?:(?:bearer|token)` + credentialValueSpacing + `|(?:` + credentialKeyName + `)` + credentialKeyQuote + credentialSeparator + `[:=]|authorization` + credentialKeyQuote + credentialSeparator + `[:=])`)
	// A quoted form closing straight into an assignment separator chains
	// only when its content is itself a credential key ("token":, "api_token":,
	// "api_key":).
	quotedCredentialKeyShape = regexp.MustCompile(`(?i)\A(?:` + credentialKeyName + `|authorization)\z`)

	// gh OAuth tokens (ghp_/gho_/ghu_/ghs_/ghr_ prefixes) and fine-grained
	// PATs, including suffixes that contain underscores. The whole token is
	// the secret.
	ghTokenPattern = regexp.MustCompile(`(?:gh[pousr]|github_pat)_[A-Za-z0-9_]+`)
	// URL userinfo for the CLI/proxy scheme families.
	credentialURLUserinfo = regexp.MustCompile(`(?i)\b(?:https?|socks5h?)://([^/\s?#"<>]+)@`)
)

// Credential value families: how the text at a key candidate's boundary
// becomes the sensitive span.
const (
	authHeaderValue           = iota // Authorization: [Bearer/Basic/Token] <value>
	credentialAssignmentValue        // …TOKEN[:=] <value>
	privateKeyValue                  // …PRIVATE_KEY[:=] <value>
	tokenSchemeValue                 // token <value>; bare words are screened
	basicSchemeValue                 // Basic <value>; audit-only standalone form
)

// credentialKeyCandidates pairs each key pattern with its value family.
var credentialKeyCandidates = []struct {
	pattern *regexp.Regexp
	family  int
}{
	{credentialAuthHeaderKey, authHeaderValue},
	{credentialAssignKey, credentialAssignmentValue},
	{credentialPrivateKey, privateKeyValue},
	{credentialTokenSchemeKey, tokenSchemeValue},
}

// keyCandidate is one discovered credential key: its value starts at
// boundary.
type keyCandidate struct {
	boundary int
	family   int
}

// credentialKeysIn lists every auth/token key on text, merged in text order.
// At a shared start the longest key region wins, so "token = x" reads as the
// assignment rather than the scheme form.
func credentialKeysIn(text string) []keyCandidate {
	type located struct {
		start, boundary, family int
	}
	var all []located
	for _, c := range credentialKeyCandidates {
		for _, loc := range c.pattern.FindAllStringIndex(text, -1) {
			all = append(all, located{loc[0], loc[1], c.family})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].start != all[j].start {
			return all[i].start < all[j].start
		}
		if all[i].boundary != all[j].boundary {
			return all[i].boundary > all[j].boundary
		}
		return all[i].family < all[j].family
	})
	merged := make([]keyCandidate, 0, len(all))
	for i, c := range all {
		if i > 0 && all[i-1].start == c.start {
			continue // the same key discovered by several families
		}
		merged = append(merged, keyCandidate{boundary: c.boundary, family: c.family})
	}
	return merged
}

// isCredentialSpace mirrors the credentialSeparator class: the whitespace
// the outbound envelope folds, between a credential key and its value.
func isCredentialSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x85:
		return true
	}
	return unicode.Is(unicode.Z, r)
}

// separatorRun measures the whitespace run at the start of text.
func separatorRun(text string) int {
	for i, r := range text {
		if !isCredentialSpace(r) {
			return i
		}
	}
	return len(text)
}

// scanQuotedCredential measures one quoted credential form starting at the
// quote at. Escapes are honored for the straight quote forms; the backtick
// form is a plain scan, matching the grammar's quoted-value class.
func scanQuotedCredential(text string, at int, doubleSingleQuote bool) (close int, closed bool) {
	q := text[at]
	for i := at + 1; i < len(text); i++ {
		if q != '`' && text[i] == '\\' {
			i++ // the escape pair cannot hide the delimiter
			continue
		}
		if text[i] == q {
			if doubleSingleQuote && q == '\'' && i+1 < len(text) && text[i+1] == q {
				i++ // YAML single-quoted scalars escape a quote by doubling it.
				continue
			}
			return i, true
		}
	}
	return -1, false
}

// scanPlainCredential walks one opaque unquoted value from its anchored
// first rune: interior opening punctuation belongs to the value, and a
// bracket group reached inside it is consumed by the same balanced scanner
// the bracketed value form uses — through its matching close, masking to
// the end of the capture on mismatch or incomplete. Whitespace, quotes,
// list punctuation or an unbalanced closing delimiter end the value.
func scanPlainCredential(text string, at int) (end int) {
	i := at
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		c := text[i]
		switch {
		case c == '"' || c == '\'' || c == '`' || c == ',' || c == ';' || isCredentialSpace(r):
			return i
		case bracketCloser(c) != 0:
			// An attached bracket group is consumed by the balanced scanner;
			// a mismatched or incomplete group masks to the end.
			if close, closed := scanBracketedCredential(text, i); closed {
				i = close + 1
				continue
			}
			return len(text)
		case c == ')' || c == ']' || c == '}' || c == '>':
			return i // unbalanced closer: deliberate delimiter
		}
		i += size
	}
	return i
}

// bracketCloser reports the matching closer for an object-like value's
// opening bracket, 0 when the byte opens no bracketed form.
func bracketCloser(open byte) byte {
	switch open {
	case '<':
		return '>'
	case '[':
		return ']'
	case '{':
		return '}'
	case '(':
		return ')'
	}
	return 0
}

// scanBracketedCredential measures one bracketed object-like value starting
// at the opening bracket at. Recognized pairs nest, quoted values inside
// are skipped wholesale with the quoted scanner, and a mismatched closer or
// an incomplete capture fails closed. It returns the index of the closing
// bracket of the outermost form.
func scanBracketedCredential(text string, at int) (close int, closed bool) {
	var stack []byte
	for i := at; i < len(text); i++ {
		if q := text[i]; q == '"' || q == '\'' || q == '`' {
			end, ok := scanQuotedCredential(text, i, false)
			if !ok {
				return -1, false // unclosed quote: incomplete
			}
			i = end // the quoted value cannot close or open a bracket
			continue
		}
		if c := bracketCloser(text[i]); c != 0 {
			stack = append(stack, c)
			continue
		}
		if len(stack) > 0 && text[i] == stack[len(stack)-1] {
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return i, true
			}
			continue
		}
		if text[i] == ')' || text[i] == ']' || text[i] == '}' || text[i] == '>' {
			return -1, false // closer without its opener: mismatched
		}
	}
	return -1, false // the capture ends before the form closes
}

// CredentialSpan is one credential-class match on the exact text passed to
// CredentialSpans: the absolute byte range [Start,End) of the SENSITIVE
// VALUE only — safe keys, schemes and surrounding prose are never part of a
// span, and every consumer substitutes the same fixed placeholder, so no
// safe prefix can be re-inserted over another detector's match.
type CredentialSpan struct {
	Start, End int
}

// CredentialSpans returns sensitive byte ranges on the original source.
// Inert controls are treated both as part of an obscured credential and as
// separators from surrounding text. Both matching views retain line breaks.
// Standalone Basic is optional because common CLI prose uses "basic".
func CredentialSpans(text string, includeStandaloneBasic bool) []CredentialSpan {
	if !hasNonSpaceControl(text) {
		return credentialSpans(text, includeStandaloneBasic)
	}
	compact, separated, positions := credentialControlViews(text)
	spans := credentialSpans(compact, includeStandaloneBasic)
	for i, span := range spans {
		spans[i] = CredentialSpan{positions[span.Start], positions[span.End-1] + 1}
	}
	return append(spans, credentialSpans(separated, includeStandaloneBasic)...)
}

// hasNonSpaceControl reports whether detail carries a control rune that the
// stripped view would delete, i.e. one no whitespace class covers.
func hasNonSpaceControl(detail string) bool {
	for _, r := range detail {
		if (unicode.IsControl(r) && !unicode.IsSpace(r)) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

// credentialControlViews builds matching views that omit inert controls or
// replace them with equal-width spaces. positions maps compact byte offsets
// back to the raw source.
func credentialControlViews(detail string) (compact, separated string, positions []int) {
	var stripped strings.Builder
	spaced := []byte(detail)
	positions = make([]int, 0, len(detail))
	for i := 0; i < len(detail); {
		r, size := utf8.DecodeRuneInString(detail[i:])
		if (unicode.IsControl(r) && !unicode.IsSpace(r)) || unicode.Is(unicode.Cf, r) {
			for j := i; j < i+size; j++ {
				spaced[j] = ' '
			}
		} else {
			for j := i; j < i+size; j++ {
				positions = append(positions, j)
			}
			stripped.WriteString(detail[i : i+size])
		}
		i += size
	}
	return stripped.String(), string(spaced), positions
}

// credentialSpans matches one view. It discovers keys independently so an
// empty value cannot consume the next credential key.
func credentialSpans(text string, includeStandaloneBasic bool) []CredentialSpan {
	spans := privatePEMSpans(text)
	add := func(start, end int) {
		if start < 0 || end > len(text) || start >= end {
			return
		}
		spans = append(spans, CredentialSpan{start, end})
	}
	for _, loc := range credentialURLUserinfo.FindAllStringSubmatchIndex(text, -1) {
		add(loc[2], loc[3])
	}
	for _, loc := range ghTokenPattern.FindAllStringIndex(text, -1) {
		add(loc[0], loc[1])
	}
	for _, key := range credentialKeysIn(text) {
		if start, end, ok := parseCredentialValue(text, key.boundary, key.family); ok {
			add(start, end)
		}
	}
	if includeStandaloneBasic {
		for _, loc := range credentialBasicSchemeKey.FindAllStringIndex(text, -1) {
			if start, end, ok := parseCredentialValue(text, loc[1], basicSchemeValue); ok {
				add(start, end)
			}
		}
	}
	return spans
}

// parseCredentialValue reads one credential value at a key candidate's
// boundary. ok is false when the candidate's value is empty: the capture
// ends there, or the slot holds the NEXT credential key (quoted or not) —
// that key then matches on its own instead of being swallowed as the
// previous candidate's value.
func parseCredentialValue(text string, boundary, family int) (start, end int, ok bool) {
	at := boundary + separatorRun(text[boundary:])
	if family == authHeaderValue {
		// An Authorization value may be introduced by inner auth-scheme
		// words; chained empty schemes repeat before the real value.
		if loc := credentialInnerScheme.FindStringIndex(text[at:]); len(loc) == 2 {
			at += loc[1]
		}
	}
	if at >= len(text) {
		return 0, 0, false
	}
	if family == privateKeyValue && text[at] == '`' {
		start, end := privateKeyBacktickValue(text, at)
		return start, end, start < end
	}
	if q := text[at]; q == '"' || q == '\'' || q == '`' {
		// A quoted form: a value is consumed whole with its delimiters kept
		// readable; an unclosed quote fails closed — the value extends to
		// the end of the capture, opening delimiter included. When the form
		// closes straight into an assignment separator and its content is
		// itself a credential key ("token":), it is that next key, not a
		// value, and it matches on its own.
		close, closed := scanQuotedCredential(text, at, family == privateKeyValue)
		if !closed {
			return at, len(text), true
		}
		after := close + 1 + separatorRun(text[close+1:])
		if after < len(text) && (text[after] == ':' || text[after] == '=') &&
			quotedCredentialKeyShape.MatchString(text[at+1:close]) {
			return 0, 0, false
		}
		if family == privateKeyValue && privateKeyQuotedSuffix(text[close+1:]) {
			return at, len(text), true
		}
		return at + 1, close, true
	}
	if family == privateKeyValue && strings.HasPrefix(text[at:], "-----") {
		if loc := privatePEMMarker.FindStringSubmatchIndex(text[at:]); loc != nil &&
			loc[0] == 0 && strings.EqualFold(text[at+loc[2]:at+loc[3]], "BEGIN") {
			return 0, 0, false // the PEM span owns this value
		}
	}
	if family == privateKeyValue && strings.HasPrefix(text[at:], "<<") {
		return at, len(text), true
	}
	if family == authHeaderValue || family == credentialAssignmentValue || family == privateKeyValue {
		if bracketCloser(text[at]) != 0 {
			// An explicit assignment may carry a bracketed object-like value
			// (<…>, […], {…}, (…)); it must not fall through unmasked.
			// Recognized pairs nest, quoted values inside are skipped
			// wholesale, and a mismatched closer or an incomplete capture
			// fails closed — the value extends to the end of the capture,
			// opening delimiter included.
			if end, closed := scanBracketedCredential(text, at); closed {
				return at, end + 1, true
			}
			return at, len(text), true
		}
	}
	if credentialNextKey.MatchString(text[at:]) {
		return 0, 0, false
	}
	if family == privateKeyValue && strings.HasPrefix(text[at:], ">") {
		return at, len(text), true
	}
	if len(credentialPlainValue.FindStringIndex(text[at:])) != 2 {
		return 0, 0, false
	}
	_, headSize := utf8.DecodeRuneInString(text[at:])
	end = scanPlainCredential(text, at+headSize)
	if family == privateKeyValue && ambiguousPrivateKeyValue(text, boundary, at, end) {
		return at, len(text), true
	}
	if family == tokenSchemeValue {
		// A bare single word following "token" can be part of the diagnosis
		// or instructions: trailing sentence punctuation is stripped solely
		// to check the ordinary-prose allowlist. When masking a real token,
		// only a trailing sentence period stays readable — !, ? and : are
		// part of the value span.
		if schemeWordIsDiagnosis(strings.ToLower(strings.TrimRight(text[at:end], ".!?:"))) {
			return 0, 0, false
		}
		trimmed := strings.TrimRight(text[at:end], ".")
		return at, at + len(trimmed), true
	}
	return at, end, true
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
	// StderrState labels the integrity of the captured stderr source; the
	// labels are the Source* constants and only a SourceComplete capture
	// hands its intact source through Stderr.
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
	mode        string
	attempt     int
	cancel      error // context.Canceled or context.DeadlineExceeded
	exit        int   // last attempt's exit status when exited
	exited      bool
	capture     ProcessCapture // intact bounded-complete stderr capture
	summary     string         // bounded redacted stderr of the attributed attempt
	priorDetail string         // bounded redacted summary of an earlier attempt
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
	} else if e.priorDetail != "" {
		text += " (previous attempt stderr: " + e.priorDetail + ")"
	}
	return text
}

// Unwrap preserves the context identity for errors.Is.
func (e *cliFailure) Unwrap() error { return e.cancel }

// Format pins every verb to the bounded redacted Error text so the raw
// stderr source can never ride ordinary formatting, persistence, or a
// dereferenced value: the value receiver keeps the method reachable through
// both the pointer and the value.
func (e cliFailure) Format(s fmt.State, verb rune) {
	fmt.Fprintf(s, fmt.FormatString(s, verb), e.Error())
}

func (e *cliFailure) Mode() string          { return e.mode }
func (e *cliFailure) Attempt() int          { return e.attempt }
func (e *cliFailure) StderrState() string   { return e.capture.State() }
func (e *cliFailure) ExitCode() (int, bool) { return e.exit, e.exited }
func (e *cliFailure) Cancelled() error      { return e.cancel }

func (e *cliFailure) Stderr() (string, bool) {
	return e.capture.Source()
}

// FailureClass reports the waitable class when this invocation's deadline
// ended the call: a remote call that ran out of time resolves by waiting.
// A cancellation is a decision, not evidence of an external failure, so it
// reports no evidence.
func (e *cliFailure) FailureClass() (gitexec.FailureClass, bool) {
	if errors.Is(e.cancel, context.DeadlineExceeded) {
		return gitexec.FailureWaitable, true
	}
	return gitexec.FailureDeterministic, false
}

func (e *cliFailure) PersistLabel() string {
	exit := "none"
	if e.exited {
		exit = strconv.Itoa(e.exit)
	}
	return fmt.Sprintf("gh mode=%s attempt=%d cancel=%s exit=%s stderr=%s",
		e.mode, e.attempt, cancelKind(e.cancel), exit, stderrToken(e.capture.State()))
}

// readAbortFailure composes the typed abort for a read-only loop
// cancellation: the context identity rides Unwrap and the latest failed
// attempt rides as evidence (exit status, redacted bounded stderr, intact
// source when captured). fallbackDetail fills the summary only when no
// attempt evidence exists (e.g. a spawn failure before the first gh run).
func readAbortFailure(attempt int, cancel error, last *commandError, fallbackDetail string) *cliFailure {
	abort := &cliFailure{
		mode: ModeRead, attempt: attempt, cancel: cancel,
		capture: ProcessCapture{state: SourceUnavailable}, summary: fallbackDetail,
	}
	if last != nil {
		abort.attempt = last.attempt
		abort.exit, abort.exited = last.code, true
		abort.capture, abort.summary = last.capture, last.detail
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
func (e *commandError) StderrState() string   { return e.capture.State() }
func (e *commandError) ExitCode() (int, bool) { return e.code, true }
func (e *commandError) Cancelled() error      { return nil }

func (e *commandError) Stderr() (string, bool) {
	return e.capture.Source()
}

// FailureClass reads the class of the complete captured stderr, the same
// evidence the egress hand-off judges. An incomplete capture proves nothing,
// so it reports no evidence instead of guessing from a truncated record.
func (e *commandError) FailureClass() (gitexec.FailureClass, bool) {
	source, complete := e.Stderr()
	if !complete {
		return gitexec.FailureDeterministic, false
	}
	return gitexec.ClassifyCLIEvidence(source), true
}

func (e *commandError) PersistLabel() string {
	class := "permanent"
	if e.retryable() {
		class = "transient"
	}
	return fmt.Sprintf("gh mode=%s attempt=%d exit=%d stderr=%s class=%s",
		e.mode, e.attempt, e.code, stderrToken(e.capture.State()), class)
}

// stderrToken folds a source integrity label into the compact fixed
// vocabulary used by PersistLabel.
func stderrToken(state string) string {
	switch state {
	case SourceComplete:
		return "complete"
	case SourceTruncated:
		return "truncated"
	default:
		return "unavailable"
	}
}

// Format pins every verb to the bounded redacted Error text; see cliFailure
// for why the receiver is a value.
func (e commandError) Format(s fmt.State, verb rune) {
	fmt.Fprintf(s, fmt.FormatString(s, verb), e.Error())
}

var (
	_ Diagnostic         = (*commandError)(nil)
	_ Diagnostic         = (*cliFailure)(nil)
	_ fmt.Formatter      = (*commandError)(nil)
	_ fmt.Formatter      = (*cliFailure)(nil)
	_ gitexec.Classified = (*commandError)(nil)
	_ gitexec.Classified = (*cliFailure)(nil)
)
