// Package audit is the daemon's single outbound privacy policy: one
// conservative guard between private task context and every outbound
// rendering surface — review/merged/reconcile milestone comments, HITL
// prompts and failure warnings. Private context is the live human reply and
// steering entries on the task snapshot plus the task's resolved-attention
// reply history (earlier replies that a later reviewer report can quote
// back); the Feishu/HITL channel is private, GitHub is public.
//
// The policy is deliberately small and conservative. It offers three verbs:
//
//   - LoadPrivacy builds the per-task envelope from the current task snapshot
//     and the bounded reply-history read. It never persists anything: raw
//     private data stays in memory for the life of the envelope only.
//   - Privacy.Text judges one model/user free-form field and returns Safe
//     text.
//   - Privacy.Diagnostic renders one error as a bounded safe cause, using the
//     typed github.Diagnostic contract.
//
// Policy shape (deliberately no generic redaction framework):
//
//   - A field that quotes any private transcript is withheld WHOLESALE with a
//     safe label and a known classification. Proving surgical coverage of
//     quoted transcripts is exactly the complexity this reset removed.
//   - Credential/path shapes are redacted surgically: every detector runs on
//     the SAME normalized original, match coordinates are unioned on overlap,
//     and ONE substitution sweep applies them — never sequential rewriting,
//     which could let one detector's replacement mask another's match. A
//     field the sweep cannot prove safe (ambiguous quoted secret, span
//     budget exceeded) is withheld wholesale instead.
//   - Useful ordinary diagnostics survive: repo-relative file references,
//     Unicode text, quoted JSON, kept credential keys and auth schemes.
//   - Failure to load or bound the history fails CLOSED: every dynamic field
//     is then withheld with the provenance reason, while typed CLI metadata
//     and context reasons (which carry no dynamic material) stay available,
//     including across daemon shutdown/cancellation.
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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Bounds. Provenance caps govern the envelope; render caps govern one field.
const (
	// maxHistoryReplies bounds the resolved replies joined into the envelope.
	// LoadPrivacy probes one entry past the bound so a task sitting exactly
	// at it still proves its history fully loaded; more than that is
	// excessive history and fails closed.
	maxHistoryReplies = 64
	// maxTranscriptRunes bounds one transcript entry's normalized pattern; a
	// longer entry cannot be patterned and fails the envelope closed.
	maxTranscriptRunes = 2000
	// maxTranscriptTexts bounds the pattern count per envelope; past it the
	// envelope fails closed instead of silently dropping coverage.
	maxTranscriptTexts = 200
	// minBoundaryRunes: transcript entries shorter than this still match, but
	// only at whole-token boundaries so generic short words cannot cause
	// false-positive withholding of unrelated fields.
	minBoundaryRunes = 12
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
// of the API surface even though the constants stay unexported.
const (
	reasonPrivate    = "private-transcript"   // field quotes a private reply/steering/history entry
	reasonUnreadable = "history-unreadable"   // reply history could not be loaded (incl. cancelled shutdown)
	reasonOverCap    = "history-over-cap"     // resolved reply history exceeds maxHistoryReplies
	reasonOversize   = "transcript-oversized" // a transcript entry exceeds the pattern budget
	reasonBudget     = "redaction-budget"     // shape sweep exceeded its span budget
	reasonAmbiguous  = "ambiguous-secret"     // sensitive key introducing a quoted value survived
	reasonPersisted  = "persisted-cause"      // legacy stored failure string withheld
)

// Withheld labels: fixed safe text standing in for withheld dynamic fields.
const (
	labelPrivate   = "[withheld: quotes a private transcript]"
	labelSuspect   = "[withheld: reply history unavailable]"
	labelBudget    = "[withheld: text could not be proven safe]"
	labelPersisted = "[withheld: stored failure detail]"
)

// FreshCause carries one daemon-generated pause fact (startup recovery,
// process liveness) with explicit fresh provenance. Only code that itself
// assembles the fact from sanitized local inputs may construct it: the
// detail is judged through the same outbound field policy as any free-form
// field — a quoted transcript withholds wholesale, credential and path
// shapes redact in one sweep, and the folded text is bounded — but unlike a
// bare legacy error string it is never treated as an unverifiable persisted
// failure whose free-form detail must be withheld wholesale.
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

// ReplySource is the bounded local read the envelope joins for the task's
// resolved reply history. *store.Store satisfies it.
type ReplySource interface {
	ResolvedReplies(ctx context.Context, taskID string, limit int) ([]string, error)
}

// Privacy is one task's outbound envelope. Build it with LoadPrivacy once
// per rendering pass and reuse it across the task's fields.
type Privacy struct {
	reply    string
	steering []string
	history  []string
	patterns []transcript
	suspect  string // fixed provenance reason when the envelope failed closed; "" when healthy
}

// transcript is one whitespace-flexible verbatim pattern for a private
// entry. boundary marks short entries, which match only at whole-token
// boundaries.
type transcript struct {
	pattern  *regexp.Regexp
	boundary bool
}

// LoadPrivacy builds the outbound envelope for one task snapshot. It reads
// the task's resolved reply history through db, bounded to maxHistoryReplies
// entries (probing one past the bound), and never persists anything.
//
// The returned Privacy is always non-nil and always safe to use. When the
// history is unreadable (including a cancelled/shutdown context), over the
// cap, or carries an oversized entry, the envelope fails CLOSED — every
// dynamic field is then withheld with the provenance reason — and a
// descriptive error is returned alongside it. Callers may log that error via
// Diagnostic; ignoring it is safe.
func LoadPrivacy(ctx context.Context, db ReplySource, task store.Task) (*Privacy, error) {
	p := &Privacy{reply: task.ReplyText, steering: task.Steering}
	if err := ctx.Err(); err != nil {
		p.suspect = reasonUnreadable
		return p, fmt.Errorf("reply history unavailable: %w", err)
	}
	if db == nil || task.ID == "" {
		p.suspect = reasonUnreadable
		return p, fmt.Errorf("reply history unavailable: no reply source for task %q", task.ID)
	}
	replies, err := db.ResolvedReplies(ctx, task.ID, maxHistoryReplies+1)
	if err != nil {
		p.suspect = reasonUnreadable
		return p, fmt.Errorf("reply history unavailable: %w", err)
	}
	if len(replies) > maxHistoryReplies {
		p.suspect = reasonOverCap
		return p, fmt.Errorf("reply history over cap: more than %d resolved replies", maxHistoryReplies)
	}
	p.history = replies
	if reason := p.build(); reason != "" {
		p.suspect = reason
		return p, fmt.Errorf("transcript pattern budget exceeded (%s)", reason)
	}
	return p, nil
}

// build compiles the whitespace-flexible verbatim patterns for the live
// reply, steering entries and history replies. It returns a suspect reason
// when the pattern budget is exceeded; a one-way latch, because an entry
// without a pattern could surface verbatim in rendered output.
func (p *Privacy) build() string {
	seen := map[string]bool{}
	add := func(text string) {
		for _, line := range strings.Split(text, "\n") {
			p.addLine(line, seen)
		}
		p.addLine(text, seen)
	}
	if strings.TrimSpace(p.reply) != "" {
		add(p.reply)
	}
	for _, entry := range p.steering {
		if strings.TrimSpace(entry) != "" {
			add(entry)
		}
	}
	for _, entry := range p.history {
		if strings.TrimSpace(entry) != "" {
			add(entry)
		}
	}
	return p.suspect
}

// addLine compiles one entry (or one of its lines). Patterns are built from
// the fields-folded, inert-control-stripped form; the separator class makes
// them match any re-quoting whose whitespace folds the same way, including
// across newlines in a multi-line field.
func (p *Privacy) addLine(text string, seen map[string]bool) {
	normalized := strings.Join(strings.Fields(stripInertControls(text)), " ")
	if normalized == "" || seen[normalized] {
		return
	}
	if len([]rune(normalized)) > maxTranscriptRunes || len(p.patterns) >= maxTranscriptTexts {
		p.suspect = reasonOversize
		return
	}
	seen[normalized] = true
	quoted := strings.ReplaceAll(regexp.QuoteMeta(normalized), " ", separatorClass)
	pattern, err := regexp.Compile("(?:" + quoted + ")")
	if err != nil {
		p.suspect = reasonOversize
		return
	}
	p.patterns = append(p.patterns, transcript{
		pattern:  pattern,
		boundary: len([]rune(normalized)) < minBoundaryRunes,
	})
}

// separatorClass matches the whitespace runs strings.Fields folds, so a
// transcript quoted back in different spacing (NBSP, tabs, a line break)
// still matches its pattern.
const separatorClass = `(?:[\t\n\v\f\r \p{Z}\x{0085}])*`

// Text judges one model/user free-form field (review reports, findings,
// prompts, human-visible warnings) and returns the safe rendering.
func (p *Privacy) Text(raw string) Safe {
	text, reason := p.evaluate(raw, normalizeField(raw))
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
//     grammar — and the fixed PersistLabel metadata prefixes it. When
//     a private suffix is withheld, a separately framed status can survive.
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
func (p *Privacy) Diagnostic(err error) Safe {
	if err == nil {
		return Safe{}
	}
	var fresh FreshCause
	if errors.As(err, &fresh) {
		// A fresh daemon-generated fact is judged on its normalized original
		// exactly like any free-form field, then folded and bounded; there is
		// no metadata prefix, because the fact itself is the provenance.
		field := normalizeField(fresh.Detail)
		text, reason := p.evaluate(fresh.Detail, field)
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
			text, reason := p.evaluate(source, field)
			if reason != "" {
				if ghFramed {
					if status := p.framedHTTPStatus(field); status != "" {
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

// evaluate checks transcripts against the normalized source before redaction.
// Shape detection uses the raw source and its normalized view. The sweep
// combines their ranges before changing the field.
func (p *Privacy) evaluate(raw, field string) (string, string) {
	if field == "" {
		return "", ""
	}
	if p.quotesTranscript(field) {
		return labelPrivate, reasonPrivate
	}
	if p.suspect != "" {
		return labelSuspect, p.suspect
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
// truncation can never shift a status attribution.
var ghHTTPFrame = regexp.MustCompile(`^gh: [^():]{1,120} \(HTTP ([1-5][0-9]{2})\)(?:$|[:;,] )`)

func (p *Privacy) framedHTTPStatus(field string) string {
	if p.suspect != "" {
		return ""
	}
	line := field
	if end := strings.IndexAny(line, "\r\n"); end >= 0 {
		line = line[:end]
	}
	frame := ghHTTPFrame.FindStringSubmatchIndex(line)
	if frame == nil || p.quotesTranscriptBefore(field, frame[3]+1) {
		return ""
	}
	return "HTTP " + field[frame[2]:frame[3]]
}

func (p *Privacy) quotesTranscript(field string) bool {
	return p.quotesTranscriptBefore(field, len(field))
}

// quotesTranscriptBefore also detects entries that start before the cutoff
// and extend past it, so a frame embedded in a private entry stays private.
func (p *Privacy) quotesTranscriptBefore(field string, cutoff int) bool {
	for _, t := range p.patterns {
		for from := 0; from < cutoff; {
			loc := t.pattern.FindStringIndex(field[from:])
			if loc == nil || from+loc[0] >= cutoff {
				break
			}
			start, end := from+loc[0], from+loc[1]
			if !t.boundary || tokenBounded(field, start, end) {
				return true
			}
			// An embedded short match is harmless. Advance one rune to
			// keep looking, including for an overlapping whole-token match.
			_, size := utf8.DecodeRuneInString(field[start:])
			from = start + size
		}
	}
	return false
}

// normalizeField keeps line breaks and removes inert controls for transcript
// and path matching, and for the final sweep.
func normalizeField(raw string) string {
	return stripInertControls(strings.ReplaceAll(raw, "\r\n", "\n"))
}

// stripInertControls drops the control characters normalizeField deletes
// (keeping whitespace), so a transcript pattern never carries a rune its
// target text can no longer contain.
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

// foldLine flattens a field to one line for diagnostic causes: patterns are
// whitespace-flexible, so flattening first cannot hide a match.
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

// tokenBounded reports whether the match [s,e) sits on whole-token
// boundaries in text: the runes immediately before and after must be absent
// or outside [A-Za-z0-9_]. An embedded run inside a longer word must not
// match (multibyte UTF-8 continuation bytes never fall in that ASCII class).
func tokenBounded(text string, s, e int) bool {
	return !(s > 0 && isWordByte(text[s-1])) && !(e < len(text) && isWordByte(text[e]))
}

func isWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// edit is one shape match: the byte range on the normalized original and its
// standalone replacement. Structured replacements keep a safe prefix (a
// credential key, an auth scheme, a URL scheme); when edits overlap, the
// union renders the plain placeholder instead, so a kept prefix can never be
// re-inserted over another detector's private span.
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
	edits, ok := collect(raw, field)
	if !ok {
		return "", reasonBudget, false
	}
	redacted := apply(field, edits)
	if kvResiduePattern.MatchString(redacted) {
		return "", reasonAmbiguous, true
	}
	return redacted, "", true
}

// collect gathers credential and path ranges on the normalized field.
// Credential discovery uses the raw source so removed controls cannot hide
// separators. Overlapping ranges are combined by the sweep.
func collect(raw, field string) ([]edit, bool) {
	var edits []edit
	add := func(e edit) bool {
		if len(edits) >= maxSweepSpans {
			return false
		}
		edits = append(edits, e)
		return true
	}
	for _, span := range normalizedCredentialSpans(raw, field) {
		if !add(edit{span.Start, span.End, redactedPlaceholder}) {
			return nil, false
		}
	}
	for _, loc := range kvSecretPattern.FindAllStringSubmatchIndex(field, -1) {
		// Audit's own non-token secret keys: keep key and separator, replace
		// only the value span (quoted JSON values consumed whole).
		if !add(edit{loc[8], loc[1], redactedPlaceholder}) {
			return nil, false
		}
	}
	for _, loc := range egressURLUserinfo.FindAllStringSubmatchIndex(field, -1) {
		// Egress-only URL schemes beyond the shared CLI families.
		if !add(edit{loc[2], loc[3], redactedPlaceholder}) {
			return nil, false
		}
	}
	for _, loc := range quotedPathPattern.FindAllStringSubmatchIndex(field, -1) {
		start, end := loc[2], loc[3]
		if start < 0 {
			start, end = loc[4], loc[5]
		}
		if !add(edit{start, end, redactedPlaceholder}) {
			return nil, false
		}
	}
	for _, loc := range absPathPattern.FindAllStringIndex(field, -1) {
		if !add(pathEdit(field, loc[0], loc[1])) {
			return nil, false
		}
	}
	for _, loc := range anyAbsPathPattern.FindAllStringSubmatchIndex(field, -1) {
		// Group 2 is the path; group 1 (a boundary byte) stays in the text.
		if !add(pathEdit(field, loc[4], loc[5])) {
			return nil, false
		}
	}
	for _, loc := range winPathPattern.FindAllStringIndex(field, -1) {
		if !add(pathEdit(field, loc[0], loc[1])) {
			return nil, false
		}
	}
	for _, loc := range tildePathPattern.FindAllStringIndex(field, -1) {
		if !add(pathEdit(field, loc[0], loc[1])) {
			return nil, false
		}
	}
	return edits, true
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
