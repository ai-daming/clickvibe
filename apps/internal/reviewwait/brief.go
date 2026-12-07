// Package reviewwait composes the visible prose of a review WAIT.
package reviewwait

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	unsafeAction = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_./-])/(?:approve|merge|rework|resume|cancel|steer|retry[-_]merge|resolve[-_][a-z0-9_-]+)\b|(?:回复|发送|输入)\s*[「『“](?:批准|同意合并|合并)[」』”]`)
	clauseEnd    = regexp.MustCompile(`[。！？；;]|[.!?](?:[ \t]+|$)`)
)

func HasUnsafeAction(text string) bool {
	return unsafeAction.MatchString(text)
}

// FilterUnsafeActions keeps complete clauses before the first unavailable action
// on a line and reports whether any text was removed.
func FilterUnsafeActions(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	filtered := false
	for i, line := range lines {
		at := unsafeAction.FindStringIndex(line)
		if at == nil {
			continue
		}
		filtered = true
		// The match can include punctuation immediately before the command.
		_, width := utf8.DecodeRuneInString(line[at[0]:])
		ends := clauseEnd.FindAllStringIndex(line[:at[0]+width], -1)
		lines[i] = ""
		if len(ends) == 0 {
			continue
		}
		prefix := strings.TrimRight(line[:ends[len(ends)-1][1]], " \t")
		switch {
		case strings.HasSuffix(prefix, "；"):
			prefix = strings.TrimRight(strings.TrimSuffix(prefix, "；"), " \t") + "。"
		case strings.HasSuffix(prefix, ";"):
			prefix = strings.TrimRight(strings.TrimSuffix(prefix, ";"), " \t") + "."
		}
		lines[i] = prefix
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), filtered
}

// Compose uses only sanitized, validated main parts. A missing or invalid brief
// is passed as empty. visible applies the caller's display bound to the brief.
// Recovery alongside a surviving brief uses a smaller shared allowance.
func Compose(brief, summary string, actionFiltered bool, bound func(string, int) string, visible func(string) string) (core string, summaryUsed bool) {
	switch {
	case brief == "":
		return summary, summary != ""
	case summary == "":
		return brief, false
	}
	if !actionFiltered {
		shown := visible(brief)
		if shown == brief || distinctClauses(strings.TrimSuffix(shown, "…"), summary) == "" {
			return brief, false
		}
	}
	const blankLine = "\n\n"
	// Reserve space within the producer's brief budget. Even the largest
	// escaped representation of this block fits ahead of card truncation.
	const available = 800 - len(blankLine)
	briefRunes := utf8.RuneCountInString(brief)
	summaryRunes := utf8.RuneCountInString(summary)
	if briefRunes+summaryRunes <= available {
		summary = distinctClauses(brief, summary)
		if summary == "" {
			return brief, false
		}
		if actionFiltered && !strings.ContainsRune(brief, '\n') {
			return brief + blankLine + summary, true
		}
		return summary + blankLine + brief, true
	}

	// Compare against the portion of the brief that can accompany the
	// cause. A matching clause in the clipped tail cannot replace it.
	summaryLimit := min(summaryRunes, max(available/2, available-briefRunes))
	visibleBrief := bound(brief, available-summaryLimit)
	comparableBrief := visibleBrief
	if visibleBrief != brief {
		comparableBrief = strings.TrimSuffix(visibleBrief, "…")
	}
	summary = distinctClauses(comparableBrief, summary)
	if summary == "" {
		return brief, false
	}
	return bound(summary, summaryLimit) + blankLine + visibleBrief, true
}

func clauseKey(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	// Treat a terminal semicolon and a full stop as equivalent when
	// filtering has changed the end of a clause.
	last, width := utf8.DecodeLastRuneInString(text)
	switch last {
	case '.', '。', ';', '；':
		return strings.TrimSpace(text[:len(text)-width])
	case '？':
		return text[:len(text)-width] + "?"
	case '！':
		return text[:len(text)-width] + "!"
	default:
		return text
	}
}

func clauses(line string) []string {
	var parts []string
	start := 0
	for _, end := range clauseEnd.FindAllStringIndex(line, -1) {
		parts = append(parts, line[start:end[1]])
		start = end[1]
	}
	if start < len(line) {
		parts = append(parts, line[start:])
	}
	return parts
}

func distinctClauses(brief, summary string) string {
	seen := make(map[string]bool)
	for _, line := range strings.Split(brief, "\n") {
		for _, part := range clauses(line) {
			seen[clauseKey(part)] = true
		}
	}
	lines := strings.Split(summary, "\n")
	for i, line := range lines {
		var kept strings.Builder
		for _, part := range clauses(line) {
			if key := clauseKey(part); key != "" && !seen[key] {
				kept.WriteString(part)
			}
		}
		lines[i] = kept.String()
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
