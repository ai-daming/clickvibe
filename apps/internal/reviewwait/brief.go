// Package reviewwait composes the visible prose of a review WAIT.
package reviewwait

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// LeadReplyHeading marks review WAIT notices whose natural-language replies return to Lead.
const LeadReplyHeading = "审查暂停。请回复情况，Lead 会核对后决定是否复审。"

var (
	unsafeAction = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_./-])/(?:approve|merge|rework|resume|cancel|steer|retry[-_]merge|resolve[-_][a-z0-9_-]+)\b|(?:回复|发送|输入)\s*[「『“](?:批准|同意合并|合并)[」』”]`)
	clauseEnd    = regexp.MustCompile(`[。！？；;]|[.!?](?:[ \t]+|$)`)
	reportTitle  = regexp.MustCompile(`^# PR #[0-9]+ 分析报告$`)
	reportField  = regexp.MustCompile(`^> \*\*(?:PR|审查基线|本轮触发|源码|分析时间)\*\*:[ \t]+\S|^> \*\*身份 / 模式\*\*: Review Agent / (?:first-review|re-review)$`)
	briefHeading = regexp.MustCompile(`^#{1,6}[ \t]+A\.[ \t]+决策简报$`)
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
// Display recovery compares complete clauses against the caller's real bound.
func Compose(brief, summary string, actionFiltered bool, bound func(string, int) string, visible func(string) string) (core string, summaryUsed bool) {
	switch {
	case brief == "":
		return summary, summary != ""
	case summary == "":
		return brief, false
	}
	if shown := visible(brief); shown != brief {
		summary = summaryAfterReportPreamble(summary)
		if summary == "" {
			return brief, false
		}
		retained, missing := sharedClippedClauses(brief, summary, shown)
		novel, loneClosingClause := summaryOnlyClauses(brief, summary)
		if core := recoverClippedClauses(brief, retained, append(missing, novel...), loneClosingClause, visible); core != "" {
			return core, true
		}
		if len(retained) != 0 || len(missing) != 0 {
			return brief, false
		}
	} else if !actionFiltered {
		return brief, false
	}

	// Use the bounded summary fallback after action removal or when a clean
	// clipped brief and its summary have no shared clauses.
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

// Match whole lines in the leading preamble of the embedded PR report
// template. The first substantive line (including a fence opener) ends
// recognition. Use this view only for clipped recovery, including shared
// matches, so framing cannot compete for space with complete clauses.
func summaryAfterReportPreamble(summary string) string {
	lines := strings.Split(summary, "\n")
	var metadata, decision bool
	for i, original := range lines {
		line := strings.TrimRight(original, " \t\r")
		switch {
		case line == "":
		case i == 0 && reportTitle.MatchString(line):
			metadata = true
		case metadata && reportField.MatchString(line):
		case metadata && line == "---":
			metadata = false
		case !decision && briefHeading.MatchString(line):
			metadata = false
			decision = true
		case line == "**身份：Review Agent**":
		case decision && (line == "## 结论" || line == "**建议动作**: WAIT"):
		default:
			return strings.Join(lines[i:], "\n")
		}
	}
	return ""
}

// sharedClippedClauses identifies matches in the original brief so a
// truncated fragment cannot be mistaken for a visible complete clause.
func sharedClippedClauses(brief, summary, shown string) (retained, missing []string) {
	full := visibleClauseKeys(brief, len(brief))
	shownKeys := visibleClauseKeys(brief, commonPrefixLen(brief, shown))
	for _, line := range strings.Split(summary, "\n") {
		for _, part := range clauses(line) {
			key := clauseKey(part)
			if full[key] == "" {
				continue
			}
			delete(full, key)
			if original := shownKeys[key]; original != "" {
				retained = append(retained, original)
			} else {
				missing = append(missing, strings.TrimSpace(part))
			}
		}
	}
	return retained, missing
}

// recoverClippedClauses returns an empty core when nothing can be recovered
// alongside the confirmed visible clauses.
func recoverClippedClauses(brief string, retained, recovery []string, preferClosingClause bool, visible func(string) string) string {
	if len(recovery) == 0 {
		return ""
	}

	// Keep the visible brief in place where possible. If introducing a
	// missing clause would displace a visible match at the edge, move that
	// match ahead of the cutoff too.
	join := func(prefix string) string {
		if rest := distinctClauses(prefix, brief); rest != "" {
			return prefix + "\n\n" + rest
		}
		return prefix
	}
	keepsMatches := func(candidate string, recovered []string) bool {
		keys := visibleClauseKeys(candidate, commonPrefixLen(candidate, visible(candidate)))
		for _, parts := range [][]string{retained, recovered} {
			for _, part := range parts {
				if keys[clauseKey(part)] == "" {
					return false
				}
			}
		}
		return true
	}
	candidate := join(strings.Join(recovery, "\n"))
	if !keepsMatches(candidate, recovery) {
		// A lone summary-only closing clause can carry a different account of
		// the cause. Reserve space for it after any clipped match that also
		// closes the original brief, and ahead of other clipped matches.
		if preferClosingClause && len(recovery) > 1 {
			last := len(recovery) - 1
			closing, clipped := recovery[last], recovery[:last]
			preferred := []string{closing}
			terminalKey := lastClauseKey(brief)
			for i, part := range clipped {
				if clauseKey(part) == terminalKey {
					preferred = append([]string{part, closing}, clipped[:i]...)
					clipped = clipped[i+1:]
					break
				}
			}
			recovery = append(preferred, clipped...)
		}
		// Give the confirmed visible clauses first claim on the budget.
		// A large missing clause need not prevent a later one from fitting.
		promoted := append([]string(nil), retained...)
		for _, part := range recovery {
			trial := strings.Join(append(promoted, part), "\n")
			if strings.HasPrefix(visible(trial+"\n\n…"), trial) {
				promoted = append(promoted, part)
			}
		}
		if len(promoted) == len(retained) {
			return ""
		}
		candidate = join(strings.Join(promoted, "\n"))
		if !keepsMatches(candidate, promoted[len(retained):]) {
			return ""
		}
	}
	return candidate
}

// summaryOnlyClauses also reports whether the sole distinct addition closes
// the summary, so recovery can give that compact account a place of its own.
func summaryOnlyClauses(brief, summary string) (added []string, loneClosingClause bool) {
	seen := visibleClauseKeys(brief, len(brief))
	var lastKey string
	for _, line := range strings.Split(summary, "\n") {
		for _, part := range clauses(line) {
			key := clauseKey(part)
			if key == "" {
				continue
			}
			lastKey = key
			if seen[key] == "" {
				seen[key] = part
				added = append(added, strings.TrimSpace(part))
			}
		}
	}
	return added, len(added) == 1 && clauseKey(added[0]) == lastKey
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

func lastClauseKey(text string) string {
	for text != "" {
		newline := strings.LastIndexByte(text, '\n')
		parts := clauses(text[newline+1:])
		for i := len(parts) - 1; i >= 0; i-- {
			if key := clauseKey(parts[i]); key != "" {
				return key
			}
		}
		if newline < 0 {
			break
		}
		text = text[:newline]
	}
	return ""
}

// commonPrefixLen returns the byte length of the longest common prefix of
// the original text and its clipped display form.
func commonPrefixLen(original, clipped string) int {
	n := min(len(original), len(clipped))
	i := 0
	for i < n && original[i] == clipped[i] {
		i++
	}
	return i
}

// visibleClauseKeys collects the normalized keys of clauses that end within
// limit bytes of the original text. A clause completed by a full original
// line ending counts, while a fragment cut short by truncation does not.
func visibleClauseKeys(original string, limit int) map[string]string {
	keys := make(map[string]string)
	offset := 0
	for _, line := range strings.Split(original, "\n") {
		at := 0
		for _, part := range clauses(line) {
			end := at + len(strings.TrimRight(part, " \t"))
			at += len(part)
			if offset+end > limit {
				return keys
			}
			if key := clauseKey(part); key != "" && keys[key] == "" {
				keys[key] = strings.TrimSpace(part)
			}
		}
		offset += len(line) + 1
	}
	return keys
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
