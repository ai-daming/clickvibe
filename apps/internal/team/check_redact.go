package team

// Archive-boundary credential redaction for project checks (#642). The check
// subprocess environment is isolated in check_env.go; this file keeps
// credentials out of the archived stream. The claim-scoped path and claim key
// become [claim]; known credential environment values and credential-shaped
// tokens become [redacted]. Every other byte is kept exactly, including
// across arbitrary Write chunk boundaries and long output, so a split secret
// can never leak into a live fragment or the final original. The returned
// stdout/stderr contract is unchanged.

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// checkSecret is one exact byte string the archive redactor replaces.
type checkSecret struct {
	old  []byte
	repl []byte
}

// checkArchiveSecrets lists the exact credential values that must never reach
// a check evidence original: the claim directory path and its key (the
// directory name is the claim credential), and the values of configured
// credential environment variables (CV_* / CLICKVIBE_* plus the filtered
// credential variables). Very short control values such as "0" or "1" are
// not treated as secrets for non-CV variables so ordinary output is preserved.
func checkArchiveSecrets(t *team) []checkSecret {
	var claimDir, key string
	if t != nil {
		claimDir, key = t.dir, t.job.Claim
	}
	return archiveSecretsFor(claimDir, key)
}

// archiveSecretsFor lists the claim-scoped secrets of one claim directory —
// its path and realpath, and its key (the directory name is the claim
// credential) — plus the credential environment values. It backs both the
// live team's archive boundary and the recovery paths that scrub a claim
// no live team owns.
func archiveSecretsFor(claimDir, key string) []checkSecret {
	byValue := map[string]string{}
	add := func(v, repl string) {
		if v == "" {
			return
		}
		if _, ok := byValue[v]; !ok {
			byValue[v] = repl
		}
	}
	if claimDir != "" {
		add(claimDir, "[claim]")
		if real, err := filepath.EvalSymlinks(claimDir); err == nil && real != claimDir {
			add(real, "[claim]")
		}
	}
	if key != "" {
		add(key, "[claim]")
	}
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || len(v) < 4 {
			continue
		}
		if strings.HasPrefix(k, "CV_") || strings.HasPrefix(k, "CLICKVIBE_") || checkCredentialEnv(k) {
			add(v, "[redacted]")
		}
	}
	out := make([]checkSecret, 0, len(byValue))
	for v, repl := range byValue {
		out = append(out, checkSecret{old: []byte(v), repl: []byte(repl)})
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].old) != len(out[j].old) {
			return len(out[i].old) > len(out[j].old)
		}
		return string(out[i].old) < string(out[j].old)
	})
	return out
}

// checkRedactor is the streaming pipeline: exact credentials are replaced
// first, then credential-shaped patterns and standalone token prefixes.
type checkRedactor struct {
	exact   *checkExactRedactor
	pattern *checkPatternRedactor
}

func newCheckRedactor(t *team, emit func([]byte)) *checkRedactor {
	p := &checkPatternRedactor{out: emit}
	e := newCheckExactRedactor(checkArchiveSecrets(t), p.Write)
	return &checkRedactor{exact: e, pattern: p}
}

func (r *checkRedactor) Write(p []byte) {
	r.exact.Write(p)
}

func (r *checkRedactor) Flush() {
	r.exact.Flush()
	r.pattern.Flush()
}

// archiveScrubText applies the archive-boundary exact replacements to an
// in-memory text body: the claim-scoped path and its realpath, the standalone
// claim key and configured credential environment values — the same rules the
// check archive stream uses, so every producer shares one boundary. Each
// value is also replaced in its JSON-escaped forms (escaped slash and unicode
// escapes), so a value embedded inside a JSON-encoded string is scrubbed too.
func (t *team) archiveScrubText(s string) string {
	return scrubTextWith(checkArchiveSecrets(t))(s)
}

// scrubTextWith binds one exact-secret list into a text scrubber: each
// value is replaced plainly and in its JSON-escaped forms, so a value
// embedded inside a JSON-encoded string is scrubbed too.
func scrubTextWith(secrets []checkSecret) func(string) string {
	return func(s string) string {
		for _, sec := range secrets {
			old := string(sec.old)
			s = replaceScrubbed(s, old, string(sec.repl))
			for _, esc := range jsonEscapes(old) {
				s = replaceScrubbed(s, esc, string(sec.repl))
			}
		}
		return s
	}
}

