// Package audit is the daemon's single outbound privacy policy: one
// conservative guard on every outbound rendering surface — review/merged/
// reconcile milestone comments, HITL prompts and failure warnings. The
// Feishu/HITL channel is private, GitHub is public.
//
// The policy is stateless and deliberately small. The zero-value Privacy is
// always ready: there is no per-task envelope, no private-context read, and
// no history that can fail closed. Quoted human text renders like any other
// field; only unprovable shapes and unverifiable provenance stay withheld.
// It offers two verbs:
//
//   - Privacy.Text judges one model/user free-form field and returns Safe
//     text.
//   - Privacy.Diagnostic renders one error as a bounded safe cause, using
//     the typed github.Diagnostic contract.
//
// Policy shape (deliberately no generic redaction framework):
//
//   - Credential/path shapes are redacted surgically: every detector runs on
//     the SAME normalized original, match coordinates are unioned on overlap,
//     and ONE substitution sweep applies them — never sequential rewriting,
//     which could let one detector's replacement mask another's match. A
//     credential key introducing a YAML block scalar consumes the whole
//     value range — header through the last provable body line — because the
//     scalar assignment detectors would otherwise see only the header
//     marker. A field the sweep cannot prove safe (ambiguous quoted secret,
//     unprovable block boundary, span budget exceeded) is withheld wholesale
//     instead.
//   - Useful ordinary diagnostics survive: repo-relative file references,
//     Unicode text, quoted JSON, kept credential keys and auth schemes.
//   - Typed context reasons (context.Canceled / DeadlineExceeded, fresh or
//     recognizable in a legacy string) are always safe to state, including
//     across daemon shutdown/cancellation.
//   - Any other error is a legacy persisted string that may be
//     pre-redacted or truncated: free-form detail is withheld and only the
//     identifiable HTTP status / exit status survives, so rendering stays
//     useful without trusting unverifiable content.
package audit

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
)

// Bounds. Render caps govern one field.
const (
	// maxFieldRunes bounds one rendered free-form field (post-redaction, so
	// truncation can never cut a credential in half).
	maxFieldRunes = 4000
	// maxCauseRunes bounds one rendered diagnostic cause.
	maxCauseRunes = 240
	// maxSweepSpans bounds one field's collected shape matches; past it the
	// sweep cannot prove coverage and the field is withheld wholesale.
	maxSweepSpans = 200
)

// Withheld labels and their persisted classifications. Safe.Reason returns
// one of these fixed reasons; downstream persistence (attention strings,
// failure journals) may store the reason verbatim — the vocabulary is part
// of the API surface even though the constants stay unexported. Reasons
// stored by the removed transcript envelope ("private-transcript",
// "history-unreadable", "history-over-cap", "transcript-oversized") remain
// in existing persisted rows as legacy data and keep their stored treatment.
const (
	reasonBudget    = "redaction-budget" // shape sweep exceeded its span budget
	reasonAmbiguous = "ambiguous-secret" // sensitive key introducing a quoted value survived
	reasonPersisted = "persisted-cause"  // legacy stored failure string withheld
)

// Withheld labels: fixed safe text standing in for withheld dynamic fields.
const (
	labelBudget    = "[withheld: text could not be proven safe]"
	labelPersisted = "[withheld: stored failure detail]"
)

// FreshCause carries one daemon-generated pause fact (startup recovery,
// process liveness) with explicit fresh provenance. Only code that itself
// assembles the fact from sanitized local inputs may construct it: the
// detail is judged through the same outbound field policy as any free-form
// field — credential and path shapes redact in one sweep, and the folded
// text is bounded — but unlike a bare legacy error string it is never
// treated as an unverifiable persisted failure whose free-form detail must
// be withheld wholesale.
type FreshCause struct{ Detail string }

func (c FreshCause) Error() string { return c.Detail }

// Safe is a rendered-once outbound string. The zero value renders empty.
// Text is terminal: it is already withheld or redacted, so callers embed it
// verbatim; String is the plain form, Markdown the comment-body form.
type Safe struct {
	text   string
	reason string // fixed classification when dynamic content was withheld
}

// String returns the plain safe text.
func (s Safe) String() string { return s.text }

// Markdown renders the safe text for a GitHub-flavored comment body: HTML
// delimiters are escaped so model text renders as plain text, @ mentions are
// rewritten to an inert entity so a crafted finding cannot page unrelated
// users, and long backtick runs cannot open a code fence that would swallow
// the rest of the comment.
func (s Safe) Markdown() string { return escapeMarkdown(s.text) }

// Reason returns the fixed classification for withheld content, "" when the
// field rendered normally. Persistence surfaces (attention strings, failure
// journals) store this instead of the withheld text so records stay useful
// without carrying raw private data.
func (s Safe) Reason() string { return s.reason }

// Privacy is the stateless outbound judge. The zero value is always ready
// and safe to use; build one per rendering pass or share one package-wide.
type Privacy struct{}

// Text judges one model/user free-form field (review reports, findings,
// prompts, human-visible warnings) and returns the safe rendering.
func (Privacy) Text(raw string) Safe {
	text, reason := evaluate(raw, normalizeField(raw))
	if reason != "" {
		return Safe{text, reason}
	}
	return Safe{bound(text, maxFieldRunes), ""}
}

