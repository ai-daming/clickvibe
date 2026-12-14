package runlog

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// This file is the shared local projection of proven actor-local absolute
// paths onto worktree-relative display text. The actor's real worktree root
// travels with the traced entry (Entry.WorkDir, never serialized) and the
// root itself is never emitted: a proven path under it renders relative to
// ".". Nothing here executes commands, performs remote lookups, or infers a
// root from checkout names; unproven or ambiguous paths stay untouched so
// the existing conservative redaction downstream still applies.

// maxProjectionScriptBytes bounds the shell parse for projection, matching
// the command-kind budget.
const maxProjectionScriptBytes = maxCommandKindScriptBytes

// provenInside reports whether an absolute path is conservatively provable
// to live inside the worktree: no ".." segment anywhere (they cannot be
// proven to stay inside over symlinks), and every component below the root
// that already exists must be a real, non-symlink directory; a missing tail
// after the nearest existing ancestor is accepted (a file the actor is
// about to create). Only local metadata is consulted, never remote reads.
func provenInside(root, path string) bool {
	root = filepath.Clean(root)
	if root == "." || root == "/" || !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return false
	}
	// Decide traversal before any Clean: ".." segments must not be silently
	// resolved away, since the intermediate names may be symlinks.
	for segment := range strings.SplitSeq(path, "/") {
		if segment == ".." {
			return false
		}
	}
	relative, err := filepath.Rel(root, filepath.Clean(path))
	if err != nil || relative == ".." || strings.HasPrefix(relative, "../") {
		return false
	}
	if relative == "." {
		return true
	}
	segments := strings.Split(relative, "/")
	current := root
	for i, segment := range segments {
		current = filepath.Join(current, segment)
		info, err := os.Lstat(current)
		if err != nil {
			// A missing tail is proven by the already-verified ancestors; a
			// component that exists but cannot be stat'ed is not.
			return errors.Is(err, fs.ErrNotExist)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if i < len(segments)-1 && !info.IsDir() {
			return false
		}
	}
	return true
}

// worktreeRelative returns the path made relative to root when the path is
// proven to live inside the worktree, or "" otherwise.
func worktreeRelative(root, path string) string {
	if !provenInside(root, path) {
		return ""
	}
	relative, _ := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return relative
}

// WorktreeRelative is the exported projection core shared with the runner's
// file-activity boundary. It returns "" for paths outside the worktree,
// traversal, or a missing context.
func WorktreeRelative(root, path string) string {
	return worktreeRelative(root, path)
}

// projectOperandWord rewrites a single shell word that is a command
// argument or redirection target. Only single-part literal words are
// reliably identifiable path operands; anything with expansions,
// concatenations or nested commands is rejected. The replacement preserves
// the source quoting so argument boundaries and glob semantics stay
// identical: an unquoted literal stays unquoted (its glob characters are
// kept bare), a quoted literal stays quoted.
// shellSafeBare characters may appear in a bare replacement; glob
// characters are allowed only when the source word had them unquoted.
const shellSafeBare = `A-Za-z0-9@/._+~:-`

var shellUnsafeBareRune = regexp.MustCompile(`[^` + shellSafeBare + `]`)

func shellQuotedText(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// decodeLiteral decodes an unquoted mvdan Lit value (escapes are retained
// in Lit) into the displayed operand text: the shell strips any backslash
// escape outside quotes. An unescaped dollar is rejected: the parser can
// join it with a following parameter name, so the decoded word would not
// be the displayed text.
func decodeLiteral(value string) (string, bool) {
	var operand strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b == '\\' {
			i++
			if i == len(value) {
				return "", false
			}
			operand.WriteByte(value[i])
			continue
		}
		if b == '$' {
			return "", false
		}
		operand.WriteByte(b)
	}
	return operand.String(), true
}

// decodeDoubleQuotedLiteral decodes a double-quoted Lit value. Inside
// double quotes the shell only unescapes backslash, dollar, backtick and
// double quote; every other backslash pair stays literal, so a word such
// as "a\\nb" cannot silently become different argv text.
func decodeDoubleQuotedLiteral(value string) (string, bool) {
	var operand strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b == '\\' && i+1 < len(value) && strings.ContainsRune("\\$`\"\n", rune(value[i+1])) {
			i++
			if value[i] == '\n' {
				continue
			}
			operand.WriteByte(value[i])
			continue
		}
		operand.WriteByte(b)
	}
	return operand.String(), true
}

