package audit

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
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
	// generic short words cannot cause false-positive matches. Per-value
	// length and pattern count are capped to bound CPU on hostile inputs;
	// anything past a cap marks the redactor incomplete, and dynamic text
	// then fails closed instead of risking an uncovered excerpt.
	minVerbatimRunes = 12
	maxVerbatimTexts = 200
	maxVerbatimChars = 2000

	// maxRedactPasses bounds the redaction fixpoint loop. The cap keeps
	// pathological inputs bounded; a text that still changes when the cap is
	// hit fails closed: leftover copies cannot be proven covered.
	maxRedactPasses = 16

	// maxRedactSpans bounds the match ranges collected in one redaction pass
	// (patterns may self-overlap, so the count is not bounded by the input
	// length alone). Past the budget the pass stops and marks the redactor
	// incomplete: coverage cannot be proven, so dynamic text fails closed.
	maxRedactSpans = 1000

	markerTaskLimit = 64
	markerKeyLimit  = 120
)

// withheldText replaces dynamic text whenever the redactor cannot prove
// coverage of every private transcript: the text might quote an uncovered
// line, so rendering fails closed to this constant.
const withheldText = "[withheld: private transcript redaction coverage exceeded]"

// redactor removes verbatim occurrences of human replies and steering entries
// from audit text. Those transcripts are private to the Feishu/HITL channel
// and must never reach GitHub, even when a reviewer quotes them. Patterns
// always run on the full untruncated text: a length bound taken first would
// leave cut-off excerpts that no longer match. Inputs that cannot be covered
// by a pattern set the uncovered flag so dynamic text fails closed.
type redactor struct {
	patterns  []redaction
	uncovered bool
	// incomplete records whether the most recent redact or compose call
	// could not prove full coverage: the bounded pass cap ran out with
	// replacements still pending, a pattern matched with an identity
	// replacement (a transcript that literally is the placeholder), or a
	// composed sweep overflowed its span budget. Callers then fail closed
	// instead of publishing the result.
	incomplete bool
	// replCollides records whether any transcript pattern matches the
	// placeholder text a substitution emits. A composed sweep that applies a
	// transcript edit would then re-emit a verbatim transcript inside the
	// marker, so coverage cannot be proven and the caller must fail closed.
	replCollides bool
}

// redaction pairs a compiled pattern with its shape. Boundary-style
// patterns match the short private value alone; whole-token boundedness is
// checked in code against the runes adjacent to the match, so overlapping
// self-matches and delimiters shared with other matches are handled on the
// original text instead of by consuming boundary characters.
type redaction struct {
	pattern  *regexp.Regexp
	boundary bool
}

// newRedactor builds the verbatim patterns for a reply text and its steering
// entries. Whole texts and their individual lines are matched whitespace-
// flexibly, so a quoted line survives tab/multiple-space reformatting and
// spans of a multiline entry are caught as a block too. Flexibility mirrors
// exactly the separator set strings.Fields folds during normalization: any
// run of Unicode whitespace (NBSP, U+2028/2029, ideographic space, ...) —
// not just ASCII \s — plus erased controls, so a reply quoted back in its
// exact original formatting cannot slip past its own pattern.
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
	// The placeholder a substitution emits is itself text a transcript
	// pattern may match (a reply that literally is the marker, or a short
	// marker word inside it). Detect that once: composed redaction may never
	// apply a transcript edit whose replacement re-introduces a match.
	if colliding, _ := r.transcriptEdits(redactedPlaceholder); len(colliding) > 0 {
		r.replCollides = true
	}
	return r
}

// redactedPlaceholder is the marker every substitution emits.
const redactedPlaceholder = "[REDACTED]"

// redactionEdit marks one byte range of the normalized text that must be
// replaced by a placeholder. repl is the replacement for a standalone edit;
// whenever edits overlap, the union renders the plain placeholder instead, so
// a kept prefix (a credential key or an auth scheme) is never re-inserted
// over text a merged transcript edit proves private. A clip edit (clip set)
// replaces a clipped CLI diagnostic span with its safe diagnosis; when such
// an edit crosses a transcript or credential range, the withheld union
// renders the generic diagnosis constant instead — the merged range can no
// longer be attributed to one bounded diagnostic.
type redactionEdit struct {
	start, end int
	repl       string
	clip       bool
}

// redactionSep replaces the single spaces that normalization produced: on
// re-quoting, such a boundary may be any run of the Unicode whitespace
// strings.Fields folds (the class is exactly unicode.IsSpace — ASCII \s
// misses NBSP, Zs, Zl/Zp) or nothing at all, because stripControls deletes
// some of those runes (\v, \f, NEL) from the text patterns must match.
const redactionSep = `(?:[\t\n\v\f\r \p{Z}\x{0085}])*`

// stripInertControls drops control characters that stripControls deletes
// from rendered text, so a verbatim pattern never carries a rune its target
// text can no longer contain. Whitespace runes are kept: strings.Fields
// folds them into the single spaces that redactionSep re-generalizes.
func stripInertControls(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return r
		case r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f:
			return -1
		}
		return r
	}, text)
}

