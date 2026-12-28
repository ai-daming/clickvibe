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
func jsConditionOpens(line string) (bal int, quote byte, cond string, ok bool) {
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
				return 0, 0, "", false
			}
			goto found
		}
	}
found:
	open := strings.IndexByte(s, '(')
	if open < 0 {
		return 0, 0, "", false
	}
	cond = s[open+1:]
	bal, quote, _ = jsParenBalance(cond, 1, 0)
	return bal, quote, cond, bal > 0
}

// shellGroupState carries the subshell-group scan state across the
// lines of one script: the stack of open parenthesis contexts (true = a
// real subshell group, false = a command substitution — both are
// subshells for the shell, but a substitution's parens are part of its
// own syntax and their contents were never scoped by this tracer, so
// they stay boundary-neutral) and an unterminated quote.
type shellGroupState struct {
	group []bool
	quote byte
}

// depth reports how many subshell groups are still open.
func (st *shellGroupState) depth() int {
	n := 0
	for _, g := range st.group {
		if g {
			n++
		}
	}
	return n
}

func (st *shellGroupState) reset() {
	st.group = nil
	st.quote = 0
}

// shellAction is one step of a scanned line: a command text to run at
// the current scope, and/or a group boundary to apply after (open) or
// before (close) it.
type shellAction struct {
	text        string
	open, close bool
}

// scanLine scans one shell line's parentheses with quoted text (', ",
// `) and command substitution (`$(...)`) as contexts of their own,
// carrying the group stack across lines. It returns the line's ordered
// actions — text segments and group opens/closes — and false when the
// line cannot be scoped (unterminated quote or a stray close), in which
// case the state is reset and the caller must stop deriving directory
// facts. Nested groups (`( ( cd x ) )`) open and close their own
// scopes; the outer group's `)` restores the outer directory only after
// the inner ones have closed.
func (st *shellGroupState) scanLine(line string) ([]shellAction, bool) {
	var acts []shellAction
	start := 0
	flush := func(end int) {
		if end > start {
			if text := strings.TrimSpace(line[start:end]); text != "" {
				acts = append(acts, shellAction{text: text})
			}
		}
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		if st.quote != 0 {
			if st.quote == '"' && c == '\\' {
				i++
			} else if c == st.quote {
				st.quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			st.quote = c
		case '$':
			if i+1 < len(line) && line[i+1] == '(' {
				st.group = append(st.group, false)
				i++
			}
		case '(':
			st.group = append(st.group, true)
			flush(i)
			start = i + 1
			acts = append(acts, shellAction{open: true})
		case ')':
			if len(st.group) == 0 {
				st.reset()
				return nil, false
			}
			top := st.group[len(st.group)-1]
			st.group = st.group[:len(st.group)-1]
			flush(i)
			start = i + 1
			if top {
				acts = append(acts, shellAction{close: true})
			}
		}
	}
	if st.quote != 0 {
		st.reset()
		return nil, false
	}
	flush(len(line))
	return acts, true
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
