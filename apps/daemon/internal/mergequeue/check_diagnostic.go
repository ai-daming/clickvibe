package mergequeue

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

const (
	checkOutputLimit  = runlog.MergeCheckDiagnosticLimit
	checkSummaryLimit = 240
)

type checkFailure struct {
	summary string
	tail    string // already sanitized and bounded
}

func (e *checkFailure) Error() string { return ErrCheckFailed.Error() + ": " + e.summary }
func (e *checkFailure) Unwrap() error { return ErrCheckFailed }

// checkOutput captures the last bytes from the shared stdout/stderr writer.
// An extra byte tells us whether the retained output begins mid-line. The
// full flag records that at least one byte has scrolled out of the window,
// so earlier records are no longer part of the tail.
type checkOutput struct {
	buf   [checkOutputLimit + 1]byte
	start int
	size  int
	full  bool
}

func (b *checkOutput) Write(p []byte) (int, error) {
	n := len(p)
	if n >= len(b.buf) {
		copy(b.buf[:], p[n-len(b.buf):])
		b.start, b.size, b.full = 0, len(b.buf), true
		return n, nil
	}
	end := (b.start + b.size) % len(b.buf)
	first := copy(b.buf[end:], p)
	copy(b.buf[:], p[first:])
	overflow := max(0, b.size+n-len(b.buf))
	b.start = (b.start + overflow) % len(b.buf)
	b.size += n - overflow
	if overflow > 0 {
		b.full = true
	}
	return n, nil
}

func (b *checkOutput) completeLines() string {
	first := min(b.size, len(b.buf)-b.start)
	raw := string(b.buf[b.start:b.start+first]) + string(b.buf[:b.size-first])
	if len(raw) <= checkOutputLimit {
		return raw
	}
	// A clipped introducer (e.g. "Bearer ") makes the leading fragment
	// unsafe to interpret. A single oversized line is discarded entirely.
	fragment, complete, _ := strings.Cut(raw, "\n")
	// The shared PEM matcher needs a BEGIN marker. If that marker was
	// clipped, withhold everything through the orphaned END marker.
	if end := orphanedPrivateKeyEnd.FindStringIndex(complete); end != nil && !privateKeyBegin.MatchString(complete[:end[0]]) {
		complete = complete[end[1]:]
	} else if clippedScheme.MatchString(strings.TrimSpace(fragment)) {
		_, complete, _ = strings.Cut(complete, "\n")
	}
	return complete
}

var privateKeyBegin = regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 -]*PRIVATE KEY-----`)
var orphanedPrivateKeyEnd = regexp.MustCompile(`(?mi)^[\t ]*-----END [A-Z0-9 -]*PRIVATE KEY-----[^\n]*`)
var clippedScheme = regexp.MustCompile(`(?i)(?:bearer|earer|arer|rer|authorization|uthorization)[:= \t]*$`)
var credentialName = regexp.MustCompile(`(?i)(?:token|pass(?:word|wd|phrase)?|secret|credential|private[_-]?key|api[_-]?key|access[_-]?key|ssh[_-]?key|jwt|cookie|auth)(?:$|[_-])`)
var assignment = regexp.MustCompile(`(?m)\b([A-Za-z_][A-Za-z0-9_]*)["']?[\t ]*=[\t ]*`)
var assignmentValue = regexp.MustCompile("^(?:\"(?:[^\"\\\\]|\\\\.)*(?:\"|$)|'(?:[^'\\\\]|\\\\.)*(?:'|$)|[^\\s]+)")

// checkRedactor uses the shared credential spans and also recognizes shell
// environment keys whose values have no universal token format.
type checkRedactor struct {
	secrets []string
}

func newCheckRedactor(env []string, remote string) checkRedactor {
	var r checkRedactor
	for _, kv := range env {
		key, value, _ := strings.Cut(kv, "=")
		if credentialName.MatchString(key) {
			r.add(value)
			if strings.Contains(value, "\n") {
				for _, line := range strings.Split(value, "\n") {
					r.add(line)
				}
			}
		}
		// Git's environment config can supply an HTTP Authorization header
		// independently of the remote URL.
		if strings.HasPrefix(key, "GIT_CONFIG_VALUE_") || key == "GIT_CONFIG_PARAMETERS" {
			for _, span := range github.CredentialSpans(value, false) {
				r.add(value[span.Start:span.End])
			}
		}
	}
	if u, err := url.Parse(remote); err == nil {
		if u.User != nil {
			r.add(u.User.String())
			r.add(u.User.Username())
			password, _ := u.User.Password()
			r.add(password)
			r.add(url.PathEscape(password))
		}
		for key, values := range u.Query() {
			if credentialName.MatchString(key) || strings.EqualFold(key, "key") {
				for _, value := range values {
					r.add(value)
					r.add(url.QueryEscape(value))
				}
			}
		}
	}
	if strings.Contains(remote, "://") {
		r.add(remote)
	}
	return r
}

func (r *checkRedactor) add(value string) {
	if value != "" {
		r.secrets = append(r.secrets, value)
	}
}

var terminalSequence = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

// printableDiagnostic normalizes terminal escapes and control characters so
// markers obscured by ANSI sequences still compare equal to their plain
// form, mirroring how redaction inspects diagnostic text.
func printableDiagnostic(raw string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case unicode.IsSpace(r) && (unicode.IsControl(r) || unicode.Is(unicode.Z, r)):
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return -1
		default:
			return r
		}
	}, terminalSequence.ReplaceAllString(raw, ""))
}

