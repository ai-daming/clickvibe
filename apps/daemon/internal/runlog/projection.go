package runlog

import (
	"cmp"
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
// ".". Nothing here executes commands, stats the filesystem, or infers a
// root from checkout names; unproven or ambiguous paths stay untouched so
// the existing conservative redaction downstream still applies.

// maxProjectionScriptBytes bounds the shell parse for projection, matching
// the command-kind budget.
const maxProjectionScriptBytes = maxCommandKindScriptBytes

// worktreeRelative returns the path made relative to root when the path is
// proven to live inside the worktree, or "" otherwise.
func worktreeRelative(root, path string) string {
	root = strings.TrimRight(filepath.Clean(root), "/")
	if root == "" || root == "." || !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return ""
	}
	relative, err := filepath.Rel(root, filepath.Clean(path))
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

// projectShellQuoting: characters outside the safe word set force a quoted
// replacement. Unquoted glob metacharacters stay unquoted so a relative
// pattern still matches the same files; anything ambiguous stays untouched.
const shellSafeWord = `A-Za-z0-9@/._+:~`

var shellUnsafeRune = regexp.MustCompile(`[^` + shellSafeWord + `*?-]`)

func shellWordText(relative string, allowGlob bool) (string, bool) {
	if relative == "." {
		return ".", true
	}
	if allowGlob {
		// A pattern cannot be quoted without changing its meaning; spaces or
		// quotes next to an unquoted glob are ambiguous, so leave them be.
		if strings.ContainsAny(relative, " \t'\"") {
			return "", false
		}
		return relative, true
	}
	if !shellUnsafeRune.MatchString(relative) {
		return relative, true
	}
	return "'" + strings.ReplaceAll(relative, "'", `'\''`) + "'", true
}

// wordOperand decodes a word composed only of literal and quoted-literal
// parts. Words with expansions, arithmetic or nested commands cannot be
// decoded reliably and are rejected. The second result reports whether any
// glob metacharacter appeared outside quotes.
func wordOperand(word *syntax.Word) (string, bool, bool) {
	var operand strings.Builder
	glob := false
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			if !appendProjectionLiteral(&operand, part.Value) {
				return "", false, false
			}
			glob = glob || strings.ContainsAny(part.Value, "*?[]{")
		case *syntax.SglQuoted:
			if part.Dollar {
				return "", false, false
			}
			operand.WriteString(part.Value)
		case *syntax.DblQuoted:
			if part.Dollar {
				return "", false, false
			}
			for _, child := range part.Parts {
				literal, ok := child.(*syntax.Lit)
				if !ok || !appendProjectionLiteral(&operand, literal.Value) {
					return "", false, false
				}
			}
		default:
			return "", false, false
		}
	}
	return operand.String(), glob, true
}

func appendProjectionLiteral(operand *strings.Builder, value string) bool {
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b == '\\' {
			i++
			if i == len(value) {
				return false
			}
			operand.WriteByte(value[i])
			continue
		}
		// An unescaped dollar can be joined with a following parameter name
		// by the parser; the decoded word is then not the displayed text.
		if b == '$' {
			return false
		}
		operand.WriteByte(b)
	}
	return true
}

// ProjectWorktreePaths rewrites shell word operands that are absolute paths
// under root to worktree-relative text, preserving statement boundaries,
// quotes and options. Anything that does not parse, expands, or is not
// proven inside the worktree is returned unchanged.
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
	syntax.Walk(file, func(node syntax.Node) bool {
		word, ok := node.(*syntax.Word)
		if !ok {
			return true
		}
		operand, glob, ok := wordOperand(word)
		if !ok || !filepath.IsAbs(operand) {
			return true
		}
		relative := worktreeRelative(root, operand)
		if relative == "" {
			return true
		}
		text, ok := shellWordText(relative, glob)
		if !ok {
			return true
		}
		start, end := word.Pos().Offset(), word.End().Offset()
		for _, existing := range replacements {
			if start < existing.end && existing.start < end {
				return true
			}
		}
		replacements = append(replacements, replacement{start, end, text})
		return true
	})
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

var diagnosticLineInfo = regexp.MustCompile(`^(?::\d+)*`)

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