// wordOperandQuoted reports whether a single-part word is quoted.
func wordOperandQuoted(word *syntax.Word) (string, bool, bool) {
	if len(word.Parts) != 1 {
		return "", false, false
	}
	switch part := word.Parts[0].(type) {
	case *syntax.Lit:
		text, ok := decodeLiteral(part.Value)
		return text, false, ok
	case *syntax.SglQuoted:
		return part.Value, !part.Dollar, !part.Dollar
	case *syntax.DblQuoted:
		if part.Dollar || len(part.Parts) != 1 {
			return "", false, false
		}
		literal, ok := part.Parts[0].(*syntax.Lit)
		if !ok {
			return "", false, false
		}
		text, ok := decodeDoubleQuotedLiteral(literal.Value)
		return text, true, ok
	}
	return "", false, false
}

// projectOperandWord rewrites one selected operand word; see pathOperands.
func projectOperandWord(word *syntax.Word, root string) (string, bool) {
	if len(word.Parts) != 1 {
		return "", false
	}
	quoted, glob := false, false
	var operand string
	switch part := word.Parts[0].(type) {
	case *syntax.Lit:
		text, ok := decodeLiteral(part.Value)
		if !ok {
			return "", false
		}
		operand = text
		// An unquoted glob stays a glob: the bare replacement may keep the
		// pattern characters so the relative pattern matches the same files.
		glob = strings.ContainsAny(part.Value, "*?[]{")
	case *syntax.SglQuoted:
		if part.Dollar {
			return "", false
		}
		operand, quoted = part.Value, true
	case *syntax.DblQuoted:
		if part.Dollar || len(part.Parts) != 1 {
			return "", false
		}
		literal, ok := part.Parts[0].(*syntax.Lit)
		if !ok {
			return "", false
		}
		text, ok := decodeDoubleQuotedLiteral(literal.Value)
		if !ok {
			return "", false
		}
		operand, quoted = text, true
	default:
		return "", false
	}
	if !filepath.IsAbs(operand) || strings.Contains(operand, "\\") {
		// A remaining backslash means the operand mixed escapes into path
		// text that the displayed argv keeps literally; leave it untouched.
		return "", false
	}
	relative := worktreeRelative(root, operand)
	if relative == "" {
		return "", false
	}
	// A relative operand that would look like an option or a tilde user
	// prefix is pinned to the current directory in argv, whatever the
	// source quoting was: quoting never changes argv bytes.
	if strings.HasPrefix(relative, "-") || strings.HasPrefix(relative, "~") {
		relative = "./" + relative
	}
	if quoted {
		// Quoted source: the replacement must stay a literal, so it is
		// re-quoted even when it would be a safe bare word.
		return shellQuotedText(relative), true
	}
	if shellUnsafeBareRune.MatchString(relative) {
		// Spaces, quotes or dollars in an unquoted replacement would change
		// the argument's meaning under re-quoting or globbing; leave the
		// word untouched for the conservative downstream guard. A pattern
		// word keeps only its glob characters, never mixed with them.
		if !glob || strings.ContainsAny(relative, " \t'\"$") ||
			shellUnsafeBareRune.ReplaceAllString(relative, "") != strings.Map(func(r rune) rune {
				if strings.ContainsRune("*?[]{}", r) {
					return -1
				}
				return r
			}, relative) {
			return "", false
		}
	}
	return relative, true
}

// projectionPolicy selects which arguments of a known command are literal
// path operands. Only these commands qualify; unknown commands and search
// patterns keep their original text for the conservative downstream guard.
type projectionPolicy struct {
	// leadingPositionals projects only the positional words before the
	// first option (find start points), so predicate patterns stay
	// untouched.
	leadingPositionals bool
	// patternFirst skips the leading positional search pattern of grep/rg
	// unless an explicit pattern flag supplied it.
	patternFirst bool
}

// grepValueFlags consume the next word as their value; grepBooleanFlags do
// not. An option outside both sets bails out of the whole call: its
// operand shape is unknown, so no argument is reliably a path operand.
var grepValueFlags = map[string]bool{
	"-A": true, "-B": true, "-C": true, "-e": true, "-f": true, "-m": true,
	"--after-context": true, "--before-context": true, "--context": true,
	"--file": true, "--glob": true, "--max-count": true, "--regexp": true,
	"--type": true,
}