// Diagnostic renders one error as a bounded safe cause.
//
//   - github.Diagnostic with a COMPLETE captured stderr: the intact raw
//     source is safe to evaluate, so it is folded to one line and judged
//     through the same field policy — the union credential sweep redacts
//     every shared credential class, including the configured proxy URL
//     grammar — and the fixed PersistLabel metadata prefixes it. When the
//     sweep cannot prove the field safe, a separately framed status can
//     survive.
//   - github.Diagnostic with an incomplete capture (truncated or
//     unavailable): the raw source is never evaluated; the fixed-vocabulary
//     PersistLabel (mode, attempt, exit, cancel kind, stderr integrity,
//     class) is the whole cause.
//   - Typed context reasons (context.Canceled / DeadlineExceeded, fresh or
//     recognizable in a legacy string) are always safe to state.
//   - Any other error is a legacy persisted string that may be
//     pre-redacted or truncated: free-form detail is withheld and only the
//     identifiable HTTP status / exit status survives, so rendering stays
//     useful without trusting unverifiable content.
func (Privacy) Diagnostic(err error) Safe {
	if err == nil {
		return Safe{}
	}
	var rejection prReviewRejection
	if errors.As(err, &rejection) {
		// A proven submission refusal renders the curated refusal line: the
		// fixed phase, the proven HTTP status, and the structured API
		// diagnostic detail judged in full by the field policy before any
		// bounding or escaping — never raw response or CLI stderr. An
		// uncertain acknowledgement never renders as a refusal, whatever
		// deterministic CLI evidence its chain carries.
		var uncertain *github.PRReviewUncertainError
		if !errors.As(err, &uncertain) {
			return rejectionDiagnostic(rejection)
		}
	}
	var fresh FreshCause
	if errors.As(err, &fresh) {
		// A fresh daemon-generated fact is judged on its normalized original
		// exactly like any free-form field, then folded and bounded; there is
		// no metadata prefix, because the fact itself is the provenance.
		field := normalizeField(fresh.Detail)
		text, reason := evaluate(fresh.Detail, field)
		if reason != "" {
			return Safe{text, reason}
		}
		return Safe{bound(foldLine(text), maxCauseRunes), ""}
	}
	var d github.Diagnostic
	if errors.As(err, &d) {
		label := d.PersistLabel()
		// The framed HTTP status is the gh CLI's own diagnostic header shape:
		// only a gh-attributed diagnostic (its fixed label vocabulary) may
		// earn the fallback frame, never Git stderr that merely echoes one.
		ghFramed := strings.HasPrefix(label, "gh ")
		if source, ok := d.Stderr(); ok {
			// The complete typed stderr is matched in full, on its normalized
			// original, BEFORE any folding; folding only shapes the rendered
			// text afterwards, and status framing reads its indices from the
			// normalized original first line.
			field := normalizeField(source)
			text, reason := evaluate(source, field)
			if reason != "" {
				if ghFramed {
					if status := framedHTTPStatus(field); status != "" {
						label += " (" + status + ")"
					}
				}
				return Safe{bound(label, maxCauseRunes), reason}
			}
			if text != "" {
				return Safe{bound(label+": "+foldLine(text), maxCauseRunes), ""}
			}
		}
		return Safe{bound(label, maxCauseRunes), ""}
	}
	if reason := typedCancel(err); reason != "" {
		return Safe{reason, ""}
	}
	cause := labelPersisted
	if status := safeStatus(err.Error()); status != "" {
		cause += " (" + status + ")"
	}
	return Safe{cause, reasonPersisted}
}

// typedCancel reports the safe typed phrase for a context reason, either via
// the error chain or — for legacy persisted strings, which lost their
// chains — via the typed abort text shape.
func typedCancel(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "interrupted: canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "interrupted: deadline exceeded"
	}
	if m := legacyCancelShape.FindStringSubmatch(err.Error()); m != nil {
		if m[1] == "canceled" {
			return "interrupted: canceled"
		}
		return "interrupted: deadline exceeded"
	}
	return ""
}

var legacyCancelShape = regexp.MustCompile(`interrupted: context (canceled|deadline exceeded)`)

// reviewRefusalPrefix is the fixed phase vocabulary of the curated refusal
// line. Persistence and companion projection recognize a proven submission
// refusal only by the dedicated inherited phase below AND this exact
// envelope; a loose text prefix, a legacy phase, or a read-back failure is
// never elevated by guessing from an HTTP token inside a cause.
const reviewRefusalPrefix = "GitHub refused the review submission (HTTP "

// reviewRefusalPhase is the dedicated fixed phase label persisted only for a
// review write stage refused by a proven typed submission rejection. It is
// distinct from the generic publish and read-back phases so a historical
// refusal or a deterministic read-back conflict can never be mistaken for a
// proven POST denial.
const reviewRefusalPhase = "publish PR review refusal"

// reviewRefusalEnvelope matches the complete curated refusal cause: fixed
// prefix, proven 4xx status, and one non-empty already-redacted reason. The
// check anchors the whole string; extra text, a missing separator, or a
// non-4xx status is not the persisted refusal envelope.
var reviewRefusalEnvelope = regexp.MustCompile(`^GitHub refused the review submission \(HTTP [4][0-9]{2}\): (.+)$`)

// reasonNoDetail states plainly when a refusal carried no structured detail.
const reasonNoDetail = "rejection detail unavailable"