// replaceScrubbed replaces every standalone occurrence of old with repl.
// An occurrence is standalone when the bytes on both sides are not word
// characters — the token shape a credential value actually travels in. A
// bare substring replace would corrupt ordinary facts: a configured value
// such as a runner's own env word ("recover") is a substring of plain
// prose ("recovered"), and replacing it mangles the recovery gap it was
// meant to protect. A credential embedded mid-word is not a leak of the
// value as its own token, which is what the boundary exists to keep out.
func replaceScrubbed(s, old, repl string) string {
	if old == "" {
		return s
	}
	var b strings.Builder
	copied := 0
	scan := 0
	for {
		i := strings.Index(s[scan:], old)
		if i < 0 {
			break
		}
		i += scan
		end := i + len(old)
		if (i == 0 || !isCheckWord(s[i-1])) && (end == len(s) || !isCheckWord(s[end])) {
			b.WriteString(s[copied:i])
			b.WriteString(repl)
			copied = end
			scan = end
			continue
		}
		scan = i + 1
	}
	b.WriteString(s[copied:])
	return b.String()
}

// claimScrubber builds the archive-boundary scrubber for a claim directory
// no live team owns — the sweep's recovery of a dead claim. The claim key is
// the directory's base name, and the same configured credential environment
// values apply.
func claimScrubber(claimDir string) func(string) string {
	if claimDir == "" {
		return func(s string) string { return s }
	}
	return scrubTextWith(archiveSecretsFor(claimDir, filepath.Base(claimDir)))
}

// jsonEscapes lists the JSON-encodings of one credential value: the escaped
// slash form (`\/`) and the uppercase and lowercase unicode escapes of each
// slash, the only characters a claim path or key can carry that a JSON
// encoder may escape.
func jsonEscapes(s string) []string {
	if !strings.Contains(s, "/") {
		return nil
	}
	return []string{
		strings.ReplaceAll(s, "/", `\/`),
		strings.ReplaceAll(s, "/", `\u002f`),
		strings.ReplaceAll(s, "/", `\u002F`),
	}
}

// checkRedactedBytes runs a complete byte slice through the same streaming
// redactor used for live fragments, so the final original and the live spool
// agree regardless of chunk boundaries.
func checkRedactedBytes(t *team, raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	var out bytes.Buffer
	r := newCheckRedactor(t, func(b []byte) { out.Write(b) })
	r.Write(raw)
	r.Flush()
	return out.Bytes()
}

// checkExactRedactor replaces exact byte strings in a stream, but only as
// standalone tokens: both sides of a match must be non-word characters — the
// same rule replaceScrubbed applies to in-memory text, so the live fragment,
// the final original and the recovery summaries share one boundary. It holds
// back a trailing suffix that is a real prefix of a configured secret, or a
// full match whose right boundary the next byte decides, so ordinary output
// streams through immediately and a secret split across any number of Write
// calls is still replaced once.
type checkExactRedactor struct {
	secrets []checkSecret
	byFirst [256][]int
	buf     []byte
	out     func([]byte)
}

func newCheckExactRedactor(secrets []checkSecret, out func([]byte)) *checkExactRedactor {
	r := &checkExactRedactor{secrets: secrets, out: out}
	for i, s := range secrets {
		if len(s.old) > 0 {
			b := s.old[0]
			r.byFirst[b] = append(r.byFirst[b], i)
		}
	}
	return r
}

func (r *checkExactRedactor) Write(p []byte) {
	if len(p) == 0 {
		return
	}
	r.buf = append(r.buf, p...)
	r.run(false)
}

func (r *checkExactRedactor) Flush() { r.run(true) }