func (r *redactor) addText(text string, seen map[string]bool) {
	normalized := strings.Join(strings.Fields(stripInertControls(text)), " ")
	if normalized == "" || seen[normalized] {
		return
	}
	if len(normalized) > maxVerbatimChars || len(r.patterns) >= maxVerbatimTexts {
		// The text cannot be covered by a pattern, so it could surface
		// verbatim in rendered output: mark the redactor incomplete so
		// dynamic text fails closed instead of leaking an excerpt.
		r.uncovered = true
		return
	}
	seen[normalized] = true
	quoted := strings.ReplaceAll(regexp.QuoteMeta(normalized), " ", redactionSep)
	if len([]rune(normalized)) < minVerbatimRunes {
		// Short private values stay redacted, but anchored on token
		// boundaries: an embedded run inside a longer word never matches.
		// The boundary itself stays in the text; tokenBounded checks it.
		pattern, err := regexp.Compile(`(?:` + quoted + `)`)
		if err != nil {
			r.uncovered = true
			return
		}
		r.patterns = append(r.patterns, redaction{pattern: pattern, boundary: true})
		return
	}
	pattern, err := regexp.Compile(quoted)
	if err != nil {
		r.uncovered = true
		return
	}
	r.patterns = append(r.patterns, redaction{pattern: pattern})
}

// tokenBounded reports whether the match [s,e) sits on whole-token
// boundaries in text: the runes immediately before and after must be absent
// or outside [A-Za-z0-9_] (an ASCII check on bytes is exact — multibyte
// UTF-8 continuation bytes never fall in that class). An embedded run
// inside a longer word must not match.
func tokenBounded(text string, s, e int) bool {
	return !(s > 0 && isWordByte(text[s-1])) && !(e < len(text) && isWordByte(text[e]))
}

func isWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// coversAll reports whether every private transcript input produced a
// matching pattern; when false, dynamic text must be withheld.
func (r *redactor) coversAll() bool {
	return !r.uncovered
}

// redact applies the transcript patterns until the text stabilizes and
// reports whether coverage is proven: r.incomplete is set when the bounded
// pass cap or span budget ran out with matches still pending, or a pattern
// matched with an identity replacement (a transcript that literally is the
// placeholder), so the caller must fail closed instead of publishing the
// result. The outbound boundaries compose this pass with the credential
// rules in one coordinate sweep instead (see compose); redact remains the
// transcript-only transform the direct redaction tests pin.
//
// Each pass first collects the matches of every pattern as index ranges on
// the pass's input text — overlapping self-matches included, by advancing
// one byte past each match start — merges overlapping ranges, and emits one
// replacement per merged range. Spans record only the sensitive text, so
// delimiters between matches survive and a shorter match — a reply quoted
// inside a longer steering entry — can never rewrite the text a later
// match needs. A text still changing at the cap fails closed.
func (r *redactor) redact(text string) string {
	r.incomplete = false
	for pass := 0; pass < maxRedactPasses; pass++ {
		edits, ok := r.transcriptEdits(text)
		if !ok {
			r.incomplete = true
			return text
		}
		if len(edits) == 0 {
			return text
		}
		next := applyEdits(text, edits)
		if next == text {
			r.incomplete = true
			return text
		}
		text = next
	}
	r.incomplete = true
	return text
}

// transcriptEdits collects the verbatim-transcript match ranges on text as
// redactionEdits. The bool result reports whether the bounded span budget
// held; overflow marks the redactor incomplete so the caller fails closed:
// coverage cannot be proven, so dynamic text fails closed.
func (r *redactor) transcriptEdits(text string) ([]redactionEdit, bool) {
	var edits []redactionEdit
	for _, red := range r.patterns {
		// Advance one byte past each match start so a self-overlapping copy
		// ("red blue red" inside "red blue red blue red") is collected too;
		// each iteration yields exactly one match, so the scan stays linear
		// in the number of matches.
		for pos := 0; pos <= len(text); {
			loc := red.pattern.FindStringIndex(text[pos:])
			if loc == nil {
				break
			}
			s, e := pos+loc[0], pos+loc[1]
			if e <= s {
				pos = s + 1
				continue
			}
			pos = s + 1
			if red.boundary && !tokenBounded(text, s, e) {
				continue
			}
			if len(edits) >= maxRedactSpans {
				return nil, false
			}
			edits = append(edits, redactionEdit{s, e, redactedPlaceholder, false})
		}
	}
	return edits, true
}