// rejectionDiagnostic renders one proven submission refusal as the bounded
// single-line refusal cause. The structured detail is evaluated in full —
// complete fields, before folding, bounding, or escaping — so a refusal line
// is safe to persist and to project into the companion comment verbatim.
func rejectionDiagnostic(rejection prReviewRejection) Safe {
	status, detail := rejection.Rejection()
	line := fmt.Sprintf("%s%d)", reviewRefusalPrefix, status)
	if strings.TrimSpace(detail) == "" {
		return Safe{line + ": reason unavailable", reasonNoDetail}
	}
	field := normalizeField(detail)
	text, reason := evaluate(detail, field)
	if reason != "" {
		return Safe{line + ": " + text, reason}
	}
	return Safe{bound(line+": "+foldLine(text), maxCauseRunes), ""}
}

// exactReviewRefusalEnvelope reports whether a folded persisted cause is the
// exact curated refusal envelope: the whole line matches the fixed prefix,
// a proven 4xx status and one bounded single-line reason.
func exactReviewRefusalEnvelope(cause string) bool {
	if utf8.RuneCountInString(cause) > maxCauseRunes+len("...") ||
		strings.ContainsAny(cause, "\r\n\u2028\u2029") ||
		strings.ContainsFunc(cause, unicode.IsControl) {
		return false
	}
	return reviewRefusalEnvelope.MatchString(cause)
}

// safeStatus extracts the only safe parts of a legacy persisted failure
// string: an identifiable HTTP status or CLI exit status. Free-form detail
// around them is never trusted.
var (
	httpShape = regexp.MustCompile(`(?i)\bHTTP (\d{3})\b`)
	exitShape = regexp.MustCompile(`exited with status (\d{1,3})`)
)

func safeStatus(legacy string) string {
	if m := httpShape.FindStringSubmatch(legacy); m != nil {
		return "http=" + m[1]
	}
	if m := exitShape.FindStringSubmatch(legacy); m != nil {
		return "exit=" + m[1]
	}
	return ""
}

// evaluate runs the shape sweep on the normalized source before redaction.
// Shape detection uses the raw source and its normalized view. The sweep
// combines their ranges before changing the field. A field the sweep cannot
// prove safe is withheld wholesale with the fixed label and classification.
func evaluate(raw, field string) (string, string) {
	if field == "" {
		return "", ""
	}
	text, reason, ok := sweep(raw, field)
	if !ok {
		return labelBudget, reasonBudget
	}
	if reason != "" {
		return labelBudget, reason
	}
	return text, ""
}

// ghHTTPFrame matches a status in the CLI's diagnostic header, before any
// echoed payload. It is anchored on the normalized original first line, and
// its indices are read from that same normalized original, so folding and
// truncation can never shift a status attribution — and a frame synthesized
// across a stderr line never matches.
var ghHTTPFrame = regexp.MustCompile(`^gh: [^():]{1,120} \(HTTP ([1-5][0-9]{2})\)(?:$|[:;,] )`)

// framedHTTPStatus extracts the trusted status from a complete gh stderr's
// first line, or "" when the header shape does not match.
func framedHTTPStatus(field string) string {
	line := field
	if end := strings.IndexAny(line, "\r\n"); end >= 0 {
		line = line[:end]
	}
	frame := ghHTTPFrame.FindStringSubmatchIndex(line)
	if frame == nil {
		return ""
	}
	return "HTTP " + field[frame[2]:frame[3]]
}

// normalizeField keeps line breaks and removes inert controls for path
// matching and the final sweep.
func normalizeField(raw string) string {
	return stripInertControls(strings.ReplaceAll(raw, "\r\n", "\n"))
}

// stripInertControls drops the control characters normalizeField deletes
// (keeping whitespace), so a shape match never carries a rune its target
// text can no longer contain.
func stripInertControls(text string) string {
	return strings.Map(func(r rune) rune {
		if inertControl(r) {
			return -1
		}
		return r
	}, text)
}

func inertControl(r rune) bool {
	return unicode.IsControl(r) && !unicode.IsSpace(r)
}

// foldLine flattens a field to one line for diagnostic causes.
func foldLine(text string) string {
	return strings.Join(strings.Fields(normalizeField(text)), " ")
}

// bound rune-trims to limit, appending "..." when cut.
func bound(text string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit]) + "..."
}

// edit is one shape match: the byte range on the normalized original and its
// standalone replacement. Structured replacements keep a safe prefix (a
// credential key, an auth scheme, a URL scheme); when edits overlap, the
// union renders the plain placeholder instead, so a kept prefix can never be
// re-inserted over another detector's span.
type edit struct {
	start, end int
	repl       string
}

// sweep collects every shape detector's matches on the same normalized
// original, unions overlaps, and applies ONE left-to-right substitution —
// never sequential rewriting, which could let one detector's replacement
// mask another detector's match. ok is false when the span budget is
// exceeded (coverage unprovable → the caller withholds the field); reason
// reports an ambiguous quoted secret the sweep could not consume.
func sweep(raw, field string) (text string, reason string, ok bool) {
	edits, ambiguous, ok := collect(raw, field)
	if !ok {
		return "", reasonBudget, false
	}
	redacted := apply(field, edits)
	if ambiguous || kvResiduePattern.MatchString(redacted) {
		return "", reasonAmbiguous, true
	}
	return redacted, "", true
}

