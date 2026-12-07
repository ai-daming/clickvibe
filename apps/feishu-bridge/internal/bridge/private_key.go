package bridge

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const privateKeyName = `(?:[a-z0-9_-]*[_-])?private[_-]?key`

var (
	privateKeyAssignment = regexp.MustCompile(`(?i)\A` + privateKeyName + "[\"'`]?" + `[\s\v\p{Z}\x{0085}]*[:=]`)
	privatePEMMarker     = regexp.MustCompile(`(?i)-----(BEGIN|END)[\t ]+((?:[a-z0-9]+(?:-[a-z0-9]+)*[\t ]+)*PRIVATE[\t ]+KEY)[\t ]*-----`)
	nextAuthScheme       = regexp.MustCompile(`(?i)\Abearer[\s\v\p{Z}\x{0085}]+`)
)

// Match delimiters rather than base64. This also covers escaped newlines,
// folded history, and a capture clipped before the matching END marker.
func redactPrivatePEM(text string) string {
	var output strings.Builder
	var label string
	start, cursor := 0, 0
	for _, marker := range privatePEMMarker.FindAllStringSubmatchIndex(text, -1) {
		kind := text[marker[2]:marker[3]]
		name := strings.Join(strings.Fields(strings.ToUpper(text[marker[4]:marker[5]])), " ")
		if label == "" && strings.EqualFold(kind, "BEGIN") {
			start, label = marker[0], name
		} else if label == name && strings.EqualFold(kind, "END") {
			output.WriteString(text[cursor:start])
			output.WriteString("[REDACTED]")
			cursor, label = marker[1], ""
		}
	}
	if label != "" {
		output.WriteString(text[cursor:start])
		output.WriteString("[REDACTED]")
		cursor = len(text)
	}
	if cursor == 0 {
		return text
	}
	output.WriteString(text[cursor:])
	return output.String()
}

func privateKeyLineBreak(text string) int {
	return strings.IndexFunc(text, func(r rune) bool {
		return strings.ContainsRune("\n\r\v\f\u0085\u2028\u2029", r)
	})
}

// An unquoted scalar with no clear end may be a block scalar, heredoc or
// damaged copy of a multiline key. Withhold its tail through EOF.
func ambiguousPrivateKeyValue(text string, boundary, start, end int) bool {
	value := text[start:end]
	if value == "[REDACTED]" {
		return false
	}
	if privateKeyLineBreak(text[boundary:start]) >= 0 ||
		strings.ContainsRune("|><[{(", rune(text[start])) || strings.HasPrefix(value, "#") {
		return true
	}
	if strings.Contains(value, `\n`) || strings.Contains(value, `\r`) || strings.HasSuffix(value, `\`) {
		return true
	}
	rest := text[end:]
	if len(rest) > 0 && strings.ContainsRune("\"'`", rune(rest[0])) {
		return true // a shell word can concatenate a quoted suffix
	}
	if text[boundary-1] == ':' && rest != "" {
		// An unquoted YAML scalar can contain spaces and span several lines.
		trailing := strings.TrimLeftFunc(rest, unicode.IsSpace)
		if trailing != rest && trailing != "" && !strings.ContainsRune(",;)}]", rune(trailing[0])) {
			return true
		}
	}
	if line := privateKeyLineBreak(rest); line >= 0 {
		before := strings.TrimSpace(rest[:line])
		return before == "" || strings.HasPrefix(before, "#") || strings.HasSuffix(before, `\`)
	}
	return false
}

// A quote can close a shell segment while the same word continues.
func privateKeyQuotedSuffix(text string) bool {
	if text == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(text)
	return !unicode.IsSpace(r) && !strings.ContainsRune(",;)}]&|<>", r)
}

var privateKeyBackticks = regexp.MustCompile("`+")

// A Markdown code span uses the same width on both sides. A run already
// closing a span on the current line leaves an empty assignment.
func privateKeyBacktickValue(text string, at int) (start, end int) {
	width := len(text[at:]) - len(strings.TrimLeft(text[at:], "`"))
	line := strings.LastIndexByte(text[:at], '\n') + 1
	open := 0
	for _, run := range privateKeyBackticks.FindAllStringIndex(text[line:at], -1) {
		switch size := run[1] - run[0]; open {
		case 0:
			open = size
		case size:
			open = 0
		}
	}
	if open == width {
		return at, at
	}
	start = at + width
	for _, run := range privateKeyBackticks.FindAllStringIndex(text[start:], -1) {
		if run[1]-run[0] == width {
			return start, start + run[0]
		}
	}
	return at, len(text)
}
