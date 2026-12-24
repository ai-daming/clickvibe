package team

import (
	"slices"
	"strings"
)

var (
	claudeReadOnlyTools = map[string]bool{"read": true, "grep": true, "glob": true}
	piReadOnlyTools     = map[string]bool{"read": true, "grep": true, "find": true, "ls": true}
)

// readOnlyBoardArgv returns a copy of argv narrowed to read-only built-in
// tools and read-only native sandboxing for supported CLIs. Unknown wrapper
// commands keep their argv and rely on MCP narrowing plus the OS sandbox.
func readOnlyBoardArgv(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	switch nativeCLIFor(argv) {
	case nativeCLIClaude:
		return readOnlyClaudeArgv(argv)
	case nativeCLICodex:
		return readOnlyCodexArgv(argv)
	case nativeCLIPi:
		return readOnlyPiArgv(argv)
	default:
		return append([]string(nil), argv...)
	}
}

func filterCSVTools(raw string, allowed map[string]bool, keepMCP bool) string {
	var kept []string
	for _, part := range strings.Split(raw, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			continue
		}
		low := strings.ToLower(tok)
		if allowed[low] || (keepMCP && strings.HasPrefix(low, "mcp__")) {
			kept = append(kept, tok)
		}
	}
	return strings.Join(kept, ",")
}

func readOnlyClaudeArgv(argv []string) []string {
	out := make([]string, 0, len(argv)+2)
	hasTools, hasAllowed := false, false
	var allowedBuiltins []string
	seenSep := false
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if !seenSep && a == "--" {
			seenSep = true
			out = append(out, a)
			continue
		}
		if seenSep {
			out = append(out, a)
			continue
		}
		switch {
		case a == "--tools" && i+1 < len(argv):
			hasTools = true
			i++
			out = append(out, a, filterCSVTools(argv[i], claudeReadOnlyTools, false))
		case strings.HasPrefix(a, "--tools="):
			hasTools = true
			out = append(out, "--tools="+filterCSVTools(strings.TrimPrefix(a, "--tools="), claudeReadOnlyTools, false))
		case (a == "--allowedTools" || a == "--allowed-tools") && i+1 < len(argv):
			hasAllowed = true
			var kept []string
			j := i + 1
			for j < len(argv) && argv[j] != "--" && !strings.HasPrefix(argv[j], "-") {
				if f := filterCSVTools(argv[j], claudeReadOnlyTools, true); f != "" {
					kept = append(kept, f)
				}
				if fb := filterCSVTools(argv[j], claudeReadOnlyTools, false); fb != "" {
					allowedBuiltins = append(allowedBuiltins, strings.Split(fb, ",")...)
				}
				j++
			}
			if len(kept) > 0 {
				out = append(out, a)
				out = append(out, kept...)
			}
			i = j - 1
		case strings.HasPrefix(a, "--allowedTools=") || strings.HasPrefix(a, "--allowed-tools="):
			hasAllowed = true
			k, v, _ := strings.Cut(a, "=")
			if f := filterCSVTools(v, claudeReadOnlyTools, true); f != "" {
				out = append(out, k+"="+f)
			}
			if fb := filterCSVTools(v, claudeReadOnlyTools, false); fb != "" {
				allowedBuiltins = append(allowedBuiltins, strings.Split(fb, ",")...)
			}
		default:
			out = append(out, a)
		}
	}
	if !hasTools {
		toolsVal := "Read,Grep,Glob"
		if hasAllowed {
			toolsVal = dedupeJoined(allowedBuiltins)
		}
		out = insertBeforeSeparator(out, "--tools", toolsVal)
	}
	return out
}

func readOnlyCodexArgv(argv []string) []string {
	out := make([]string, 0, len(argv)+2)
	hasSandbox := false
	execIdx := -1
	seenSep := false
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if !seenSep && a == "--" {
			seenSep = true
			out = append(out, a)
			continue
		}
		if seenSep {
			out = append(out, a)
			continue
		}
		switch {
		case a == "exec" && execIdx < 0:
			execIdx = len(out)
			out = append(out, a)
		case a == "--full-auto" || a == "--dangerously-bypass-approvals-and-sandbox":
			// Never permit bypass flags during an idle read-only visit.
		case (a == "--sandbox" || a == "-s") && i+1 < len(argv):
			hasSandbox = true
			i++
			out = append(out, a, "read-only")
		case strings.HasPrefix(a, "--sandbox="):
			hasSandbox = true
			out = append(out, "--sandbox=read-only")
		default:
			out = append(out, a)
		}
	}
	if !hasSandbox {
		if execIdx >= 0 {
			res := make([]string, 0, len(out)+2)
			res = append(res, out[:execIdx+1]...)
			res = append(res, "--sandbox", "read-only")
			res = append(res, out[execIdx+1:]...)
			return res
		}
		return insertBeforeSeparator(out, "--sandbox", "read-only")
	}
	return out
}

func readOnlyPiArgv(argv []string) []string {
	out := make([]string, 0, len(argv)+2)
	hasTools := false
	seenSep := false
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if !seenSep && a == "--" {
			seenSep = true
			out = append(out, a)
			continue
		}
		if seenSep {
			out = append(out, a)
			continue
		}
		switch {
		case (a == "--tools" || a == "-t") && i+1 < len(argv):
			hasTools = true
			i++
			out = append(out, a, filterCSVTools(argv[i], piReadOnlyTools, false))
		case strings.HasPrefix(a, "--tools="):
			hasTools = true
			out = append(out, "--tools="+filterCSVTools(strings.TrimPrefix(a, "--tools="), piReadOnlyTools, false))
		default:
			out = append(out, a)
		}
	}
	if !hasTools {
		out = insertBeforeSeparator(out, "--tools", "read,grep,find,ls")
	}
	return out
}

func insertBeforeSeparator(argv []string, extra ...string) []string {
	idx := slices.Index(argv, "--")
	if idx < 0 {
		return append(argv, extra...)
	}
	out := make([]string, 0, len(argv)+len(extra))
	out = append(out, argv[:idx]...)
	out = append(out, extra...)
	out = append(out, argv[idx:]...)
	return out
}

func dedupeJoined(items []string) string {
	var seen []string
	for _, s := range items {
		if s != "" && !slices.Contains(seen, s) {
			seen = append(seen, s)
		}
	}
	return strings.Join(seen, ",")
}