// collect gathers credential and path ranges on the normalized field.
// Credential discovery uses the raw source so removed controls cannot hide
// separators. Overlapping ranges are combined by the sweep. ambiguous
// reports a block-scalar header the sweep could not prove a body boundary
// for: the caller withholds the whole field.
func collect(raw, field string) (edits []edit, ambiguous bool, ok bool) {
	add := func(e edit) bool {
		if len(edits) >= maxSweepSpans {
			return false
		}
		edits = append(edits, e)
		return true
	}
	fail := func() ([]edit, bool, bool) { return nil, false, false }
	for _, span := range normalizedCredentialSpans(raw, field) {
		if !add(edit{span.Start, span.End, redactedPlaceholder}) {
			return fail()
		}
	}
	for _, loc := range kvSecretPattern.FindAllStringSubmatchIndex(field, -1) {
		// Audit's own non-token secret keys: keep key and separator, replace
		// only the value span (quoted JSON values consumed whole).
		if !add(edit{loc[8], loc[1], redactedPlaceholder}) {
			return fail()
		}
	}
	blocks, blockAmbiguous := yamlBlockValueEdits(field)
	if blockAmbiguous {
		// YAML block scalars: the assignment detectors only see the header
		// marker, so the whole value range — header through the last provable
		// body line — joins the same sweep. An unprovable boundary fails
		// closed instead.
		return nil, true, true
	}
	for _, e := range blocks {
		if !add(e) {
			return fail()
		}
	}
	for _, loc := range egressURLUserinfo.FindAllStringSubmatchIndex(field, -1) {
		// Egress-only URL schemes beyond the shared CLI families.
		if !add(edit{loc[2], loc[3], redactedPlaceholder}) {
			return fail()
		}
	}
	for _, loc := range quotedPathPattern.FindAllStringSubmatchIndex(field, -1) {
		start, end := loc[2], loc[3]
		if start < 0 {
			start, end = loc[4], loc[5]
		}
		if !add(edit{start, end, redactedPlaceholder}) {
			return fail()
		}
	}
	for _, loc := range absPathPattern.FindAllStringIndex(field, -1) {
		if !add(pathEdit(field, loc[0], loc[1])) {
			return fail()
		}
	}
	for _, loc := range anyAbsPathPattern.FindAllStringSubmatchIndex(field, -1) {
		// Group 2 is the path; group 1 (a boundary byte) stays in the text.
		if !add(pathEdit(field, loc[4], loc[5])) {
			return fail()
		}
	}
	for _, loc := range winPathPattern.FindAllStringIndex(field, -1) {
		if !add(pathEdit(field, loc[0], loc[1])) {
			return fail()
		}
	}
	for _, loc := range tildePathPattern.FindAllStringIndex(field, -1) {
		if !add(pathEdit(field, loc[0], loc[1])) {
			return fail()
		}
	}
	return edits, false, true
}

