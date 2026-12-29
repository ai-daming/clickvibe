package checkenv

// Shared conservative shell-command parsing for sh -c entries and worker
// commands (#1030): only a single bare command or a literal
// `cd <relative-path> && <single command>` is recognized. Variables,
// substitutions, pipes, redirects, globbing, quoting and compound
// statements stay unknown and never influence tool selection.

import (
	"path"
	"strings"
)

// ParseSimpleCommand parses the conservative shell -c forms used by worker
// commands and configured checks: a single bare command, or
// `cd <literal-path> && <single command>`. It returns the command argv and
// the effective working directory relative to dir. Any shell quoting,
// variable, command substitution, pipe, redirect, newline or other command
// separator, additional separator or second command yields ok=false.
// Tokens are plain shell words with no metacharacters; the caller treats a
// false result as dynamic/unknown.
func ParseSimpleCommand(cmd, dir string) (tokens []string, workdir string, ok bool) {
	if strings.ContainsAny(cmd, "\r\n") {
		// A newline is a shell command separator; whitespace collapsing in
		// the token split below must not merge two commands into one.
		return nil, "", false
	}
	if dir == "" {
		dir = "."
	}
	fields := strings.Fields(strings.TrimSpace(cmd))
	if len(fields) == 0 {
		return nil, "", false
	}
	for _, f := range fields {
		if f == "&&" {
			continue
		}
		if !plainShellToken(f) {
			return nil, "", false
		}
	}
	if fields[0] == "cd" {
		if len(fields) < 4 || fields[2] != "&&" {
			return nil, "", false
		}
		// "cd -" jumps to $OLDPWD: the effective directory is not the
		// literal in the command, so it is never a provable relative path.
		if fields[1] == "-" || !safeRelativeLiteralPath(fields[1]) {
			return nil, "", false
		}
		rest := fields[3:]
		for _, f := range rest {
			if f == "&&" {
				return nil, "", false
			}
		}
		if len(rest) == 0 || rest[0] == "cd" {
			return nil, "", false
		}
		return rest, path.Join(dir, fields[1]), true
	}
	for _, f := range fields {
		if f == "&&" {
			return nil, "", false
		}
	}
	return fields, dir, true
}

// plainShellToken reports whether a shell word is a plain literal token:
// letters, digits and the path/option punctuation used by ordinary tool
// commands, with no quoting, globbing, variables or shell operators.
func plainShellToken(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '/', c == '.', c == '-', c == '_', c == ':', c == '@', c == '=', c == '+', c == ',', c == '%':
		default:
			return false
		}
	}
	return true
}

// safeRelativeLiteralPath accepts a plain relative literal path that stays
// inside the snapshot copy (no absolute path or ".." component).
func safeRelativeLiteralPath(p string) bool {
	if p == "" || !simplePath(p) || path.IsAbs(p) || strings.HasPrefix(p, "/") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}
