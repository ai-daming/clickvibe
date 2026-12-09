package bridge

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const executionPathMask = "[REDACTED]"

// RedactExecutionPaths masks absolute filesystem paths in execution details
// before the caller folds or clips the text.
func RedactExecutionPaths(text string) string {
	var result strings.Builder
	written := 0
	var enclosingQuote rune
	for at := 0; at < len(text); {
		r, width := utf8.DecodeRuneInString(text[at:])
		if r == enclosingQuote {
			enclosingQuote = 0
			at += width
			continue
		}
		start := at
		quote := executionClosingQuote(r)
		if quote != 0 {
			start += width
			start = len(text) - len(strings.TrimLeftFunc(text[start:], unicode.IsSpace))
		}
		// Schemes and drive letters can abut CJK prose. A bare slash
		// there could instead be part of a relative path such as 文档/说明.md.
		boundary := executionPathBoundaryBefore(text, at)
		afterNonASCII := at > 0 && text[at-1] >= utf8.RuneSelf && executionASCIILetter(text[at])
		if start == len(text) || quote == 0 && !boundary && !afterNonASCII {
			at += width
			continue
		}
		path, uri := executionPathStart(text[start:])
		if !path && !uri {
			if quote != 0 && enclosingQuote == 0 && boundary {
				enclosingQuote = quote
			}
			at += width
			continue
		}
		// A backslash can escape a delimiter in an unquoted POSIX path.
		shellPath := quote == 0 && path && text[start] == '/'
		end := start
		if uri {
			end += executionTokenEnd(text[start:], false)
			if validExecutionWebURL(text[start:end]) {
				if quote != 0 {
					enclosingQuote = quote
				}
				at = end
				continue
			}
		}
		if quote != 0 {
			// Also mask the remaining value when an older producer has
			// clipped off its closing quote.
			closeAt := strings.IndexRune(text[end:], quote)
			if quote == '〞' {
				closeAt = strings.IndexAny(text[end:], "〞〟")
			}
			if closeAt < 0 {
				end = len(text)
			} else {
				end += closeAt
			}
		} else if !uri {
			end += executionTokenEnd(text[start:], shellPath)
		}
		if quote == 0 {
			token := text[start:end]
			trimmed := strings.TrimRight(token, ".,;!?")
			end = start + len(trimmed)
			if shellPath && len(trimmed) < len(token) {
				// Keep the first trimmed character in the mask if escaped.
				backslashes := len(trimmed) - len(strings.TrimRight(trimmed, `\`))
				end += backslashes % 2
			}
		}
		result.WriteString(text[written:start])
		result.WriteString(executionPathMask)
		written, at = end, end
		if quote != 0 && end < len(text) {
			// Keep the closing quote verbatim and treat it as a boundary
			// for the text immediately following the quoted value.
			_, width := utf8.DecodeRuneInString(text[end:])
			at += width
		}
	}
	if written == 0 {
		return text
	}
	result.WriteString(text[written:])
	return result.String()
}

func executionClosingQuote(r rune) rune {
	switch r {
	case '"', '\'', '`':
		return r
	case '“':
		return '”'
	case '‘':
		return '’'
	case '「':
		return '」'
	case '『':
		return '』'
	case '《':
		return '》'
	case '〈':
		return '〉'
	case '【':
		return '】'
	case '«':
		return '»'
	case '‹':
		return '›'
	case '〝':
		return '〞'
	case '＂', '＇':
		return r
	}
	return 0
}

const executionSpanPunctuation = "<>（）】〔〕［］｛｝，；。！？、：·”’」』》〉»›〞〟"

func executionPathBoundaryBefore(text string, at int) bool {
	if at == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(text[:at])
	return unicode.IsSpace(r) || executionClosingQuote(r) != 0 ||
		strings.ContainsRune(executionSpanPunctuation+"=:(),;!?[]{}", r)
}

func executionPathStart(text string) (path, uri bool) {
	if executionFilesystemPathStart(text) {
		return true, false
	}
	if !executionASCIILetter(text[0]) {
		return false, false
	}
	for i := 1; i+1 < len(text); i++ {
		c := text[i]
		if c == ':' {
			remainder := text[i+1:]
			scheme := text[:i]
			if strings.EqualFold(scheme, "file") {
				return remainder[0] == '\\' || executionFilesystemPathStart(remainder), false
			}
			if strings.HasPrefix(remainder, "//") {
				return false, true
			}
			if strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https") {
				return false, remainder[0] == '/' || remainder[0] == '\\'
			}
			break
		}
		if !executionASCIILetter(c) && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			break
		}
	}
	return false, false
}

func executionFilesystemPathStart(text string) bool {
	return text[0] == '/' || strings.HasPrefix(text, `\\`) ||
		len(text) >= 3 && executionASCIILetter(text[0]) && text[1] == ':' && (text[2] == '/' || text[2] == '\\')
}

func executionASCIILetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// Track matched ASCII brackets in a token so Markdown-style closers end a
// link while IPv6 authorities and parenthesized URL segments stay intact.
// Shell paths also consume an escaped rune before checking delimiters.
func executionTokenEnd(text string, shellPath bool) int {
	var parens, brackets, braces int
	escaped := false
	for i, r := range text {
		if escaped {
			escaped = false
			continue
		}
		if shellPath && r == '\\' {
			escaped = true
			continue
		}
		if unicode.IsSpace(r) || executionClosingQuote(r) != 0 ||
			strings.ContainsRune(executionSpanPunctuation, r) {
			return i
		}
		switch r {
		case '(':
			parens++
		case '[':
			brackets++
		case '{':
			braces++
		case ')':
			if parens == 0 {
				return i
			}
			parens--
		case ']':
			if brackets == 0 {
				return i
			}
			brackets--
		case '}':
			if braces == 0 {
				return i
			}
			braces--
		case ',', ';', '!':
			// Punctuation inside a URL can be query or path syntax.
			// Immediately before a new absolute path it ends the link.
			if len(text) > i+1 {
				path, _ := executionPathStart(text[i+1:])
				if path {
					return i
				}
			}
		}
	}
	return len(text)
}

func validExecutionWebURL(text string) bool {
	if strings.ContainsRune(text, '\\') {
		return false
	}
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return false
	}
	host := u.Hostname()
	if host == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
	}
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6()
	}
	return !strings.ContainsAny(host, "[]:") && strings.Trim(host, ".") != ""
}