// YAML block scalars. A credential key introducing a literal ('|') or
// folded ('>') block value puts the secret on the FOLLOWING more-indented
// lines, where the scalar assignment detectors see only the header marker.
// The sweep therefore consumes the whole value range — header marker through
// the last provable body line — and a recognized marker whose header cannot
// be proven fails closed instead of falling through to the scalar
// assignment detectors.
var (
	// Horizontal whitespace: the spacing normalizeField keeps on one line.
	blockHSpace = `[\t\x{000b}\x{000c}\x{0085}\p{Z} ]`
	// One byte of an anchor or tag token: never horizontal whitespace or a
	// line terminator.
	blockPropChar = `[^\t\x{000b}\x{000c}\x{0085}\p{Z}\r\n ]`
	// One or more YAML node properties — anchors (&anchor) and tags (!!str)
	// in either order — separated by horizontal spacing.
	blockProps = `(?:[!&]` + blockPropChar + `*` + blockHSpace + `+)*` + `[!&]` + blockPropChar + `*` + blockHSpace + `*`
	// The line terminators the block header patterns end on and blockLines
	// splits on: the breaks YAML recognizes (LF, CR, CRLF, NEL, LS, PS).
	blockTerm = `(?:\r\n|\n|\r|\x{0085}|\x{2028}|\x{2029}|$)`
	// blockTerminators is blockTerm's IndexAny cutset.
	blockTerminators = "\n\r\u0085\u2028\u2029"
	// yamlBlockKeyPattern matches a credential key with its optional closing
	// quote and same-line assignment separator; the strict header and the
	// loose marker candidate share it so both anchor on the same leftmost
	// key.
	yamlBlockKeyPattern = `(?i)(?:\b|_)` +
		`((?:[a-z0-9_-]*[_-])?(?:token|api[-_]?key|secret|password|passwd|passphrase|client[-_]?secret|private[-_]?key|credentials?|authorization))` +
		`(["'` + "`" + `]?)` +
		`(` + blockHSpace + `*[:=]` + blockHSpace + `*)`

	// yamlBlockHeader matches one credential key introducing a WELL-FORMED
	// YAML block scalar: the key vocabularies of the assignment detectors
	// (audit's own secret keys plus the shared token/auth keys, qualified,
	// quoted and nested forms included), optional node properties (anchors
	// and tags in either order), the block header — '|' or '>' with an
	// optional indentation indicator and chomping control in either order —
	// and only spaces or a comment up to the line terminator. Terminators
	// are matched explicitly (never synthesized across one) so the body
	// scan starts on the true next line.
	yamlBlockHeader = regexp.MustCompile(yamlBlockKeyPattern +
		`(?:` + blockProps + `)?` +
		`(\||>)` +
		`(?:[1-9][+-]?|[+-][1-9]?)?` +
		`[\t\x{000b}\x{000c}\x{0085}\p{Z}\r ]*` +
		`(?:#[^\n\r\x{0085}\x{2028}\x{2029}]*)?` +
		blockTerm)

	// yamlBlockMarkerCandidate recognizes the same value-slot shapes
	// loosely: a marker right after optional node properties, or properties
	// with a marker anywhere later on the line or with nothing but the line
	// end after them. Any candidate the strict header did not consume is a
	// malformed or unprovable block header and fails closed instead of
	// falling through to the scalar assignment detectors, which would
	// otherwise redact only the marker and leak the body.
	yamlBlockMarkerCandidate = regexp.MustCompile(yamlBlockKeyPattern +
		`(?:(?:` + blockProps + `)?(?:\||>)` +
		`|(?:` + blockProps + `)(?:[^\n\r\x{0085}\x{2028}\x{2029}]*[|>]|` + blockTerm + `))`)

	// yamlNextLineKey matches a credential key whose assignment separator
	// ends its line (optionally after a trailing comment): the value node —
	// and with it a YAML block indicator — starts on the following lines.
	yamlNextLineKey = regexp.MustCompile(yamlBlockKeyPattern +
		`(?:#[^\n\r\x{0085}\x{2028}\x{2029}]*)?` + blockTerm)

	// Line-content classifiers for the continuation scan (matched against
	// one line without its leading indent or terminator):
	// yamlStrictMarkerLine is a WELL-FORMED block indicator line — optional
	// node properties, the marker, valid modifiers, then only spaces or a
	// comment;
	// yamlLooseMarkerLine carries a marker anywhere (malformed headers fail
	// closed through it);
	// yamlPropsOnlyLine is an anchor/tag on its own line;
	// yamlKeyTerminated is a mapping key whose value starts on later lines
	// (the innermost such line owns the next marker).
	yamlStrictMarkerLine = regexp.MustCompile(`^(?:` + blockProps + `)?(?:\||>)(?:[1-9][+-]?|[+-][1-9]?)?[\t\x{000b}\x{000c}\x{0085}\p{Z}\r ]*(?:#[^\n\r\x{0085}\x{2028}\x{2029}]*)?$`)
	yamlLooseMarkerLine  = regexp.MustCompile(`^(?:(?:` + blockProps + `)?(?:\||>)|(?:` + blockProps + `)[^\n\r\x{0085}\x{2028}\x{2029}]*[|>])`)
	yamlPropsOnlyLine    = regexp.MustCompile(`^(?:` + blockProps + `)$`)
	yamlKeyTerminated    = regexp.MustCompile(`[:=][\t\x{000b}\x{000c}\x{0085}\p{Z}\r ]*(?:#[^\n\r\x{0085}\x{2028}\x{2029}]*)?$`)

	// Sequence-entry forms for continuation scans. A '-' followed by
	// horizontal spacing or the line end opens one block sequence entry; a
	// chain of them (each dash followed by spacing) nests sequences. An
	// entry-carried block header puts the '|' or '>' after the dashes and
	// optional node properties, and is strict only when nothing but valid
	// modifiers, spacing or a comment follows it. An entry whose content is
	// only dashes and node properties (and an optional comment) keeps its
	// node on the following lines; any other entry content is a closed
	// scalar or mapping value on the entry's own line. One credential key
	// may own SEVERAL entries with block bodies, so the scan emits one edit
	// per provable marker instead of stopping at the first.
	blockEntryChain = `-` + blockHSpace + `+(?:-` + blockHSpace + `+)*`
	// yamlSeqEntryLine matches any block sequence entry line.
	yamlSeqEntryLine = regexp.MustCompile(`^-(?:` + blockHSpace + `+|$)`)
	// yamlSeqEntryOpen matches an entry whose node starts on later lines.
	yamlSeqEntryOpen = regexp.MustCompile(`^-` +
		`(?:` + blockHSpace + `+-)*` +
		`(?:` + blockHSpace + `+(?:` + blockProps + `))?` +
		`(?:` + blockHSpace + `+(?:#[^\n\r\x{0085}\x{2028}\x{2029}]*)?)?$`)
	// yamlLooseEntryHeader carries a marker somewhere after the entry dashes
	// (malformed headers fail closed through it), sharing the loose bare
	// marker line's two alternatives.
	yamlLooseEntryHeader = regexp.MustCompile(`^-` +
		`(?:` + blockHSpace + `+` + blockEntryChain + `)?` +
		blockHSpace + `*` +
		`(?:(?:` + blockProps + `)?(?:\||>)|(?:` + blockProps + `)[^\n\r\x{0085}\x{2028}\x{2029}]*[|>])`)
	// yamlStrictEntryHeader is the WELL-FORMED entry-carried header: dashes,
	// optional node properties, the marker, valid modifiers in either
	// order, then only spaces or a comment to the line end.
	yamlStrictEntryHeader = regexp.MustCompile(`^-` +
		`(?:` + blockHSpace + `+` + blockEntryChain + `)?` +
		blockHSpace + `*` +
		`(?:` + blockHSpace + `+` + blockProps + `)?` +
		`(?:\||>)(?:[1-9][+-]?|[+-][1-9]?)?` +
		`[\t\x{000b}\x{000c}\x{0085}\p{Z}\r ]*` +
		`(?:#[^\n\r\x{0085}\x{2028}\x{2029}]*)?$`)
)