var grepBooleanFlags = map[string]bool{
	"-a": true, "-c": true, "-E": true, "-F": true, "-G": true, "-H": true,
	"-h": true, "-i": true, "-l": true, "-L": true, "-n": true, "-o": true,
	"-P": true, "-q": true, "-r": true, "-R": true, "-s": true, "-v": true,
	"-w": true, "-x": true,
}

var projectionCommands = map[string]projectionPolicy{
	"ls": {}, "cat": {}, "cd": {},
	"find": {leadingPositionals: true},
	"grep": {patternFirst: true},
	"rg":   {patternFirst: true},
}

// pathOperands returns the words of a call that are recognizable literal
// path operands under the command's policy. The command word itself is
// never returned, so an executable under the root keeps its text.
func pathOperands(cmd *syntax.CallExpr) []*syntax.Word {
	if len(cmd.Args) < 2 {
		return nil
	}
	name, ok := commandName(cmd.Args[0])
	if !ok {
		return nil
	}
	policy, ok := projectionCommands[name]
	if !ok {
		return nil
	}
	var operands []*syntax.Word
	positionals := 0
	skipNext := false
	patternFlag := false
	afterDoubleDash := false
	if policy.patternFirst {
		// An unrecognized option leaves the operand shape unknown; bail
		// out of the whole call so no argument is guessed.
		for _, word := range cmd.Args[1:] {
			flag := literalWord(word)
			if flag == "--" {
				// Everything after -- is a positional operand; no further
				// flag shapes to be unsure about.
				break
			}
			if !strings.HasPrefix(flag, "-") || flag == "-" {
				continue
			}
			value := flag
			inline := false
			if idx := strings.Index(flag, "="); idx >= 0 {
				value, inline = flag[:idx], true
			}
			switch {
			case grepValueFlags[value] && !inline:
				skipNext = true
			case grepValueFlags[value] && inline:
			case grepBooleanFlags[value]:
			default:
				return nil
			}
			if skipNext {
				break
			}
		}
	}
	for _, word := range cmd.Args[1:] {
		if skipNext {
			skipNext = false
			continue
		}
		flag := literalWord(word)
		if policy.leadingPositionals {
			// Only the start points before the first option are paths;
			// predicate operands are patterns and stay untouched.
			if flag != "" && strings.HasPrefix(flag, "-") && flag != "-" {
				break
			}
			if flag != "--" {
				operands = append(operands, word)
			}
			continue
		}
		if !afterDoubleDash && flag == "--" {
			// Everything after -- is a positional operand.
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && flag != "" && strings.HasPrefix(flag, "-") && flag != "-" {
			value := flag
			inline := false
			if idx := strings.Index(flag, "="); idx >= 0 {
				value, inline = flag[:idx], true
			}
			if grepValueFlags[value] && !inline {
				skipNext = true
			}
			if value == "-e" || value == "-f" || value == "--regexp" || value == "--file" {
				patternFlag = true
			}
			continue
		}
		positionals++
		if policy.patternFirst && positionals == 1 && !patternFlag {
			// The first positional is the search pattern.
			continue
		}
		operands = append(operands, word)
	}
	return operands
}

// literalWord decodes a word that is a single unquoted literal, for flag
// inspection; "" otherwise.
func literalWord(word *syntax.Word) string {
	if len(word.Parts) != 1 {
		return ""
	}
	lit, ok := word.Parts[0].(*syntax.Lit)
	if !ok {
		return ""
	}
	text, ok := decodeLiteral(lit.Value)
	if !ok {
		return ""
	}
	return text
}

// commandName resolves the command word to a bare name, accepting literal
// absolute executables such as /usr/bin/grep by their base name.
func commandName(word *syntax.Word) (string, bool) {
	text := literalWord(word)
	if text == "" {
		return "", false
	}
	if strings.ContainsAny(text, "/") {
		text = filepath.Base(text)
	}
	return text, true
}

// projectCmd collects projections for command-argument words selected by
// the command's policy; the command word itself is never rewritten, so an
// executable under the root keeps its text and the action's visibility
// gate is not widened.
func projectCmd(cmd syntax.Command, root string, collect func(*syntax.Word)) {
	switch cmd := cmd.(type) {
	case *syntax.CallExpr:
		for _, word := range pathOperands(cmd) {
			collect(word)
		}
	case *syntax.BinaryCmd:
		projectStmt(cmd.X, root, collect)
		projectStmt(cmd.Y, root, collect)
	case *syntax.Block:
		projectStmts(cmd.Stmts, root, collect)
	case *syntax.Subshell:
		projectStmts(cmd.Stmts, root, collect)
	case *syntax.IfClause:
		projectStmts(cmd.Cond, root, collect)
		projectStmts(cmd.Then, root, collect)
		if cmd.Else != nil {
			projectCmd(cmd.Else, root, collect)
		}
	case *syntax.ForClause:
		// The loop's word list is a pattern context, not a path operand.
		projectStmts(cmd.Do, root, collect)
	case *syntax.WhileClause:
		projectStmts(cmd.Cond, root, collect)
		projectStmts(cmd.Do, root, collect)
	case *syntax.CaseClause:
		// The switch word and patterns are pattern contexts; only the bodies
		// contain command operands.
		for _, item := range cmd.Items {
			projectStmts(item.Stmts, root, collect)
		}
	case *syntax.FuncDecl:
		projectStmt(cmd.Body, root, collect)
	case *syntax.TimeClause:
		projectStmt(cmd.Stmt, root, collect)
	}
}

func projectStmts(stmts []*syntax.Stmt, root string, collect func(*syntax.Word)) {
	for _, stmt := range stmts {
		projectStmt(stmt, root, collect)
	}
}

func projectStmt(stmt *syntax.Stmt, root string, collect func(*syntax.Word)) {
	if stmt == nil {
		return
	}
	// Redirection targets are not selected: the policy only rewrites
	// recognizable path operands of known file-reading commands.
	if stmt.Cmd != nil {
		projectCmd(stmt.Cmd, root, collect)
	}
}

// ProjectWorktreePaths rewrites the literal path operands that the
// command's policy selects (see projectionCommands) to worktree-relative
// text, preserving statement boundaries, quoting, argument positions and
// glob semantics. The public bash action wraps the real script as
// "bash <script>", so the wrapper prefix is stripped before parsing, and
// an explicit shell -c operand is unwrapped once. The command word itself,
// assignment values, loop word lists, case patterns, search patterns,
// redirection targets, and anything that does not parse, expands, or is
// not proven inside the worktree stay unchanged, so the action's
// visibility gate is not widened.
func ProjectWorktreePaths(script, root string) string {
	if script == "" || len(script) > maxProjectionScriptBytes {
		return script
	}
	// The public bash action wraps the real script as "bash <script>".
	if inner, ok := strings.CutPrefix(script, "bash "); ok {
		if projected := projectShellLine(inner, root); projected != inner {
			return "bash " + projected
		}
	}
	// An explicit literal shell -c operand (the Codex "bash -lc '…'"
	// shape) is unwrapped once and projected in place, without executing
	// or interpreting anything beyond the literal text.
	if file, err := syntax.NewParser().Parse(strings.NewReader(script), ""); err == nil && len(file.Stmts) == 1 {
		if call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr); ok {
			if name, _ := commandName(call.Args[0]); name == "bash" || name == "sh" || name == "zsh" {
				if inner, start, end, ok := unwrapShellOperand(file); ok {
					if projected := projectShellLine(inner, root); projected != inner {
						// Keep the operand quoting of the script text.
						operand := call.Args[len(call.Args)-1]
						if _, quoted, _ := wordOperandQuoted(operand); quoted {
							projected = shellQuotedText(projected)
						}
						return spliceReplacements(script, []projectionReplacement{{start, end, projected}})
					}
				}
				return script
			}
		}
	}
	return projectShellLine(script, root)
}