// applyEdits substitutes the collected ranges in one left-to-right sweep.
// Overlapping edits collapse into a single replacement so an earlier
// substitution can never rewrite text another edit still needs: the plain
// placeholder keeps a merged transcript/credential union safe, and a union
// involving a clip span — a detection crossing the span boundary — renders
// the generic diagnosis constant instead, because the merged range can no
// longer be attributed to one bounded diagnostic. Ranges that merely touch
// keep their separating characters, so adjacent repeats and shared
// delimiters render as distinct placeholders.
func applyEdits(text string, edits []redactionEdit) string {
	if len(edits) == 0 {
		return text
	}
	// Leftmost first, and longest first among equals, so a merged range
	// covers the widest union.
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start < edits[j].start
		}
		return edits[i].end > edits[j].end
	})
	var b strings.Builder
	cursor := 0
	cur := edits[0]
	emit := func(ed redactionEdit) {
		b.WriteString(text[cursor:ed.start])
		b.WriteString(ed.repl)
		cursor = ed.end
	}
	for _, next := range edits[1:] {
		if next.start < cur.end {
			// Overlapping coverage: replace the union once so a kept prefix
			// cannot survive inside it. A clip span in the union costs the
			// span's own diagnosis (it may quote only bounded public shapes):
			// the generic constant keeps the actionable clip note instead.
			if next.end > cur.end {
				cur.end = next.end
			}
			cur.clip = cur.clip || next.clip
			cur.repl = redactedPlaceholder
			if cur.clip {
				cur.repl = safeCLIDiagnosis("")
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

var (
	// GitHub OAuth tokens (ghp_/gho_/ghu_/ghs_/ghr_) and fine-grained PATs,
	// including suffixes containing underscores.
	auditTokenPattern = regexp.MustCompile(`(?:gh[pousr]|github_pat)_[A-Za-z0-9_]+`)
	// Bearer/basic/token authorization material, short values included. The
	// separator is Unicode-aware: quote() renders Unicode spacing (NBSP,
	// ideographic space, …) instead of folding it, so an ASCII \s would let
	// "Bearer<NBSP><value>" slip through unredacted. The class is exactly the
	// whitespace set strings.Fields folds (see redactionSep).
	auditAuthPattern = regexp.MustCompile(`(?i)\b(bearer|basic|token)[\s\p{Z}\x{0085}]+[A-Za-z0-9._~+/=-]+`)
	// URL-embedded credentials (https://user:pass@host). The scheme set and
	// userinfo shapes mirror the producer's source-masking contract: typed CLI
	// evidence reaches this sweep as the UNMODIFIED retained stderr (the
	// producer's config.Proxy.RedactURLCredentials runs only on its string
	// path), so this rule must cover every userinfo form internal/config's
	// proxy rule masks — http/https/socks5/socks5h — plus the egress-only
	// ssh/git schemes, and credential-only userinfo (socks5://token@host)
	// alongside user:password. A path, query, or fragment between the scheme
	// and the @ never matches (the userinfo classes exclude /?#"<>), so safe
	// URL suffixes, query strings, and repo refs stay intact.
	auditURLCredentialPattern = regexp.MustCompile(`(?i)((?:https?|ssh|git|socks5h?)://)(?:[^\s:@/]+:[^\s@/]+|[^\s:?#"<>/]+)@`)
	// key=value / key: value secret assignments, quoted values included; the
	// assignment separator is Unicode-aware for the same reason as above. The
	// key may carry a closing quote — embedded JSON diagnostics write
	// "password": — and a double-quoted value may contain JSON-style escapes
	// (\" and \\), so the whole value is consumed to its true closing quote
	// instead of stranding fragments at the first escaped quote.
	auditKVSecretPattern = regexp.MustCompile(`(?i)\b(api[-_]?key|secret|password|passwd|passphrase|token|access[-_]?token|auth[-_]?token|client[-_]?secret|private[-_]?key|credentials?)\b("?)((?:[\s\p{Z}\x{0085}]*[:=][\s\p{Z}\x{0085}]*))("(?:[^"\\]|\\.)*"|'[^']*'|[^\s,;'")\]]+)`)
	// A sensitive key still introducing a quoted value after redaction: the
	// secret pattern consumes complete quoted values or none of them, so a
	// surviving key+separator+quote shape means an ambiguous value whose
	// extent could not be proven (an unterminated string, an exotic escape)
	// and the text must fail closed rather than risk leftover fragments.
	auditKVResiduePattern = regexp.MustCompile(`(?i)\b(api[-_]?key|secret|password|passwd|passphrase|token|access[-_]?token|auth[-_]?token|client[-_]?secret|private[-_]?key|credentials?)\b"?(?:[\s\p{Z}\x{0085}]*[:=][\s\p{Z}\x{0085}]*)['"]`)
	// Sensitive local absolute paths: homes, temp, system, container and
	// workspace roots; repo-relative references are preserved.
	auditAbsPathPattern = regexp.MustCompile(`(?i)/(?:home|users|user|root|tmp|temp|var|private|mnt|media|srv|opt|etc|data|usr|library|logs|config|run|app|apps|workspace|workspaces|builds?|deploys?|services?|downloads?)/[^\s"'<>()\[\]{};,]+`)
	// Nonstandard absolute POSIX paths (two or more segments) anchored on a
	// token boundary, so URLs, dates, emails and repo-relative references
	// stay intact.
	auditAnyAbsPathPattern = regexp.MustCompile(`(^|[^\w/@~.-])((?:/[A-Za-z0-9._-]*[A-Za-z0-9_-]){2,})`)
	// Windows absolute paths under any drive letter.
	auditWinPathPattern = regexp.MustCompile(`(?i)[a-z]:\\[^\s"'<>()\[\]{};,]+`)
	// Home-relative paths.
	auditTildePathPattern = regexp.MustCompile(`~/[^\s"'<>()\[\]{};,]+`)
)

// redactSecrets strips credential-shaped material: key/value secret
// assignments, GitHub tokens, bearer and basic auth values, URL userinfo,
// and local absolute paths — known sensitive roots plus any nonstandard
// multi-segment absolute path at a token boundary. Repo-relative file
// references are left intact. The order matters: the key/value rule runs
// first so a complete quoted JSON credential is consumed in one piece
// before the token/auth/URL rules mutate its interior — the URL userinfo
// class allows '"' and can shift the JSON string boundaries the quoted-value
// scan relies on — and before the path rules so a secret value that is
// itself a path disappears whole.
func redactSecrets(text string) string {
	text = redactKVSecrets(text)
	text = auditTokenPattern.ReplaceAllString(text, "[REDACTED]")
	text = auditAuthPattern.ReplaceAllString(text, "$1 [REDACTED]")
	text = auditURLCredentialPattern.ReplaceAllString(text, "$1[REDACTED]@")
	text = auditAbsPathPattern.ReplaceAllStringFunc(text, redactPath)
	text = auditAnyAbsPathPattern.ReplaceAllString(text, "$1[REDACTED]")
	text = auditWinPathPattern.ReplaceAllStringFunc(text, redactPath)
	text = auditTildePathPattern.ReplaceAllStringFunc(text, redactPath)
	return text
}

// kvValueTerminator reports whether r ends an unquoted credential value:
// the ASCII whitespace and delimiters the value class excludes, plus the
// JSON closing brace that ends an embedded object value. Unicode whitespace
// is deliberately not a terminator — the unquoted class consumes it, so a
// value glued to material across an NBSP is one credential token for the
// same reason.
func kvValueTerminator(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', ' ', ',', ';', '\'', '"', ')', '}':
		return true
	}
	return false
}

// kvValueTerminatorAt reports whether the rune at byte offset k ends an
// unquoted credential value.
func kvValueTerminatorAt(text string, k int) bool {
	r, _ := utf8.DecodeRuneInString(text[k:])
	return kvValueTerminator(r)
}

// redactKVSecrets applies the key/value credential rule. A value that is
// exactly the placeholder, closed by its bracket and followed by a real
// lexical terminator — end of text, whitespace, or a delimiter — is left
// untouched, so rendering pipelines may run the secret rules twice (a
// sanitized cause is re-quoted downstream) without shredding the marker.
// The bracket is only a terminator when nothing credential-shaped follows:
// an unquoted value ends at the first excluded delimiter, so when that
// delimiter is ']' the credential continues behind it — a crafted
// "token=[REDACTED]secretSuffix", a live value truncated by the bracket
// ("password=github_pat_X]secretTail"), or the doubled-bracket residue the
// truncated form leaves on re-rendering. The consumed range is then extended
// over the bracket run and the glued continuation, emitting one placeholder,
// so no suffix survives; a single trailing sentence period is kept,
// mirroring redactPath. Complete quoted values are consumed by the same
// pass, and this rule runs before the token/auth/URL rules so those can
// never mutate quote characters first and shift the string boundaries the
// quoted-value scan relies on.
func redactKVSecrets(text string) string {
	const redacted = "[REDACTED"
	var b strings.Builder
	cursor := 0
	for pos := 0; pos <= len(text); {
		loc := auditKVSecretPattern.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		s, e := pos+loc[0], pos+loc[1]
		b.WriteString(text[cursor:s])
		vs, ve := pos+loc[8], pos+loc[9]
		verbatim := false
		if e < len(text) && text[e] == ']' {
			// The value group ends at the first ']' (the unquoted class cannot
			// consume it, and the quoted alternatives end at a quote); the
			// credential may continue behind the bracket run.
			k := e
			for k < len(text) && text[k] == ']' {
				k++
			}
			if k < len(text) && !kvValueTerminatorAt(text, k) {
				// Glued continuation: consume the brackets and the rest of the
				// credential token so no suffix survives behind them. Brackets
				// inside the continuation stay consumed material.
				for k < len(text) {
					r, size := utf8.DecodeRuneInString(text[k:])
					if r != ']' && kvValueTerminator(r) {
						break
					}
					k += size
				}
				if k > ve && text[k-1] == '.' {
					// Keep a sentence period, mirroring redactPath.
					k--
				}
				e = k
			} else if text[vs:ve] == redacted {
				// Exactly the placeholder, lexically terminated: keep it verbatim
				// so re-quoted causes stay intact.
				verbatim = true
			}
		}
		if verbatim {
			b.WriteString(text[s:e])
		} else {
			b.WriteString(text[s:vs])
			b.WriteString("[REDACTED]")
		}
		cursor = e
		pos = e
	}
	b.WriteString(text[cursor:])
	return b.String()
}

// secretEdits discovers credential-shaped coverage on the original
// normalized text as redactionEdits: key/value secret assignments (including
// the bracket-continuation and exact-placeholder idempotence rules, mirrored
// byte for byte from redactKVSecrets), GitHub tokens, bearer/basic auth
// values, URL userinfo, and local absolute paths. Every rule scans the same
// unmodified text — no rule's substitution can destroy another rule's or a
// transcript's match evidence, and overlapping discoveries are merged by
// applyEdits before anything is replaced. A shape that would only become
// credential- or path-like after another rule's substitution is therefore
// not re-scanned; substitutions emit the placeholder and never re-open
// coverage. The key and separator of a key/value assignment, the auth
// scheme word, the URL scheme, and a trailing sentence period stay in the
// text as kept public context exactly like the sequential rules kept them;
// a merged union renders the plain placeholder instead. The bool result
// reports whether the shared span budget held; overflow fails closed.
func secretEdits(text string, budget int) ([]redactionEdit, bool) {
	edits := make([]redactionEdit, 0, 4)
	full := func() bool { return len(edits) >= budget }
	// Key/value secret assignments: only the value range is replaced. The
	// bracket-continuation scan and the exact-placeholder skip mirror
	// redactKVSecrets so both entry points stay behaviorally identical.
	for pos := 0; pos <= len(text); {
		loc := auditKVSecretPattern.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		e := pos + loc[1]
		vs, ve := pos+loc[8], pos+loc[9]
		verbatim := false
		end := e
		if e < len(text) && text[e] == ']' {
			k := e
			for k < len(text) && text[k] == ']' {
				k++
			}
			if k < len(text) && !kvValueTerminatorAt(text, k) {
				// Glued continuation: consume the brackets and the rest of
				// the credential token so no suffix survives behind them.
				for k < len(text) {
					rr, size := utf8.DecodeRuneInString(text[k:])
					if rr != ']' && kvValueTerminator(rr) {
						break
					}
					k += size
				}
				if k > ve && text[k-1] == '.' {
					k-- // keep a sentence period, mirroring redactPath
				}
				end = k
			} else if text[vs:ve] == "[REDACTED" {
				// Exactly the placeholder, lexically terminated: keep it
				// verbatim so re-quoted causes stay intact.
				verbatim = true
			}
		}
		if !verbatim {
			if full() {
				return nil, false
			}
			edits = append(edits, redactionEdit{vs, end, redactedPlaceholder, false})
		}
		pos = e
	}
	// GitHub tokens.
	for _, loc := range auditTokenPattern.FindAllStringIndex(text, -1) {
		if full() {
			return nil, false
		}
		edits = append(edits, redactionEdit{loc[0], loc[1], redactedPlaceholder, false})
	}
	// Bearer/basic/token values: the edit starts behind the kept scheme word
	// and replaces the separator run plus value with a single normalized
	// space and the placeholder, matching the sequential rule's output byte
	// for byte.
	for _, loc := range auditAuthPattern.FindAllStringSubmatchIndex(text, -1) {
		if full() {
			return nil, false
		}
		edits = append(edits, redactionEdit{loc[3], loc[1], " [REDACTED]", false})
	}
	// URL userinfo (user:password or credential-only): the scheme and the
	// trailing @ stay in the text. Group 1 is still the scheme and the match
	// still ends at the @, so the edit replaces exactly the userinfo run.
	for _, loc := range auditURLCredentialPattern.FindAllStringSubmatchIndex(text, -1) {
		if full() {
			return nil, false
		}
		edits = append(edits, redactionEdit{loc[3], loc[1] - 1, redactedPlaceholder, false})
	}
	// Absolute paths: a trailing sentence period the greedy match swallowed
	// stays in the text, mirroring redactPath.
	for _, re := range []*regexp.Regexp{auditAbsPathPattern, auditWinPathPattern, auditTildePathPattern} {
		for _, loc := range re.FindAllStringIndex(text, -1) {
			if full() {
				return nil, false
			}
			end := loc[1]
			if strings.HasSuffix(text[loc[0]:loc[1]], ".") {
				end--
			}
			edits = append(edits, redactionEdit{loc[0], end, redactedPlaceholder, false})
		}
	}
	// Nonstandard absolute POSIX paths: only the path group is replaced, the
	// preceding character stays in the text like the sequential rule kept it.
	for _, loc := range auditAnyAbsPathPattern.FindAllStringSubmatchIndex(text, -1) {
		if full() {
			return nil, false
		}
		edits = append(edits, redactionEdit{loc[4], loc[5], redactedPlaceholder, false})
	}
	return edits, true
}

// compose discovers transcript and credential coverage on one normalized
// field and applies every substitution — including the caller's clip span
// edits (see clipSpanEdits) — in a single merged sweep. All scans run on the
// same unmodified text and their ranges are combined before anything is
// replaced — sequencing the passes would let one transform destroy the
// other's match evidence: a private reply that is itself a credential label
// erases the key the credential rule needs and strands the value, a
// credential value inside a longer private transcript erases the head of the
// transcript match and strands its tail, and a clip span rewritten first
// would break a transcript match straddling the span boundary and publish
// the surviving prefix or suffix verbatim. Detections fully inside a clip
// span are dropped — the span's safe diagnosis replaces them together with
// the whole clipped diagnostic — while a detection crossing the boundary
// merges with the span into one withheld union. The redactor is marked
// incomplete — the caller then fails closed — when any scan overflows its
// bounded span budget, or when a transcript pattern would match the
// placeholder a substitution emits, so coverage of every published byte
// stays proven.
func (r *redactor) compose(text string, clips []redactionEdit) string {
	r.incomplete = false
	transcripts, ok := r.transcriptEdits(text)
	if !ok {
		r.incomplete = true
		return text
	}
	secrets, ok := secretEdits(text, maxRedactSpans-len(transcripts))
	if !ok {
		r.incomplete = true
		return text
	}
	if len(transcripts) > 0 && r.replCollides {
		// A substitution would re-emit a transcript match verbatim inside
		// the placeholder, so coverage cannot be proven.
		r.incomplete = true
		return text
	}
	if len(clips) > maxRedactSpans-len(transcripts)-len(secrets) {
		r.incomplete = true
		return text
	}
	edits := make([]redactionEdit, 0, len(transcripts)+len(secrets)+len(clips))
	edits = append(edits, clips...)
	for _, ed := range transcripts {
		if !insideClipSpan(ed, clips) {
			edits = append(edits, ed)
		}
	}
	for _, ed := range secrets {
		if !insideClipSpan(ed, clips) {
			edits = append(edits, ed)
		}
	}
	return applyEdits(text, edits)
}

// insideClipSpan reports whether ed lies entirely within one clip span: the
// span's replacement removes the whole clipped diagnostic, so such a
// detection goes with it and the span can keep its status/reason diagnosis.
// A detection crossing the boundary stays — applyEdits merges it into a
// withheld union — because its uncovered remainder still needs coverage.
func insideClipSpan(ed redactionEdit, clips []redactionEdit) bool {
	for _, c := range clips {
		if ed.start >= c.start && ed.end <= c.end {
			return true
		}
	}
	return false
}

// kvSecretResidue reports whether, after redaction, a sensitive key still
// introduces a quoted value. Only redaction failure can leave that shape (a
// proven-complete consumption removes the quote), so it marks ambiguous
// secret fragments and the caller must fail closed.
func kvSecretResidue(text string) bool {
	return auditKVResiduePattern.MatchString(text)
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

// stripControls removes control characters (DEL, the C1 range, and C0
// except the whitespace controls) so no terminal escape or invisible control
// can ride into a comment body or a log line. Carriage returns fold to
// newlines like other whitespace — CRLF collapses to a single newline — so
// redaction patterns still match across folded line breaks.
func stripControls(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\r':
			return '\n'
		case r == '\n' || r == '\t':
			return r
		case r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f:
			return -1
		}
		return r
	}, text)
}