// blockLine is one line of the normalized field as far as block-scalar
// boundary decisions are concerned.
type blockLine struct {
	start   int  // byte offset of the line's first byte
	end     int  // byte offset just past the line's content, before its terminator
	content int  // byte offset of the first byte after the leading indent
	indent  int  // count of leading spaces
	odd     bool // leading whitespace contains a byte other than spaces
	blank   bool // every rune of the line is whitespace
}

// blockLines splits the normalized field on its line terminators. Indentation
// is counted in spaces; any other leading whitespace (tabs, NBSP) marks the
// line's indentation unprovable, matching YAML's own rejection of such
// indentation.
func blockLines(field string) []blockLine {
	lines := []blockLine{}
	for at := 0; at <= len(field); {
		end := len(field)
		if rel := strings.IndexAny(field[at:], blockTerminators); rel >= 0 {
			end = at + rel
		}
		line := field[at:end]
		blank := true
		for _, r := range line {
			if !unicode.IsSpace(r) {
				blank = false
				break
			}
		}
		content := end
		indent, odd := 0, false
		if !blank {
			for i, r := range line {
				if !unicode.IsSpace(r) {
					content = at + i
					break
				}
				if r != ' ' {
					odd = true
					content = at + i
					break
				}
				indent++
			}
		}
		lines = append(lines, blockLine{start: at, end: end, content: content, indent: indent, odd: odd, blank: blank})
		if end == len(field) {
			break
		}
		if strings.HasPrefix(field[end:], "\r\n") {
			at = end + 2
		} else {
			_, size := utf8.DecodeRuneInString(field[end:])
			at = end + size
		}
		if at > len(field) {
			break
		}
	}
	return lines
}

