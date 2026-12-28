package checkenv

// Provable-shape JS script recognition helpers newly added for the F1
// rework of issue #1020. They support resolve.go's conservative entry
// trace: comment/template stripping, argv-binding reassignment and scope,
// and terminating-statement detection. Everything here proves only exact,
// single-line shapes; anything else stays an explicit unknown — this is
// not a general JavaScript interpreter.
import "strings"

// jsStripComments returns, for each raw line, its code-only text with
// line comments, block comments and template-literal text removed, and
// whether any code remains. A character scanner tracks block-comment,
// string and template state across lines; quoted string contents are kept
// (they are code operands), template-literal contents are dropped (they
// are text). Unclosed states simply continue to the next line.
func jsStripComments(lines []string) ([]string, []bool) {
	code := make([]string, len(lines))
	live := make([]bool, len(lines))
	const (
		stCode = iota
		stLineComment
		stBlockComment
		stString
		stTemplate
	)
	state := stCode
	var quote byte
	for i, line := range lines {
		var b strings.Builder
	flush:
		for j := 0; j < len(line); j++ {
			c := line[j]
			switch state {
			case stLineComment:
				break flush
			case stBlockComment:
				if c == '*' && j+1 < len(line) && line[j+1] == '/' {
					state = stCode
					j++
				}
			case stString:
				b.WriteByte(c)
				if c == '\\' && j+1 < len(line) {
					j++
					b.WriteByte(line[j])
				} else if c == quote {
					state = stCode
				}
			case stTemplate:
				if c == '\\' && j+1 < len(line) {
					j++
				} else if c == '`' {
					state = stCode
				}
			default:
				switch {
				case c == '/' && j+1 < len(line) && line[j+1] == '/':
					state = stLineComment
					j++
				case c == '/' && j+1 < len(line) && line[j+1] == '*':
					state = stBlockComment
					j++
				case c == '"' || c == '\'':
					state = stString
					quote = c
					b.WriteByte(c)
				case c == '`':
					state = stTemplate
				default:
					b.WriteByte(c)
				}
			}
		}
		if state == stLineComment {
			state = stCode
		}
		code[i] = b.String()
		live[i] = strings.TrimSpace(code[i]) != ""
	}
	return code, live
}

// jsReassigned reports whether the code line provably reassigns the
// identifier id: `id = ...`, a compound assignment, `id++`/`id--`, or
// prefix `++id`/`--id`. (Fresh declarations are the binding pre-pass's
// concern, not a reassignment.) Only
// these shapes invalidate an argv binding; anything else (calls, other
// identifiers) leaves the binding untouched.
func jsReassigned(line, id string) bool {
	s := strings.TrimSpace(line)
	if name, rest := jsLeadingIdent(s); name == id && rest != "" {
		if strings.HasPrefix(rest, "++") || strings.HasPrefix(rest, "--") {
			return true
		}
		for _, op := range []string{"=", "+=", "-=", "*=", "/=", "%=", "**=", "&&=", "||=", "??="} {
			if strings.HasPrefix(rest, op) && !strings.HasPrefix(rest, "==") {
				return true
			}
		}
	}
	if strings.HasPrefix(s, "++") || strings.HasPrefix(s, "--") {
		name, _ := jsLeadingIdent(strings.TrimSpace(s[2:]))
		return name == id
	}
	return false
}

// jsLeadingIdent returns the leading identifier of s and the remainder
// after it ("" name when s does not start with one).
func jsLeadingIdent(s string) (string, string) {
	name := ""
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c == '$':
			name += string(c)
		case c >= '0' && c <= '9' && i > 0:
			name += string(c)
		default:
			return name, strings.TrimSpace(s[i:])
		}
	}
	return name, ""
}

// jsTerminatingStatement reports whether the code line is a terminating
// statement: an unrecovered `throw`, a `process.exit(...)` call, or a
// bare `return`. A mismatch that reaches such a statement provably ends
// the entry; a throw inside a try block is recovered (the caller checks
// the enclosing try region before trusting this).
func jsTerminatingStatement(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "throw ") || strings.HasPrefix(t, "throw(") ||
		strings.HasPrefix(t, "process.exit(") ||
		strings.HasPrefix(t, "return ") || t == "return;" || t == "return"
}

// jsConditionOpens reports whether a live code line begins an `if` or
// `} else if` condition whose parentheses do not close on the same line:
// a multi-line condition. It returns the running parenthesis balance and
// the open quote character (0 when none) to carry into the continuation
// lines. Balanced (single-line) conditions and non-if statements yield
// ok=false. A statement beginning inside such a condition is not itself
// a statement — the condition's eventual consequence is guarded by a
// condition this tracer cannot classify.
func jsConditionOpens(line string) (bal int, quote byte, ok bool) {
	s := strings.TrimSpace(line)
	sawIf := false
	for {
		t := strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(t, "}"):
			s = strings.TrimSpace(strings.TrimPrefix(t, "}"))
		case strings.HasPrefix(t, "else "):
			s = strings.TrimSpace(strings.TrimPrefix(t, "else"))
		case strings.HasPrefix(t, "if "), strings.HasPrefix(t, "if("):
			s = strings.TrimSpace(strings.TrimPrefix(t, "if"))
			sawIf = true
		default:
			if !sawIf {
				return 0, 0, false
			}
			goto found
		}
	}
found:
	open := strings.IndexByte(s, '(')
	if open < 0 {
		return 0, 0, false
	}
	bal, quote, _ = jsParenBalance(s[open+1:], 1, 0)
	return bal, quote, bal > 0
}

// jsParenBalance scans one line of code text, carrying a parenthesis
// balance and quote state across calls. It returns the updated balance,
// the still-open quote (0 when none), and the index within s of the
// closing parenthesis that brought the balance to zero (-1 unless it
// closes exactly on this line). Parens inside quoted strings (contents
// are code operands kept by jsStripComments) do not count.
func jsParenBalance(s string, bal int, quote byte) (int, byte, int) {
	closeIdx := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			bal++
		case ')':
			bal--
			if bal == 0 {
				closeIdx = i
			}
		}
	}
	return bal, quote, closeIdx
}
