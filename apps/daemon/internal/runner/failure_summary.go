package runner

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	failureSummaryLimit   = 240
	failureRedactedMarker = "[REDACTED]"
)

var (
	failureField = regexp.MustCompile(`(?i)\b((?:x[-_])?(?:api[-_]?keys?|access[-_]?tokens?|refresh[-_]?tokens?|auth[-_]?tokens?|client[-_]?secrets?|passwords?|passwds?|credentials?|secrets?|tokens?)|(?:proxy-)?authorization)(["']?)[\p{Zs}\t\r\n]*([:=])[\p{Zs}\t]*`)
	// Each fallback captures only the sensitive part.
	failureFallbacks = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bbearer[\p{Zs}\t]+([A-Za-z0-9._~+/=%:-]+)`),
		regexp.MustCompile(`((?:gh[pousr]|github_pat)_[A-Za-z0-9_]+)`),
		regexp.MustCompile(`(?i)\b(?:https?|socks5h?)://([^/\p{Zs}\t?#"<>]+)@`),
	}
)

type failureSpan struct {
	start, end int
	jsonValue  bool
}

func failureSummary(diagnostic string) string {
	redacted := redactFailureDiagnostic(diagnostic)
	lines := strings.FieldsFunc(redacted, failureLineBreak)
	summary := strings.Join(strings.Fields(safeAttentionReport(strings.Join(lines, " "))), " ")
	if runes := []rune(summary); len(runes) > failureSummaryLimit {
		return string(runes[:failureSummaryLimit]) + "..."
	}
	return summary
}