// yamlBlockValueEdits finds one whole-value edit per credential key that
// introduces a YAML block scalar — with the header marker on the key's own
// line or on a following more-indented line — covering the marker through
// the end of the last provable body line. Blank lines never prove a body; a
// header with no provable body line, an oddly indented line, or plain words
// between the owning key and its marker reports ambiguous so the caller
// withholds the whole field. Collection is limited to the sweep's span
// budget before any body is traversed, and every loose marker candidate
// must have been consumed by a strict header.
func yamlBlockValueEdits(field string) (edits []edit, ambiguous bool) {
	headers := yamlBlockHeader.FindAllStringSubmatchIndex(field, -1)
	markers := yamlBlockMarkerCandidate.FindAllStringIndex(field, -1)
	nextKeys := yamlNextLineKey.FindAllStringSubmatchIndex(field, -1)
	if len(headers) == 0 && len(nextKeys) == 0 {
		// No well-formed header at all: any recognized marker shape fails
		// closed without traversing bodies.
		return nil, len(markers) > 0
	}
	if len(headers) > maxSweepSpans || len(markers) > maxSweepSpans || len(nextKeys) > maxSweepSpans {
		// More block shapes than the sweep's span budget can prove: fail
		// closed before traversing any bodies.
		return nil, true
	}
	lines := blockLines(field)
	scanned := 0
	for _, loc := range headers {
		line := scanned
		for line+1 < len(lines) && lines[line+1].start <= loc[8] {
			line++
		}
		scanned = line
		parent := lines[line]
		if parent.odd {
			return nil, true
		}
		sawBody := false
		end := loc[9]
		for i := line + 1; i < len(lines); i++ {
			candidate := lines[i]
			if candidate.blank {
				continue
			}
			if candidate.odd {
				return nil, true
			}
			if candidate.indent <= parent.indent {
				break // less-or-equal indent: the block ends before this line
			}
			sawBody = true
			end = candidate.end
		}
		if !sawBody {
			return nil, true
		}
		edits = append(edits, edit{start: loc[8], end: end, repl: redactedPlaceholder})
	}
	for _, marker := range markers {
		if !consumedByHeader(headers, marker) {
			return nil, true
		}
	}
	// Next-line continuations: a YAML mapping may put the value node on the
	// lines after a credential key whose separator ends its line. The key is
	// owned by its own line until the innermost key-terminated or still-open
	// sequence-entry line; between that owner and the marker only
	// property-only lines and closed sibling entries are provable, the
	// marker line must be well-formed, and the body is the more-indented
	// lines after it. A block sequence value keeps its own entry markers:
	// an indentless sequence may share the key's indentation, and each
	// entry may carry the block header itself ('- |', '- >-', '- - &a >').
	// A marker owned by the key may therefore sit at the key's depth when an
	// entry carries it; every other marker must be deeper than its owner.
	// Each entry-carried marker's body is the lines deeper than its own
	// entry line, so a closed sibling entry at the entry's depth survives
	// and the NEXT marker in the region is proven on its own; a bare
	// marker's body stays the lines deeper than its owner. Sibling entries
	// that follow a proven body continue the same sequence: they inherit
	// the previous marker's owner at the same depth, while any other
	// unrecognized successor fails closed. Anything else in an engaged
	// continuation — plain words in the chain, a malformed marker,
	// unprovable indentation, or no provable body — fails closed.
	keyScan := 0
	for _, loc := range nextKeys {
		keyIdx := keyScan
		for keyIdx+1 < len(lines) && lines[keyIdx+1].start <= loc[0] {
			keyIdx++
		}
		keyScan = keyIdx
		parent := lines[keyIdx]
		region := []int{}
		for i := keyIdx + 1; i < len(lines); i++ {
			line := lines[i]
			if line.blank {
				continue
			}
			if line.odd {
				return nil, true // tab or exotic indentation: unprovable boundary
			}
			if line.indent < parent.indent {
				break // shallower indent: the value node ended before this line
			}
			if line.indent == parent.indent {
				// Only an indentless block sequence may share the key's own
				// depth; any other content there ends the value node.
				if !yamlSeqEntryLine.MatchString(field[line.content:line.end]) {
					break
				}
			}
			region = append(region, i)
		}
		if len(region) == 0 {
			continue // a null value: benign, nothing block-shaped
		}
		if parent.odd {
			return nil, true // engaged continuation under an unprovable key indent
		}
		// One edit per provable marker: each entry keeps its own value and
		// its own body boundary, and provably safe sibling text between
		// entries stays out of every edit.
		prevIdx := -1          // last region index covered by a proven edit
		prevMarkerIndent := -1 // depth of the previous proven marker
		prevOwner := parent
		prevOwnerIsParent := true
		for k := 0; k < len(region); k++ {
			if k <= prevIdx {
				continue // already covered by a proven edit's value range
			}
			marker := lines[region[k]]
			markerContent := field[marker.content:marker.end]
			entry := yamlLooseEntryHeader.MatchString(markerContent)
			if !entry && !yamlLooseMarkerLine.MatchString(markerContent) {
				continue // plain or property-only flow before a marker
			}
			owner := parent
			ownerIsParent := true
			for j := k - 1; j >= 0; j-- {
				if j <= prevIdx {
					// Everything between the previous proven value and this
					// marker was consumed by it: a sibling entry at the same
					// depth continues the same sequence and owner. Any other
					// successor keeps the key as the owner.
					if entry && marker.indent == prevMarkerIndent {
						owner = prevOwner
						ownerIsParent = prevOwnerIsParent
					}
					break
				}
				between := field[lines[region[j]].content:lines[region[j]].end]
				if yamlPropsOnlyLine.MatchString(between) {
					continue
				}
				if yamlKeyTerminated.MatchString(between) {
					owner = lines[region[j]]
					ownerIsParent = false
					break
				}
				if yamlSeqEntryLine.MatchString(between) {
					if yamlSeqEntryOpen.MatchString(between) {
						// A bare or property-only entry keeps its node on the
						// following lines: it owns the marker.
						owner = lines[region[j]]
						ownerIsParent = false
						break
					}
					continue // a closed sibling entry: not the marker's owner
				}
				return nil, true // plain words between the owning key and its marker
			}
			if marker.indent <= owner.indent && !(entry && ownerIsParent) {
				return nil, true
			}
			if entry {
				if !yamlStrictEntryHeader.MatchString(markerContent) {
					return nil, true // malformed entry-carried marker line
				}
			} else if !yamlStrictMarkerLine.MatchString(markerContent) {
				return nil, true // malformed marker line
			}
			// An entry-carried marker bounds its own body: the value must be
			// deeper than the carrying entry, so a closed sibling entry at the
			// entry's depth ends the body and is proven (or withheld) on its
			// own. A bare marker keeps its owner's depth as the bound.
			bound := owner.indent
			if entry {
				bound = marker.indent
			}
			sawBody := false
			end := marker.end
			for i := region[k] + 1; i < len(lines); i++ {
				line := lines[i]
				if line.blank {
					continue
				}
				if line.indent <= bound {
					break
				}
				sawBody = true
				end = line.end
			}
			if !sawBody {
				return nil, true
			}
			edits = append(edits, edit{start: marker.content, end: end, repl: redactedPlaceholder})
			prevIdx = k
			for j := k + 1; j < len(region) && lines[region[j]].start < end; j++ {
				prevIdx = j // region lines inside the proven value are covered
			}
			prevMarkerIndent = marker.indent
			prevOwner = owner
			prevOwnerIsParent = ownerIsParent
		}
	}
	return edits, false
}

// consumedByHeader reports whether one loose marker-candidate range sits
// inside a strict header match, i.e. the well-formed header consumed it.
func consumedByHeader(headers [][]int, marker []int) bool {
	for _, loc := range headers {
		if loc[0] <= marker[0] && loc[1] >= marker[1] {
			return true
		}
	}
	return false
}

// normalizedCredentialSpans translates original source ranges through the
// same control removal, CRLF normalization and UTF-8 repair as normalizeField.
func normalizedCredentialSpans(raw, field string) []github.CredentialSpan {
	spans := github.CredentialSpans(raw, true)
	if len(spans) == 0 || raw == field {
		return spans
	}
	offsets := make([]int, len(raw)+1)
	offset := 0
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		width := utf8.RuneLen(r)
		if inertControl(r) || (r == '\r' && strings.HasPrefix(raw[i+size:], "\n")) {
			width = 0
		}
		for j := 0; j < size; j++ {
			offsets[i+j] = offset + min(j, width)
		}
		i += size
		offset += width
	}
	offsets[len(raw)] = offset
	for i, span := range spans {
		spans[i] = github.CredentialSpan{Start: offsets[span.Start], End: offsets[span.End]}
	}
	return spans
}