type projectionReplacement struct {
	start, end uint
	text       string
}

func projectShellLine(script, root string) string {
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	if err != nil {
		return script
	}
	var replacements []projectionReplacement
	collect := func(word *syntax.Word) {
		text, ok := projectOperandWord(word, root)
		if !ok {
			return
		}
		start, end := word.Pos().Offset(), word.End().Offset()
		for _, existing := range replacements {
			if start < existing.end && existing.start < end {
				return
			}
		}
		replacements = append(replacements, projectionReplacement{start, end, text})
	}
	projectStmts(file.Stmts, root, collect)
	return spliceReplacements(script, replacements)
}

func spliceReplacements(script string, replacements []projectionReplacement) string {
	if len(replacements) == 0 {
		return script
	}
	slices.SortFunc(replacements, func(a, b projectionReplacement) int { return cmp.Compare(a.start, b.start) })
	var projected strings.Builder
	offset := uint(0)
	for _, r := range replacements {
		projected.WriteString(script[offset:r.start])
		projected.WriteString(r.text)
		offset = r.end
	}
	projected.WriteString(script[offset:])
	return projected.String()
}

// unwrapShellOperand decodes the single script operand of one leading
// literal bash/sh/zsh -c call, reporting its span in the parsed text.
func unwrapShellOperand(file *syntax.File) (string, uint, uint, bool) {
	if len(file.Stmts) != 1 {
		return "", 0, 0, false
	}
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return "", 0, 0, false
	}
	switch name, _ := commandName(call.Args[0]); name {
	case "bash", "sh", "zsh":
	default:
		return "", 0, 0, false
	}
	inner := literalShellOperand(call.Args[1:])
	if inner == "" {
		return "", 0, 0, false
	}
	return inner, call.Args[len(call.Args)-1].Pos().Offset(), call.Args[len(call.Args)-1].End().Offset(), true
}