// clipSpanEdits discovers the attributable clip spans on the normalized text
// as redactionEdits — the cliClipSpanPattern locations — whose replacement is
// the span's safe source/status diagnosis: every clipped (potentially
// private) byte goes, while the recognizable shape and the exit status or
// interrupt cause survive. A diagnosis that would itself reproduce a private
// transcript match — a reply crafted to overlap the surviving shape, which
// the merged sweep cannot see inside an emitted replacement — has that
// overlap redacted inside the diagnosis, or degrades to the generic constant
// when even that form could re-emit a transcript (a reply matching the
// placeholder). The bool result reports whether every clip signal in text is
// attributable to a discovered span; it is decided by rebuilding the text
// with the spans replaced (never published) and re-running the clip-signal
// check: a signal surviving outside any recognizable span — a multi-line
// composite, an ellipsis before the shape — must fail the caller closed to
// the whole-text diagnosis, because the stranded fragment may quote private
// task text.
func (r *redactor) clipSpanEdits(text string) (clips []redactionEdit, attributed bool) {
	if !clippedCLIDiagnostic(text) {
		return nil, true
	}
	for _, loc := range cliClipSpanPattern.FindAllStringIndex(text, -1) {
		repl := safeCLIDiagnosis(foldLine(text[loc[0]:loc[1]]))
		if matches, ok := r.transcriptEdits(repl); len(matches) > 0 || !ok {
			if ok && !r.replCollides {
				repl = applyEdits(repl, matches)
			} else {
				repl = safeCLIDiagnosis("")
			}
		}
		clips = append(clips, redactionEdit{start: loc[0], end: loc[1], repl: repl, clip: true})
	}
	return clips, !clippedCLIDiagnostic(applyEdits(text, clips))
}