func (r *checkExactRedactor) run(final bool) {
	if len(r.secrets) == 0 {
		if len(r.buf) > 0 {
			r.out(r.buf)
			r.buf = nil
		}
		return
	}
	last := 0
	for i := 0; i < len(r.buf); {
		s, ok := r.matchAt(r.buf[i:])
		if ok {
			end := i + len(s.old)
			if (i > 0 && isCheckWord(r.buf[i-1])) || (end < len(r.buf) && isCheckWord(r.buf[end])) {
				ok = false // embedded mid-word: not the credential's own token
			} else if end == len(r.buf) && !final {
				// The next byte decides whether the match stands alone.
				if i > last {
					r.out(r.buf[last:i])
				}
				r.buf = r.buf[i:]
				return
			}
		}
		if !ok {
			i++
			continue
		}
		if i > last {
			r.out(r.buf[last:i])
		}
		r.out(s.repl)
		i += len(s.old)
		last = i
	}
	if last > 0 {
		copy(r.buf, r.buf[last:])
		r.buf = r.buf[:len(r.buf)-last]
	}
	if final {
		if len(r.buf) > 0 {
			r.out(r.buf)
		}
		r.buf = nil
		return
	}
	hold := r.holdback()
	if hold < len(r.buf) {
		n := len(r.buf) - hold
		r.out(r.buf[:n])
		copy(r.buf, r.buf[n:])
		r.buf = r.buf[:hold]
	}
}

// matchAt returns the longest configured secret starting at b[0].
func (r *checkExactRedactor) matchAt(b []byte) (checkSecret, bool) {
	if len(b) == 0 {
		return checkSecret{}, false
	}
	for _, idx := range r.byFirst[b[0]] {
		s := r.secrets[idx]
		if bytes.HasPrefix(b, s.old) {
			return s, true
		}
	}
	return checkSecret{}, false
}

// holdback is the longest suffix of buf that is a proper prefix of some
// configured secret (at most that secret's length minus one).
func (r *checkExactRedactor) holdback() int {
	hold := 0
	for _, s := range r.secrets {
		maxK := len(r.buf)
		if maxK >= len(s.old) {
			maxK = len(s.old) - 1
		}
		for k := maxK; k > hold; k-- {
			if bytes.HasSuffix(r.buf, s.old[:k]) {
				hold = k
				break
			}
		}
	}
	return hold
}

// checkPatternKeywords match the existing team secretPattern alternatives
// (\b(bearer|token|password|passwd|secret|api[_-]?key)\b ...). They are
// prefix-free, so one probe at a stream position suffices.
var checkPatternKeywords = [][]byte{
	[]byte("bearer"), []byte("token"), []byte("password"),
	[]byte("passwd"), []byte("secret"), []byte("api_key"),
	[]byte("api-key"), []byte("apikey"),
}

// checkPatternTokenPrefixes match standalone credential shapes from the
// shared protocol diagnostic boundary (gh[pousr]_, github_pat_, sk-).
var checkPatternTokenPrefixes = [][]byte{
	[]byte("github_pat_"), []byte("ghp_"), []byte("gho_"),
	[]byte("ghu_"), []byte("ghs_"), []byte("ghr_"), []byte("sk-"),
}

const (
	checkSwallowNone = iota
	checkSwallowValue
	checkSwallowToken
)

// checkPatternRedactor redacts secretPattern-shaped spans and standalone
// token prefixes from a byte stream without buffering the whole output. It
// mirrors the regex semantics byte-for-byte outside matched spans, holds only
// a partial candidate at a chunk boundary, and swallows the rest of a value
// run when the run reaches the end of a Write.
type checkPatternRedactor struct {
	out      func([]byte)
	buf      []byte
	prev     byte
	havePrev bool
	swallow  int
}

func (r *checkPatternRedactor) Write(p []byte) {
	if len(p) == 0 {
		return
	}
	r.buf = append(r.buf, p...)
	r.run(false)
}

func (r *checkPatternRedactor) Flush() { r.run(true) }