func (r checkRedactor) redact(raw string) string {
	safe := r.redactValues(raw)
	// Normalize the printable view and check it too. Terminal controls can
	// split a known value or an assignment key without changing how it looks.
	printable := printableDiagnostic(safe)
	if printable != safe {
		return r.redactValues(printable)
	}
	return safe
}

// Match the userinfo before the last @ in an authority. The first /, ?,
// or # ends the authority. Whitespace, double quotes, and angle brackets
// delimit URIs in diagnostic text.
var checkURIUserinfo = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9+.-]*://([^/?#[:space:]\p{Z}\x{0085}"<>]+)@`)

func (r checkRedactor) redactValues(raw string) string {
	spans := github.CredentialSpans(raw, false)
	for _, match := range checkURIUserinfo.FindAllStringSubmatchIndex(raw, -1) {
		spans = append(spans, github.CredentialSpan{Start: match[2], End: match[3]})
	}
	for _, match := range assignment.FindAllStringSubmatchIndex(raw, -1) {
		if !credentialName.MatchString(raw[match[2]:match[3]]) {
			continue
		}
		value := assignmentValue.FindString(raw[match[1]:])
		end := match[1] + len(value)
		lineStart := strings.LastIndexByte(raw[:match[0]], '\n') + 1
		prefix := strings.TrimSpace(raw[lineStart:match[0]])
		if prefix == "" || prefix == "export" {
			// An env dump prints the whole value, including spaces.
			line, _, _ := strings.Cut(raw[match[1]:], "\n")
			end = max(end, match[1]+len(line))
		}
		if end > match[1] {
			spans = append(spans, github.CredentialSpan{Start: match[1], End: end})
		}
	}
	for _, secret := range r.secrets {
		for offset := 0; ; {
			at := strings.Index(raw[offset:], secret)
			if at < 0 {
				break
			}
			start := offset + at
			spans = append(spans, github.CredentialSpan{Start: start, End: start + len(secret)})
			offset = start + 1
		}
	}
	return github.ApplyCredentialSpans(raw, spans)
}

var explicitFailure = regexp.MustCompile(`(?i)\b(?:error|fatal|panic|exception)\s*:|\b(?:undefined reference|permission denied|command not found)\b`)
var failureWord = regexp.MustCompile(`(?i)\b(?:fail(?:ed|ure)?|error|fatal|panic|exception|assertion)\b`)

// Plain complementary assertion pairs such as "got 0, want 1" or
// "expected 5, actual 3" (either word order).
var assertionDetail = regexp.MustCompile(`(?i)\bgot\b.*\bwant\b|\bwant\b.*\bgot\b|\bexpected\b.*\bactual\b|\bactual\b.*\bexpected\b`)

// Aggregate status lines summarize the failing suite. A bracketed outcome
// contains only "failed" and an optional single-word qualifier. Brackets
// with additional detail, such as "[setup failed: exit 1]", can carry a cause.
var aggregateStatus = regexp.MustCompile(`(?i)^(?:tests?\s+failed|fail\s+\S+\s+(?:[0-9]+(?:\.[0-9]+)?s|\[(?:[\w-]+ )?failed\]))$`)
var genericFailure = regexp.MustCompile(`(?i)^[\s-]*(?:fail(?:ed|ure)?|error)[\s:!.\-]*(?:unknown)?$`)

// Require a file-like prefix, line and optional column, and a message.
// Anchoring and requiring an alphabetic extension excludes URL schemes,
// timestamps, and decimal durations.
var sourceDiagnostic = regexp.MustCompile(`^(?:[A-Za-z]:)?[\\/]?(?:[\w.-]+[\\/])*[A-Za-z0-9_][\w.-]*\.[A-Za-z][\w.-]*:[0-9]+(?::[0-9]+)?:[ \t]\S`)

