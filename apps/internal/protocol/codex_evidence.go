package protocol

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Codex exit-evidence selection (#806). A real `codex exec` failure log can
// carry the echoed task prompt, nonfatal system-skill installation warnings
// ("codex_skills_extension ... Operation not permitted"), reconnect/transport
// progress lines and finally the terminal error. Classification and the
// user-facing diagnostic must judge the actual exit evidence, not the echoed
// task or startup noise — while other model CLIs keep their existing
// whole-text behavior unchanged.

var (
	codexLogPrefix = regexp.MustCompile(`^\s*\d{4}-\d{2}-\d{2}T\S+\s+(TRACE|DEBUG|INFO|WARN|ERROR|FATAL)\b`)
	// codexSkillWarning matches the nonfatal install warning emitted for the
	// system skills extension: its EPERM text is not the CLI exit cause.
	codexSkillWarning = regexp.MustCompile(`(?i)codex_skills_extension`)
	// Explicit error frames printed by the Codex CLI / its wrapper. The
	// uppercase tracing/main forms are case-sensitive; the lowercase `error:`
	// form is accepted with its colon only, so ordinary prose never becomes
	// an error line by mentioning the word "error".
	codexUpperErrorFrame = regexp.MustCompile(`^\s*(?:ERROR|FATAL|PANIC)\b`)
	codexLowerErrorFrame = regexp.MustCompile(`(?i)^\s*(?:error|fatal|panic)\s*:`)
	codexExitStatusFrame = regexp.MustCompile(`^\s*exit status \d+\b`)
	codexWarnFrame       = regexp.MustCompile(`(?i)^\s*(?:WARN|WARNING)\b`)
	// Progress-only transport lines (reconnect / retry / HTTPS switch) carry
	// no exit cause by themselves and are skipped when they are not an error
	// frame; an error line mentioning reconnect is still kept.
	codexProgressLine = regexp.MustCompile(`(?i)^\s*(?:reconnect|retry|switch)\w*\b|^\s*(?:waiting for retry)\b`)
)

type codexLineRole uint8

const (
	codexLineOther codexLineRole = iota
	codexLineIgnored
	codexLineSoft // a warning/progress record: used only when no harder anchor exists
	codexLineAnchor
)

func codexArgv(argv []string) bool {
	return len(argv) > 0 && strings.EqualFold(filepath.Base(argv[0]), "codex")
}

// codexFailureWording reports whether one line names a known model-failure
// cause (auth/permission, billing, rate/quota, outage, timeout or network).
func codexFailureWording(line string) bool {
	return modelAuthPermanentPatterns.MatchString(line) ||
		modelBillingPatterns.MatchString(line) ||
		zhipuCode1308Pattern.MatchString(line) ||
		zhipuCode1302Pattern.MatchString(line) ||
		zhipuQuotaText.MatchString(line) ||
		bare429Pattern.MatchString(line) ||
		openaiLimitPattern.MatchString(line) ||
		anthropicLimitPattern.MatchString(line) ||
		anthropicOverloadPattern.MatchString(line) ||
		genericRateLimitPattern.MatchString(line) ||
		TransientWording(line)
}

func classifyCodexEvidenceLine(line string) codexLineRole {
	if strings.TrimSpace(line) == "" {
		return codexLineIgnored
	}
	if codexSkillWarning.MatchString(line) {
		return codexLineIgnored
	}
	if m := codexLogPrefix.FindStringSubmatch(line); m != nil {
		switch m[1] {
		case "ERROR", "FATAL":
			// A timestamped ERROR/FATAL line is the CLI's own error record
			// even when its wording is not in the shared table.
			return codexLineAnchor
		}
		if codexFailureWording(line) {
			// Timestamped warnings/info that carry a failure wording may be
			// nonfatal startup/reconnect noise; only use them if no real
			// error anchor exists in the log.
			return codexLineSoft
		}
		return codexLineIgnored
	}
	if codexUpperErrorFrame.MatchString(line) ||
		codexLowerErrorFrame.MatchString(line) ||
		codexExitStatusFrame.MatchString(line) {
		return codexLineAnchor
	}
	if codexFailureWording(line) {
		if codexWarnFrame.MatchString(line) || codexProgressLine.MatchString(line) {
			return codexLineSoft
		}
		return codexLineAnchor
	}
	if codexProgressLine.MatchString(line) || codexWarnFrame.MatchString(line) {
		return codexLineIgnored
	}
	return codexLineOther
}

// SelectModelFailureEvidence returns the actual terminal exit evidence from
// a model CLI failure text. For Codex it starts at the last explicit error
// anchor and skips nonfatal skill warnings plus warning/progress records, so
// echoed task/issue text, startup skill warnings and earlier reconnect logs
// cannot decide the classification or bury the terminal cause in the
// diagnostic. It returns the text unchanged for every other CLI and when no
// Codex error anchor or warning evidence exists and nothing was filtered.
//
// ClassifyModelFailure applies the same selection before matching, so a
// direct call and the command runner's failure path judge the same cause.
func SelectModelFailureEvidence(argv []string, text string) string {
	if !codexArgv(argv) || text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	roles := make([]codexLineRole, len(lines))
	lastAnchor, lastSoft := -1, -1
	trimmed := false
	for i, line := range lines {
		role := classifyCodexEvidenceLine(line)
		roles[i] = role
		if role == codexLineIgnored || role == codexLineSoft {
			trimmed = true
		}
		switch role {
		case codexLineAnchor:
			lastAnchor = i
		case codexLineSoft:
			lastSoft = i
		}
	}
	start, anchorRole := lastAnchor, codexLineAnchor
	if start < 0 {
		start, anchorRole = lastSoft, codexLineSoft
	}
	if start < 0 {
		if !trimmed {
			return text
		}
		var out []string
		for i, line := range lines {
			if roles[i] == codexLineIgnored || roles[i] == codexLineSoft {
				continue
			}
			out = append(out, line)
		}
		if len(out) == 0 {
			return ""
		}
		return strings.Join(out, "\n")
	}
	var out []string
	for i := start; i < len(lines); i++ {
		role := roles[i]
		if role == codexLineIgnored {
			continue
		}
		if role == codexLineSoft && anchorRole == codexLineAnchor && i != start {
			continue
		}
		out = append(out, lines[i])
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n")
}