// quote prepares one untrusted string for the comment body. Control
// characters are dropped first, then every downstream transform — clip span
// discovery, transcript and credential coverage — runs as redactionEdits on
// the one normalized text and is applied as a single merged sweep, so no
// transform can destroy another's match evidence (a transcript straddling a
// clip span boundary stays provable). A copied or persisted CLI diagnostic
// that the producer source-redacted (the masking placeholder inside a
// recognizable shape) fails closed to the source/status/context diagnosis —
// its masked region may hide the middle of a private transcript — and an
// unattributable clip signal fails closed to the whole-text diagnosis, an
// uncoverable transcript set or an unproven sweep fails closed to a
// constant, and a clipped diagnostic keeps its safe source/status diagnosis
// while harmless surrounding text survives. Hostile markup and mentions are
// escaped and the result is rune-bounded. Normal short diagnostics — clipped
// or not — keep their useful text.
func quote(r *redactor, text string, limit int) string {
	normalized := stripControls(text)
	if cliSourceRedactionSuspect(normalized) {
		return bound(r.suspectDiagnosis(normalized), limit)
	}
	clips, attributed := r.clipSpanEdits(normalized)
	if !attributed {
		return bound(r.clipDiagnosis(normalized), limit)
	}
	if !r.coversAll() {
		return bound(withheldText, limit)
	}
	redacted := r.compose(normalized, clips)
	if r.incomplete || kvSecretResidue(redacted) {
		return bound(withheldText, limit)
	}
	return bound(escapeMarkdown(redacted), limit)
}

