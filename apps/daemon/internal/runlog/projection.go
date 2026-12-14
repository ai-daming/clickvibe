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
	current := root
	for i, segment := range strings.Split(relative, "/") {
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
		if i < len(strings.Split(relative, "/"))-1 && !info.IsDir() {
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
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || relative == ".." || strings.HasPrefix(relative, "../") {
		return ""
	}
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
const shellSafeWord = `A-Za-z0-9@/._+:~`

func shellQuotedText(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// decodeLiteral decodes an mvdan Lit value (escapes are retained in Lit)
// into the displayed operand text. An unescaped dollar is rejected: the
// parser can join it with a following parameter name, so the decoded word
// would not be the displayed text.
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

// projectOperandWord rewrites one word; see ProjectWorktreePaths.
func projectOperandWord(word *syntax.Word, root string) (string, bool) {
	if len(word.Parts) != 1 {
		return "", false
	}
	quoted := false
	var operand string
	switch part := word.Parts[0].(type) {
	case *syntax.Lit:
		text, ok := decodeLiteral(part.Value)
		if !ok {
			return "", false
		}
		operand = text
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
		text, ok := decodeLiteral(literal.Value)
		if !ok {
			return "", false
		}
		operand, quoted = text, true
	default:
		return "", false
	}
	if !filepath.IsAbs(operand) {
		return "", false
	}
	relative := worktreeRelative(root, operand)
	if relative == "" {
		return "", false
	}
	if quoted {
		// Quoted source: the replacement must stay a literal, so it is
		// re-quoted even when it would be a safe bare word.
		return shellQuotedText(relative), true
	}
	if strings.ContainsAny(relative, " \t'\"") {
		// An unquoted word cannot be re-quoted without changing glob
		// behaviour, and spaces or quotes in an unquoted word are ambiguous,
		// so leave it untouched.
		return "", false
	}
	return relative, true
}

// projectCmd collects projections for command-argument words (never the
// command word itself, so an executable under the root keeps its text and
// the action's visibility gate is not widened) and for redirection targets.
func projectCmd(cmd syntax.Command, root string, collect func(*syntax.Word)) {
	switch cmd := cmd.(type) {
	case *syntax.CallExpr:
		for _, word := range cmd.Args[min(1, len(cmd.Args)):] {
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
	for _, redir := range stmt.Redirs {
		if redir.Word != nil {
			collect(redir.Word)
		}
	}
	if stmt.Cmd != nil {
		projectCmd(stmt.Cmd, root, collect)
	}
}

// ProjectWorktreePaths rewrites shell word operands that are absolute paths
// under root to worktree-relative text, preserving statement boundaries,
// quoting, argument positions and glob semantics. The command word itself,
// assignment values, loop word lists, case patterns, and anything that does
// not parse, expands, or is not proven inside the worktree stay unchanged,
// so the action's visibility gate is not widened.
func ProjectWorktreePaths(script, root string) string {
	if script == "" || len(script) > maxProjectionScriptBytes {
		return script
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	if err != nil {
		return script
	}
	type replacement struct {
		start, end uint
		text       string
	}
	var replacements []replacement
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
		replacements = append(replacements, replacement{start, end, text})
	}
	projectStmts(file.Stmts, root, collect)
	if len(replacements) == 0 {
		return script
	}
	slices.SortFunc(replacements, func(a, b replacement) int { return cmp.Compare(a.start, b.start) })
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

// diagnosticPathPattern matches a conservative absolute path token in plain
// diagnostic text: no whitespace, quotes, shell metacharacters or redirects.
var diagnosticPathPattern = regexp.MustCompile(`/[^\s"'<>&|;` + "`" + `]{3,}`)

var diagnosticLineInfo = regexp.MustCompile(`(?::\d+)+$`)

// ProjectDiagnosticPaths rewrites absolute path tokens under root in
// already redacted, single-line diagnostic text, keeping a trailing
// file:line[:column] locator and sentence punctuation intact.
func ProjectDiagnosticPaths(root, text string) string {
	if root == "" || text == "" || !strings.Contains(text, "/") {
		return text
	}
	var projected strings.Builder
	offset := 0
	for _, match := range diagnosticPathPattern.FindAllStringIndex(text, -1) {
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