func (r *checkPatternRedactor) run(final bool) {
	for len(r.buf) > 0 {
		if r.swallow != checkSwallowNone {
			i := 0
			for i < len(r.buf) && r.swallowByte(r.buf[i]) {
				i++
			}
			if i > 0 {
				r.prev, r.havePrev = r.buf[i-1], true
				r.buf = r.buf[i:]
				continue
			}
			r.swallow = checkSwallowNone
			if len(r.buf) == 0 {
				return
			}
		}

		boundaryBefore := !r.havePrev || !isCheckWord(r.prev)
		if boundaryBefore {
			kwLen, partial := keywordCandidate(r.buf)
			if kwLen > 0 {
				if len(r.buf) == kwLen {
					if !final {
						return
					}
				} else if !isCheckWord(r.buf[kwLen]) {
					end, status := keywordValueEnd(r.buf, kwLen)
					if status == 1 {
						r.out(r.buf[:kwLen])
						r.out([]byte(" [redacted]"))
						r.prev, r.havePrev = r.buf[end-1], true
						atEnd := end == len(r.buf)
						r.buf = r.buf[end:]
						if atEnd && !final {
							r.swallow = checkSwallowValue
						}
						continue
					}
					if status == 2 && !final {
						return
					}
				}
			} else if partial && !final {
				return
			}
		}

		matchedToken := false
		partialToken := false
		if boundaryBefore {
			for _, pref := range checkPatternTokenPrefixes {
				if len(r.buf) >= len(pref) && hasPrefixFold(r.buf, pref) {
					i := len(pref)
					if i < len(r.buf) && isCheckTokenValue(r.buf[i]) {
						for i < len(r.buf) && isCheckTokenValue(r.buf[i]) {
							i++
						}
						r.out([]byte("[redacted]"))
						r.prev, r.havePrev = r.buf[i-1], true
						atEnd := i == len(r.buf)
						r.buf = r.buf[i:]
						if atEnd && !final {
							r.swallow = checkSwallowToken
						}
						matchedToken = true
						break
					}
					if i == len(r.buf) && !final {
						// The next byte decides whether a value follows.
						partialToken = true
					}
				} else if len(r.buf) < len(pref) && isPrefixFold(pref, r.buf) {
					partialToken = true
				}
			}
		}
		if matchedToken {
			continue
		}
		if partialToken && !final {
			return
		}

		// No match at this position: emit one byte unchanged and retry.
		r.out(r.buf[:1])
		r.prev, r.havePrev = r.buf[0], true
		r.buf = r.buf[1:]
	}
}

func (r *checkPatternRedactor) swallowByte(b byte) bool {
	if r.swallow == checkSwallowValue {
		return isCheckValue(b)
	}
	return isCheckTokenValue(b)
}

// keywordValueEnd matches the regex tail [":= ]*[A-Za-z0-9._~+/=-]{4,}
// after a keyword ending at kwLen. The separator run is greedy but can
// backtrack over '=' because '=' is also a value character; the chosen
// match end is the first valid one walking the separator run from longest
// to shortest. status: 1 matched through end, 2 needs more input, 0 no match.
func keywordValueEnd(buf []byte, kwLen int) (end int, status int) {
	s := kwLen
	for s < len(buf) && isCheckSep(buf[s]) {
		s++
	}
	maybeExtend := s == len(buf)
	for j := s; j >= kwLen; j-- {
		k := j
		for k < len(buf) && isCheckValue(buf[k]) {
			k++
		}
		if k-j >= 4 {
			return k, 1
		}
		if k == len(buf) {
			maybeExtend = true
		}
	}
	if maybeExtend {
		return 0, 2
	}
	return 0, 0
}

func keywordCandidate(buf []byte) (kwLen int, partial bool) {
	for _, kw := range checkPatternKeywords {
		if len(buf) >= len(kw) {
			if hasPrefixFold(buf, kw) {
				return len(kw), false
			}
			continue
		}
		if isPrefixFold(kw, buf) {
			partial = true
		}
	}
	return 0, partial
}

func hasPrefixFold(b, lower []byte) bool {
	if len(b) < len(lower) {
		return false
	}
	for i := range lower {
		if lowerASCII(b[i]) != lower[i] {
			return false
		}
	}
	return true
}

func isPrefixFold(lower, b []byte) bool {
	if len(b) >= len(lower) {
		return false
	}
	for i := range b {
		if lowerASCII(b[i]) != lower[i] {
			return false
		}
	}
	return true
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isCheckWord(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

func isCheckSep(b byte) bool { return b == '"' || b == ':' || b == '=' || b == ' ' }

func isCheckValue(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
		b == '.' || b == '_' || b == '~' || b == '+' || b == '/' || b == '=' || b == '-'
}

func isCheckTokenValue(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f', '"', '\'', ',', ';':
		return false
	}
	return true
}