// metadataDiagnosis collapses whole text to the fixed source/status/context
// stand-in rendered by diagnosis(folded), composed against the transcript and
// credential patterns: an overlap there is exactly the ambiguous interaction
// collapsing cannot attribute, and a surviving prefix must never become the
// only unredacted copy of a private range. When the envelope cannot prove
// coverage or the composition fails, the diagnosis degrades to diagnosis("")
// — the generic constant, carrying no text derived from the original at all.
func (r *redactor) metadataDiagnosis(text string, diagnosis func(folded string) string) string {
	folded := foldLine(text)
	if !r.coversAll() {
		return diagnosis("")
	}
	if redacted := r.compose(diagnosis(folded), nil); !r.incomplete {
		return redacted
	}
	return diagnosis("")
}

// clipDiagnosis renders the fail-closed stand-in for an unattributable
// clipped GitHub CLI composite: the whole text collapses to the safe
// source/status diagnosis.
func (r *redactor) clipDiagnosis(text string) string {
	return r.metadataDiagnosis(text, safeCLIDiagnosis)
}

// suspectDiagnosis renders the fail-closed stand-in for a source-redacted
// CLI diagnostic whose original evidence is unavailable: the whole text
// collapses to the fixed source/status/context diagnosis plus the
// source-redaction withhold marker.
func (r *redactor) suspectDiagnosis(text string) string {
	return r.metadataDiagnosis(text, safeSuspectDiagnosis)
}