// pathEdit redacts one path match, keeping a trailing sentence period
// readable.
func pathEdit(field string, s, e int) edit {
	if e > s && field[e-1] == '.' {
		return edit{s, e, "[REDACTED]."}
	}
	return edit{s, e, "[REDACTED]"}
}

// apply substitutes the collected ranges in one left-to-right sweep.
// Overlapping edits collapse into a single plain-placeholder replacement of
// the union, so a kept prefix is never re-inserted over a merged private
// span. Ranges that merely touch keep their separating characters, so
// adjacent matches render as distinct placeholders.
func apply(text string, edits []edit) string {
	if len(edits) == 0 {
		return text
	}
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start < edits[j].start
		}
		return edits[i].end > edits[j].end
	})
	var b strings.Builder
	cursor := 0
	cur := edits[0]
	emit := func(ed edit) {
		b.WriteString(text[cursor:ed.start])
		b.WriteString(ed.repl)
		cursor = ed.end
	}
	for _, next := range edits[1:] {
		if next.start < cur.end {
			if next.end > cur.end {
				cur.end = next.end
				// The union is no longer one detector's span: no structured
				// prefix is provably safe, so degrade to the plain label.
				cur.repl = "[REDACTED]"
			}
			// A contained match keeps the widest edit's structured
			// replacement — its placeholder already covers everything the
			// narrower detector flagged.
			continue
		}
		emit(cur)
		cur = next
	}
	emit(cur)
	b.WriteString(text[cursor:])
	return b.String()
}

// Sensitive shapes. The CLI credential classes (Authorization variants,
// quoted/qualified token assignments, token schemes, GitHub token prefixes,
// URL userinfo) come from github.CredentialSpans alone — no local copies.
// Everything here is audit's own vocabulary, matched against the same
// normalized original; the sweep unions all coordinates, so no ordering
// between detectors is load-bearing.

var (
	// redactedPlaceholder is the only substitution the sweep makes.
	redactedPlaceholder = "[REDACTED]"
	// key=value / key: value assignments for audit's own NON-token secret
	// keys (GitHub's classes own every token-shaped key); quoted values
	// consume complete JSON-escaped strings, so the whole value is redacted
	// in one piece.
	kvSecretPattern = regexp.MustCompile(`(?i)(?:\b|_)(api[-_]?key|secret|password|passwd|passphrase|client[-_]?secret|private[-_]?key|credentials?)\b("?)((?:[\s\p{Z}\x{0085}]*[:=][\s\p{Z}\x{0085}]*))("(?:[^"\\]|\\.)*"|'[^']*'|[^\s,;'")\]]+)`)
	// A sensitive key still introducing a quoted value after the sweep means
	// the quoted value could not be proven consumed (unterminated string,
	// exotic escape): the field fails closed. The shared CLI detector
	// handles its own unterminated values.
	kvResiduePattern = regexp.MustCompile(`(?i)(?:\b|_)(?:[a-z][a-z0-9_-]*[_-])?(api[-_]?key|secret|password|passwd|passphrase|client[-_]?secret|private[-_]?key|credentials?)\b"?(?:[\s\p{Z}\x{0085}]*[:=][\s\p{Z}\x{0085}]*)['"]`)
	// Egress-only URL schemes beyond the shared CLI families, value-only
	// span; a path, query or fragment between scheme and @ never matches, so
	// safe URL suffixes and repo refs stay intact.
	egressURLUserinfo = regexp.MustCompile(`(?i)(?:ssh|git)://([^/\s?"<>]+)@`)
	// Sensitive local absolute paths: homes, temp, system, container and
	// workspace roots; repo-relative references are preserved.
	absPathInQuote    = `(?:/[^"'\r\n/]+/[^"'\r\n]+|~/[^"'\r\n]+|[a-z]:\\[^"'\r\n]+)`
	quotedPathPattern = regexp.MustCompile(`(?i)"(` + absPathInQuote + `)"|'(` + absPathInQuote + `)'`)
	absPathPattern    = regexp.MustCompile(`(?i)/(?:home|users|user|root|tmp|temp|var|private|mnt|media|srv|opt|etc|data|usr|library|logs|config|run|app|apps|workspace|workspaces|builds?|deploys?|services?|downloads?)/[^\s"'<>()\[\]{};,]+`)
	// Nonstandard absolute POSIX paths (two or more segments) anchored on a
	// token boundary, so URLs, dates and repo-relative references stay
	// intact.
	anyAbsPathPattern = regexp.MustCompile(`(^|[^\w/@~.-])((?:/[A-Za-z0-9._-]*[A-Za-z0-9_-]){2,})`)
	// Windows absolute paths under any drive letter.
	winPathPattern = regexp.MustCompile(`(?i)[a-z]:\\[^\s"'<>()\[\]{};,]+`)
	// Home-relative paths.
	tildePathPattern = regexp.MustCompile(`~/[^\s"'<>()\[\]{};,]+`)
)

var (
	fencePattern = regexp.MustCompile("`{3,}")
	markdownSafe = strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"@", "&#64;",
	)
)

// escapeMarkdown neutralizes hostile markup in untrusted text: HTML is
// escaped so it renders as plain text and cannot inject tags, @mentions are
// rewritten to an inert entity so a crafted finding cannot page unrelated
// users, and long backtick runs cannot open a code fence that would swallow
// the rest of the comment.
func escapeMarkdown(text string) string {
	return fencePattern.ReplaceAllString(markdownSafe.Replace(text), "''")
}