// diagnosticPathPattern matches a conservative absolute path token in plain
// diagnostic text: no whitespace, quotes, shell metacharacters or redirects.
var diagnosticPathPattern = regexp.MustCompile(`/[^\s"'<>&|;` + "`" + `]{3,}`)

var diagnosticLineInfo = regexp.MustCompile(`(?::\d+)+$`)

var diagnosticQuotedPathPattern = regexp.MustCompile(`"[^"\n]{2,1000}"|'[^'\n]{2,1000}'`)

// ProjectDiagnosticPaths rewrites absolute path tokens under root in
// already redacted, single-line diagnostic text, keeping a trailing
// file:line[:column] locator and sentence punctuation intact. Quoted
// tokens are matched whole first, so a path with spaces inside quotes
// projects as one operand; bare tokens keep the conservative split.
func ProjectDiagnosticPaths(root, text string) string {
	if root == "" || text == "" || !strings.Contains(text, "/") {
		return text
	}
	var projected strings.Builder
	offset := 0
	for _, match := range diagnosticQuotedPathPattern.FindAllStringIndex(text, -1) {
		inner := text[match[0]+1 : match[1]-1]
		// The locator may sit outside the quotes: "/wt/my dir/x.go":3.
		body, locator := inner, ""
		for body != "" {
			if tail := diagnosticLineInfo.FindString(body); tail != "" && tail != body {
				locator = tail + locator
				body = body[:len(body)-len(tail)]
				continue
			}
			if last := body[len(body)-1]; strings.IndexByte(".,:;)", last) >= 0 {
				locator = string(last) + locator
				body = body[:len(body)-1]
				continue
			}
			break
		}
		relative := worktreeRelative(root, body)
		if relative == "" {
			continue
		}
		if strings.HasPrefix(relative, "-") || strings.HasPrefix(relative, "~") {
			relative = "./" + relative
		}
		projected.WriteString(text[offset:match[0]])
		projected.WriteString(shellQuotedText(relative))
		projected.WriteString(locator)
		offset = match[1]
	}
	for _, match := range diagnosticPathPattern.FindAllStringIndex(text, -1) {
		if match[0] < offset && match[1] <= offset {
			continue
		}
		if match[1]-match[0] > 4096 {
			continue
		}
		token := text[match[0]:match[1]]
		// Peel trailing line/column locators and punctuation off the token;
		// they are re-appended after the projected path.
		body, locator := token, ""
		for body != "" {
			if tail := diagnosticLineInfo.FindString(body); tail != "" && tail != body {
				locator = tail + locator
				body = body[:len(body)-len(tail)]
				continue
			}
			if last := body[len(body)-1]; strings.IndexByte(".,:;)'\"", last) >= 0 {
				locator = string(last) + locator
				body = body[:len(body)-1]
				continue
			}
			break
		}
		relative := worktreeRelative(root, body)
		if relative == "" {
			continue
		}
		projected.WriteString(text[offset:match[0]])
		projected.WriteString(relative)
		projected.WriteString(locator)
		offset = match[1]
	}
	if offset == 0 {
		return text
	}
	projected.WriteString(text[offset:])
	return projected.String()
}