// SanitizePrompt prepares one untrusted attention prompt for a public HITL
// comment body through exactly the publisher's quoting pipeline: control
// characters are dropped, verbatim private transcripts are removed against
// the same task's reply and steering texts, credential-shaped material and
// local paths are redacted, hostile markup and mentions are escaped, and the
// result is rune-bounded. The meaningful reason stays readable; only what
// the audit side channel itself would never post is removed. Clipped GitHub
// CLI diagnostics — however embedded — collapse to the safe diagnosis, and
// when the private transcripts cannot be covered by a bounded pattern set it
// fails closed to the standard withheld constant, so a user-facing prompt
// can never leak more than an audit comment would.
func SanitizePrompt(text, reply string, steering []string) string {
	return quote(newRedactor(reply, steering), text, causeLimit)
}

// GitHub CLI diagnostic shapes, kept in sync with internal/github's
// commandError / cliInterruptedError formatting. New CLI errors embed the
// explicit cliClipIndicator at the clip point; legacy diagnostics only carry
// the truncation ellipsis. Both signals are plain text embedded in the error
// string itself, so detection stays position-independent: it survives fmt
// wrapping, errors.Join, whitespace folding, and persistence through
// attention prompts and reconcile reasons, including diagnostics stored
// before this boundary existed.
const (
	cliExitShape        = "GitHub CLI exited with status "
	cliInterruptedShape = "GitHub CLI interrupted: "
	cliClipSuffix       = "..."
	cliClipIndicator    = "[clipped]"
)

// withholdMarker is the explicit withhold signal embedded in the safe
// diagnosis of a clipped CLI diagnostic: the clipped remainder may quote
// private task text, so nothing verbatim survives the boundary.
const withholdMarker = "[withheld: clipped GitHub CLI output may quote private context]"

// sourceWithholdMarker is the explicit withhold signal for a source-redacted
// CLI diagnostic rendered without its original evidence: the producer masked
// credential material irreversibly, so the masked remainder may hide the
// middle of a private transcript that can no longer be matched.
const sourceWithholdMarker = "[withheld: source-redacted GitHub CLI output may quote private context]"

var (
	cliExitStatusPattern = regexp.MustCompile(regexp.QuoteMeta(cliExitShape) + `(\d+)`)
	// The interrupted cause is daemon-generated ("context deadline
	// exceeded" / "context canceled"), so it is allowlisted verbatim and can
	// safely survive the withhold.
	cliInterruptCausePattern = regexp.MustCompile(regexp.QuoteMeta(cliInterruptedShape) + `(context (?:deadline exceeded|canceled))`)
	// cliClipSpanPattern matches one embedded clipped GitHub CLI diagnostic,
	// from its recognizable shape through its clip signal — the explicit
	// indicator new errors embed, or the legacy truncation ellipsis. The
	// shape anchors the match and the lazy detail run ends at the first clip
	// signal, so only the diagnostic itself is replaced and surrounding
	// public text stays intact. Line-bounded: multi-line copies fail closed
	// through the whole-text fallback below.
	cliClipSpanPattern = regexp.MustCompile(`(?:` + regexp.QuoteMeta(cliExitShape) + `\d+:|` + regexp.QuoteMeta(cliInterruptedShape) + `context (?:deadline exceeded|canceled):)[^\n]*?(?:\.\.\. ` + regexp.QuoteMeta(cliClipIndicator) + `|\.\.\.)`)
)

// foldLine strips control characters and folds whitespace so clip detection
// sees text exactly the way log lines and single-line causes render it.
func foldLine(text string) string {
	return singleLine(stripControls(text))
}

// cliSourceRedactionSuspect reports whether text embeds a GitHub CLI
// diagnostic that the producer already irreversibly masked: a recognizable
// CLI shape carrying the masking placeholder the adapter's credential rules
// emit ([REDACTED], kept in sync with internal/github's sanitizeCLIError —
// every source masking path, legacy or current, substitutes it). The masked
// region can sit in the middle of a private transcript, whose remainder no
// pattern can then match; without the typed failure's original evidence the
// field's coverage is unprovable, so consumers fail closed to the
// source/status/context diagnosis. String-only copies — persisted prompts,
// joined composites, legacy stored diagnostics — all arrive here; the typed
// evidence path restores the unmodified field before this check can fire.
func cliSourceRedactionSuspect(text string) bool {
	folded := foldLine(text)
	if !strings.Contains(folded, cliExitShape) && !strings.Contains(folded, cliInterruptedShape) {
		return false
	}
	return strings.Contains(folded, redactedPlaceholder)
}