// checkSummaryTier ranks how a summary line was selected from the tail.
type checkSummaryTier int

const (
	// checkSummaryNone means the tail held no usable text at all.
	checkSummaryNone checkSummaryTier = iota
	// checkSummaryFallback is the latest ordinary line: unranked chatter.
	checkSummaryFallback
	// checkSummaryRanked is an explicit error, aggregate status, failure
	// word, assertion pair or anchored source diagnostic.
	checkSummaryRanked
)

// checkFailureSummary scans the tail in reverse so the latest evidence wins
// within each tier: explicit strong errors return immediately, then failure
// words, assertion pairs, and anchored source diagnostics, then aggregate
// status lines ahead of ordinary text in the fallback.
func checkFailureSummary(tail string) string {
	line, _ := checkFailureSummaryTier(tail)
	return line
}

// checkFailureSummaryTier is checkFailureSummary with the selection tier, so
// callers can tell a ranked cause from unranked chatter.
func checkFailureSummaryTier(tail string) (string, checkSummaryTier) {
	lines := strings.Split(tail, "\n")
	var fallback, aggregate, failure string
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.Join(strings.Fields(lines[i]), " ")
		if line == "" || genericFailure.MatchString(line) {
			continue
		}
		if explicitFailure.MatchString(line) {
			return boundCheckSummary(line), checkSummaryRanked
		}
		if aggregateStatus.MatchString(line) {
			if aggregate == "" {
				aggregate = line
			}
			continue
		}
		if failure == "" && (failureWord.MatchString(line) || assertionDetail.MatchString(line) || sourceDiagnostic.MatchString(line)) {
			failure = line
		}
		if fallback == "" {
			fallback = line
		}
	}
	if failure != "" {
		return boundCheckSummary(failure), checkSummaryRanked
	}
	if aggregate != "" {
		return boundCheckSummary(aggregate), checkSummaryRanked
	}
	if fallback == "" {
		return "", checkSummaryNone
	}
	return boundCheckSummary(fallback), checkSummaryFallback
}

// selectCheckSummary chooses the summary of an ordinary check failure from
// the sanitized tail, the first bounded stderr record captured before the
// tail window overflowed, and the redacted process cause. Ranked tail
// selections keep precedence over earlier evidence. When the tail kept only
// generic or unranked chatter and the window overflowed, that early record
// recovers the actionable stderr cause, provided the sanitized tail no
// longer shows it. A withheld or empty tail keeps the caller's existing
// phase-and-exit phrase, and an unranked tail line keeps the bounded
// redacted exit context.
func selectCheckSummary(safe string, overflowed bool, early, exit string) string {
	summary, tier := checkFailureSummaryTier(safe)
	if tier == checkSummaryRanked {
		return summary
	}
	if tier == checkSummaryFallback && early != "" && overflowed && !strings.Contains(safe, early) {
		return early
	}
	if summary == "" {
		return ""
	}
	return summary + " (" + exit + ")"
}

func boundCheckSummary(line string) string {
	if len(line) <= checkSummaryLimit {
		return line
	}
	// Keep some leading context and the end of the diagnostic line.
	const prefixLimit = 80
	end := prefixLimit
	for !utf8.RuneStart(line[end]) {
		end--
	}
	return line[:end] + "..." + utf8Tail(line, checkSummaryLimit-end-3)
}

func utf8Tail(text string, limit int) string {
	if start := len(text) - limit; start > 0 {
		for !utf8.RuneStart(text[start]) {
			start++
		}
		return text[start:]
	}
	return text
}

func checkProcessCause(err error) string {
	var exited *exec.ExitError
	var path *os.PathError
	switch {
	case errors.As(err, &exited):
		if code := exited.ExitCode(); code >= 0 {
			return fmt.Sprintf("command exited with status %d", code)
		}
		return "command " + exited.ProcessState.String()
	case errors.As(err, &path):
		return "could not run check command: " + path.Err.Error()
	default:
		return "could not complete check command: " + err.Error()
	}
}

// Preserve Git's raw cause until the check-specific redactor can remove known
// secrets. Summarizing the gitError first could clip a known value in half.
func checkGitCause(err error) string {
	var failure *gitError
	if errors.As(err, &failure) {
		if output := strings.TrimSpace(failure.stderr); output != "" {
			return output
		}
		if failure.code < 0 {
			return "could not start git"
		}
		return fmt.Sprintf("git exited with status %d (no diagnostic output)", failure.code)
	}
	return err.Error()
}
