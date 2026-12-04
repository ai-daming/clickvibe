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
	failureField = regexp.MustCompile(`(?i)\b((?:x[-_])?(?:api[-_]?keys?|access[-_]?tokens?|refresh[-_]?tokens?|auth[-_]?tokens?|client[-_]?secrets?|passwords?|passwds?|credentials?|secrets?|tokens?)|(?:proxy-)?authorization)(["']?)[\p{Zs}\t]*([:=])[\p{Zs}\t]*`)
	failureGoMap = regexp.MustCompile(`\bmap\[`)
	// Each fallback captures only the sensitive part.
	failureFallbacks = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bbearer[\p{Zs}\t]+([A-Za-z0-9._~+/=%:-]+)`),
		regexp.MustCompile(`((?:gh[pousr]|github_pat)_[A-Za-z0-9_]+)`),
		regexp.MustCompile(`(?i)\b(?:https?|socks5h?)://([^/\p{Zs}\t?#"<>]+)@`),
	}
)

type failureSpan struct {
	start, end int
}

func failureSummary(diagnostic string) string {
	lines := strings.FieldsFunc(diagnostic, func(r rune) bool {
		switch r {
		case '\r', '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
			return true
		}
		return false
	})
	for i, line := range lines {
		lines[i] = redactFailureLine(line)
	}
	summary := strings.Join(strings.Fields(safeAttentionReport(strings.Join(lines, " "))), " ")
	if runes := []rune(summary); len(runes) > failureSummaryLimit {
		return string(runes[:failureSummaryLimit]) + "..."
	}
	return summary
}

func redactFailureLine(line string) string {
	spans := failureFieldSpans(line)
	for _, pattern := range failureFallbacks {
		for _, match := range pattern.FindAllStringSubmatchIndex(line, -1) {
			spans = append(spans, failureSpan{match[2], match[3]})
		}
	}
	if len(spans) == 0 {
		return line
	}
	// Resolve overlaps in the original coordinates before writing any markers.
	slices.SortFunc(spans, func(a, b failureSpan) int { return cmp.Compare(a.start, b.start) })
	var redacted strings.Builder
	end := 0
	for _, span := range spans {
		if span.start >= end {
			redacted.WriteString(line[end:span.start])
			redacted.WriteString(failureRedactedMarker)
		}
		end = max(end, span.end)
	}
	redacted.WriteString(line[end:])
	return redacted.String()
}

func failureFieldSpans(line string) []failureSpan {
	var spans []failureSpan
	goMap := failureGoMap.FindStringIndex(line)
	for _, match := range failureField.FindAllStringSubmatchIndex(line, -1) {
		key, start := match[0], match[1]
		if start == len(line) || (len(spans) > 0 && key < spans[len(spans)-1].end) {
			continue
		}
		quotedKey := match[4] != match[5]
		if quotedKey && (key == 0 || line[key-1] != line[match[4]]) {
			continue
		}
		header := line[match[6]] == ':'
		if header && !quotedKey {
			// fmt prints header values without escaping. A bracket in an opaque
			// value is indistinguishable from a closing bracket.
			mapField := goMap != nil && goMap[1] <= key && line[start] == '['
			rawHeader := strings.TrimSpace(line[:key]) == ""
			if mapField || rawHeader {
				return append(spans, failureSpan{start, len(line)})
			}
		}

		inQuery := !header && key > 0 && strings.ContainsRune("?&", rune(line[key-1]))
		value := line[start:]
		switch {
		case value[0] == '"' || (!inQuery && value[0] == '\''):
			end := failureQuotedEnd(value)
			if end > 1 {
				spans = append(spans, failureSpan{start + 1, start + end})
			}
			continue
		case header && strings.HasSuffix(strings.ToLower(line[key:match[3]]), "authorization"):
			return append(spans, failureSpan{start, len(line)})
		}
		end := failureBareEnd(value, header, quotedKey, inQuery)
		if end > 0 {
			spans = append(spans, failureSpan{start, start + end})
		}
	}
	return spans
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