// safeSuspectDiagnosis mirrors safeCLIDiagnosis for source-redacted CLI
// diagnostics: the recognizable source, exit status or context cause, and an
// explicit withhold marker — never the masked remainder. folded must already
// be whitespace-folded.
func safeSuspectDiagnosis(folded string) string {
	if status := cliExitStatusPattern.FindStringSubmatch(folded); status != nil {
		return cliExitShape + status[1] + ": " + sourceWithholdMarker
	}
	if cause := cliInterruptCausePattern.FindStringSubmatch(folded); cause != nil {
		return cliInterruptedShape + cause[1] + ": " + sourceWithholdMarker
	}
	return "GitHub CLI diagnostic source-redacted: " + sourceWithholdMarker
}

// clippedCLIDiagnostic reports whether text embeds a GitHub CLI summary
// whose stderr was truncated: a recognizable CLI shape carrying either the
// explicit truncation indicator new errors embed at the clip point, or the
// legacy ellipsis. Both signals are searched anywhere in the folded text, so
// errors.Join, suffix wrappers, and persisted prompts are covered — a CLI
// diagnostic clipped into a longer composite must not leak its stranded
// prefix. Position-independence is deliberately conservative: a genuine CLI
// summary that merely carries an ellipsis-looking span is withheld too,
// rather than risk attributing the ellipsis to the wrong segment.
func clippedCLIDiagnostic(text string) bool {
	folded := foldLine(text)
	if !strings.Contains(folded, cliExitShape) && !strings.Contains(folded, cliInterruptedShape) {
		return false
	}
	return strings.Contains(folded, cliClipIndicator) || strings.Contains(folded, cliClipSuffix)
}

// safeCLIDiagnosis renders the actionable stand-in for a clipped GitHub CLI
// diagnostic: the recognizable source, exit status or context cause, and an
// explicit withhold marker — never the clipped (potentially private)
// remainder. folded must already be whitespace-folded.
func safeCLIDiagnosis(folded string) string {
	if status := cliExitStatusPattern.FindStringSubmatch(folded); status != nil {
		return cliExitShape + status[1] + ": " + withholdMarker
	}
	if cause := cliInterruptCausePattern.FindStringSubmatch(folded); cause != nil {
		return cliInterruptedShape + cause[1] + ": " + withholdMarker
	}
	return "GitHub CLI diagnostic clipped: " + withholdMarker
}

// composeTypedCLICause renders one typed GitHub CLI failure at the output
// boundary through the producer contract (internal/github/diagnostic.go):
// the fixed source/status/context metadata stays verbatim while the
// transcript and credential composition runs over the privately retained
// UNMODIFIED original evidence — the masking the producer applied to its
// Error() string never reaches this sweep, so a private transcript quoted in
// the child's stderr matches again and is redacted whole. Unproven coverage
// (an exhausted budget, an unattributable nested clip) fails closed to the
// source/status/context diagnosis. Incomplete evidence — the producer stores
// none for a truncated stderr — declines the typed path, leaving the string
// boundary's own clip and suspect rules in charge.
func composeTypedCLICause(r *redactor, err error) (string, bool) {
	return github.ComposeCLIDiagnostic(err, func(ev github.CLIDiagnostic) string {
		if !ev.Complete {
			return ""
		}
		normalized := stripControls(ev.Original)
		clips, attributed := r.clipSpanEdits(normalized)
		if !attributed {
			return safeSuspectDiagnosis(foldLine(err.Error()))
		}
		redacted := r.compose(normalized, clips)
		if r.incomplete || kvSecretResidue(redacted) {
			return safeSuspectDiagnosis(foldLine(err.Error()))
		}
		return ev.Source() + redacted
	})
}

// sanitizeCause folds an error into a single-line, redacted, bounded summary
// safe for both the warning log and the GitHub body. A typed GitHub CLI
// failure with complete original evidence composes over that evidence via
// the producer contract (composeTypedCLICause), so source-side masking never
// destroys transcript coverage. Otherwise transcript, credential, and clip
// span coverage is discovered on the normalized error text and applied as
// one merged sweep before the length bound — truncating first would strand
// cut-off excerpts no pattern can match — and when redaction coverage cannot
// be proven (an uncoverable transcript, an exhausted span budget, or an
// ambiguous credential fragment) it fails closed to a constant. A clipped
// GitHub CLI diagnostic collapses to its safe source/status diagnosis,
// surgically when the clip signal is attributable to a bounded span and to
// the whole text otherwise; a source-redacted CLI diagnostic without typed
// evidence collapses to the source/status/context diagnosis; joined
// composites keep their non-CLI segments, redacted like everything else. It
// never returns a bare exit code without an actionable diagnosis.
func sanitizeCause(r *redactor, err error) string {
	if err == nil {
		return ""
	}
	if !r.coversAll() {
		return bound(withheldText, causeLimit)
	}
	if text, ok := composeTypedCLICause(r, err); ok {
		return bound(text, causeLimit)
	}
	text := logField(err.Error())
	if cliSourceRedactionSuspect(text) {
		return bound(r.suspectDiagnosis(text), causeLimit)
	}
	clips, attributed := r.clipSpanEdits(text)
	if !attributed {
		return bound(r.clipDiagnosis(text), causeLimit)
	}
	redacted := r.compose(text, clips)
	if r.incomplete || kvSecretResidue(redacted) {
		return bound(withheldText, causeLimit)
	}
	return bound(redacted, causeLimit)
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
