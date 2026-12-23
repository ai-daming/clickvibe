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
	// The only hard exit-evidence anchors are explicit error frames printed
	// by the Codex CLI / its wrapper. Any other line — however many failure
	// keywords it contains — is task echo or commentary and never decides a
	// classification; the CLI path removes known echoed stdin separately.
	// The uppercase tracing/main forms are case-sensitive; the lowercase
	// `error:` form is accepted with its colon only, so ordinary prose never
	// becomes an error line by mentioning the word "error".
	codexUpperErrorFrame = regexp.MustCompile(`^\s*(?:ERROR|FATAL|PANIC)\b`)
	codexLowerErrorFrame = regexp.MustCompile(`(?i)^\s*(?:error|fatal|panic)\s*:`)
	// Timestamped WARN/INFO records and progress-only transport lines
	// (reconnect / retry / HTTPS switch) carry no exit cause by themselves
	// and are dropped; a timestamped ERROR/FATAL record stays an anchor.
	codexProgressLine = regexp.MustCompile(`(?i)^\s*(?:reconnect|retry|switch)\w*\b|^\s*(?:waiting for retry)\b`)
	codexWarnFrame    = regexp.MustCompile(`(?i)^\s*(?:WARN|WARNING)\b`)
)

type codexLineRole uint8

const (
	codexLineOther codexLineRole = iota
	codexLineIgnored
	codexLineAnchor
)

func codexArgv(argv []string) bool {
	return len(argv) > 0 && strings.EqualFold(filepath.Base(argv[0]), "codex")
}

func classifyCodexEvidenceLine(line string) codexLineRole {
	if strings.TrimSpace(line) == "" {
		return codexLineIgnored
	}
	if codexSkillWarning.MatchString(line) {
		return codexLineIgnored
	}
	if m := codexLogPrefix.FindStringSubmatch(line); m != nil {
		if m[1] == "ERROR" || m[1] == "FATAL" {
			// A timestamped ERROR/FATAL line is the CLI's own error record
			// even when its wording is not a recognized frame.
			return codexLineAnchor
		}
		// Timestamped TRACE/DEBUG/INFO/WARN records are progress or noise.
		return codexLineIgnored
	}
	if codexUpperErrorFrame.MatchString(line) || codexLowerErrorFrame.MatchString(line) {
		return codexLineAnchor
	}
	if codexProgressLine.MatchString(line) || codexWarnFrame.MatchString(line) {
		return codexLineIgnored
	}
	// Everything else — including echoed task lines that merely mention
	// failure keywords — is kept as context but never anchors the selection.
	return codexLineOther
}

// SelectModelFailureEvidence returns the actual terminal exit evidence from
// a model CLI failure text. For Codex it starts at the last explicit error
// frame and skips nonfatal skill warnings plus warning/progress records. A
// bare `exit status N` wrapper line or a line that merely contains failure
// keywords is never an anchor: with no error frame the text keeps its whole
// (noise-filtered) content, so standalone bare timeouts and refusals still
// classify while echoed task text cannot manufacture a cause. Callers that
// know the prompt (the CLI path) drop the echoed stdin before selecting.
// It returns the text unchanged for every other CLI.
//
// ClassifyModelFailure applies the same selection before matching, so a
// direct call and the command runner's failure path judge the same cause.
func SelectModelFailureEvidence(argv []string, text string) string {
	if !codexArgv(argv) || text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	roles := make([]codexLineRole, len(lines))
	lastAnchor := -1
	trimmed := false
	for i, line := range lines {
		role := classifyCodexEvidenceLine(line)
		roles[i] = role
		if role == codexLineIgnored {
			trimmed = true
		}
		if role == codexLineAnchor {
			lastAnchor = i
		}
	}
	if lastAnchor < 0 {
		if !trimmed {
			return text
		}
		var out []string
		for i, line := range lines {
			if roles[i] != codexLineIgnored {
				out = append(out, line)
			}
		}
		if len(out) == 0 {
			return ""
		}
		return strings.Join(out, "\n")
	}
	var out []string
	for i := lastAnchor; i < len(lines); i++ {
		if roles[i] != codexLineIgnored {
			out = append(out, lines[i])
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n")
}