func failureLineBreak(r rune) bool {
	switch r {
	case '\r', '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

func redactFailureDiagnostic(diagnostic string) string {
	spans := failureFieldSpans(diagnostic)
	offset := 0
	for line := range strings.FieldsFuncSeq(diagnostic, failureLineBreak) {
		offset += strings.Index(diagnostic[offset:], line)
		for _, pattern := range failureFallbacks {
			for _, match := range pattern.FindAllStringSubmatchIndex(line, -1) {
				spans = append(spans, failureSpan{start: offset + match[2], end: offset + match[3]})
			}
		}
		offset += len(line)
	}
	if len(spans) == 0 {
		return diagnostic
	}
	// Resolve overlaps in the original coordinates before writing any markers.
	slices.SortFunc(spans, func(a, b failureSpan) int { return cmp.Compare(a.start, b.start) })
	var redacted strings.Builder
	end := 0
	for _, span := range spans {
		if span.start >= end {
			redacted.WriteString(diagnostic[end:span.start])
			if span.jsonValue {
				redacted.WriteString(`"` + failureRedactedMarker + `"`)
			} else {
				redacted.WriteString(failureRedactedMarker)
			}
		}
		end = max(end, span.end)
	}
	redacted.WriteString(diagnostic[end:])
	return redacted.String()
}

// Field spans use the original diagnostic coordinates. Raw values stay scoped
// to their line, while JSON containers can cross line breaks.
func failureFieldSpans(diagnostic string) []failureSpan {
	var spans []failureSpan
	lineEnd := 0
	for _, match := range failureField.FindAllStringSubmatchIndex(diagnostic, -1) {
		key, start := match[0], match[1]
		if start == len(diagnostic) || (len(spans) > 0 && key < spans[len(spans)-1].end) {
			continue
		}
		quotedKey := match[4] != match[5]
		if quotedKey && (key == 0 || diagnostic[key-1] != diagnostic[match[4]]) {
			continue
		}
		header := diagnostic[match[6]] == ':'
		if key >= lineEnd {
			lineEnd = failureLineEnd(diagnostic, key)
		}
		if header && quotedKey && diagnostic[key-1] == '"' {
			value := strings.TrimLeft(diagnostic[start:], " \t\r\n")
			valueStart := len(diagnostic) - len(value)
			if len(value) > 0 && (value[0] == '[' || value[0] == '{') {
				end := valueStart + failureJSONValueEnd(value)
				spans = append(spans, failureSpan{start: valueStart, end: end, jsonValue: true})
				continue
			}
			if len(value) > 0 && value[0] == '"' {
				// Unicode diagnostic line separators can occur inside JSON strings.
				if end, _ := failureJSONStringEnd(value); end > 1 {
					spans = append(spans, failureSpan{start: valueStart + 1, end: valueStart + end})
				}
				continue
			}
		}
		if start >= lineEnd {
			continue
		}
		rawHeader := header && !quotedKey
		inQuery := !header && key > 0 && strings.ContainsRune("?&", rune(diagnostic[key-1]))
		name := strings.ToLower(diagnostic[match[2]:match[3]])
		authorization := name == "authorization" || name == "proxy-authorization"
		value := diagnostic[start:lineEnd]
		switch {
		case !rawHeader && (value[0] == '"' || (!inQuery && value[0] == '\'')):
			end := failureQuotedEnd(value)
			if end > 1 {
				spans = append(spans, failureSpan{start: start + 1, end: start + end})
			}
		case rawHeader || (authorization && !inQuery):
			// Ambiguous value: mask to end of line.
			spans = append(spans, failureSpan{start: start, end: lineEnd})
		default:
			end := failureBareEnd(value, header, quotedKey, inQuery)
			if end > 0 {
				spans = append(spans, failureSpan{start: start, end: start + end})
			}
		}
	}
	return spans
}

func failureLineEnd(diagnostic string, start int) int {
	if end := strings.IndexFunc(diagnostic[start:], failureLineBreak); end >= 0 {
		return start + end
	}
	return len(diagnostic)
}

// failureJSONStringEnd returns the closing quote's offset or the masking
// limit for an unterminated string. Raw ASCII line breaks stop the scan even
// after a backslash. Other raw C0 controls mark the string malformed but leave
// its closing quote usable as a scalar boundary.
func failureJSONStringEnd(value string) (end int, ok bool) {
	malformed := false
	escaped := false
	for i := 1; i < len(value); i++ {
		c := value[i]
		if c < 0x20 {
			if failureLineBreak(rune(c)) {
				return i, false
			}
			malformed = true
		}
		if escaped {
			escaped = false
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '"':
			return i, !malformed
		}
	}
	return len(value), false
}

// Scan nested delimiters while ignoring those inside escaped JSON strings.
// Without a matching close, the rest of the diagnostic may be credential data.
func failureJSONValueEnd(value string) int {
	var closing []byte
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '"':
			end, ok := failureJSONStringEnd(value[i:])
			if !ok {
				// Malformed string inside a container: mask conservatively
				// to the end of the diagnostic.
				return len(value)
			}
			i += end
		case '[':
			closing = append(closing, ']')
		case '{':
			closing = append(closing, '}')
		case ']', '}':
			if value[i] != closing[len(closing)-1] {
				return len(value)
			}
			closing = closing[:len(closing)-1]
			if len(closing) == 0 {
				return i + 1
			}
		}
	}
	return len(value)
}

// The opening quote belongs to the field syntax. An unterminated value has
// no safe boundary on this line.
func failureQuotedEnd(value string) int {
	for i := 1; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++
		case value[0]:
			return i
		}
	}
	return len(value)
}

func failureBareEnd(value string, header, quotedKey, inQuery bool) int {
	delimiters := ""
	switch {
	case inQuery:
		delimiters = `&#<>"`
	case !header:
		delimiters = "&#<>?"
	}
	if quotedKey {
		delimiters += ",]}"
	}
	for i := 0; i < len(value); {
		r, size := utf8.DecodeRuneInString(value[i:])
		if unicode.IsSpace(r) || strings.ContainsRune(delimiters, r) {
			return i
		}
		if !header && !inQuery && r == '\\' && i+size < len(value) {
			_, escaped := utf8.DecodeRuneInString(value[i+size:])
			size += escaped
		}
		i += size
	}
	return len(value)
}
