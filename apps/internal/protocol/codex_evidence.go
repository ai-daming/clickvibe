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
	// A progress/warn record that also carries an error frame mid-line is
	// not safe to drop wholesale: the real terminal error may share the
	// line with reconnect padding, so such lines stay as context.
	codexMidErrorFrame = regexp.MustCompile(`(?i)(?:error|fatal|panic)\s*:`)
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
		if codexMidErrorFrame.MatchString(line) {
			return codexLineOther
		}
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
// keywords is never an anchor: with no error frame the selection keeps the
// trailing run of non-noise lines, so standalone bare timeouts and refusals
// still classify while echoed task text cannot manufacture a cause. Callers
// that know the prompt (the CLI path) drop the echoed stdin before
// selecting. It returns the text unchanged for every other CLI.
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
	for i, line := range lines {
		role := classifyCodexEvidenceLine(line)
		roles[i] = role
		if role == codexLineAnchor {
			lastAnchor = i
		}
	}
	if lastAnchor < 0 {
		// No explicit error frame: the exit cause still sits at the end of
		// the log, so the selection keeps the trailing run of kept lines
		// after the last noise record instead of the whole filtered text —
		// a bare timeout or refusal classifies as before, while earlier
		// commentary never enters the diagnostic.
		end := -1
		for i := len(lines) - 1; i >= 0; i-- {
			if roles[i] != codexLineIgnored {
				end = i
				break
			}
		}
		if end < 0 {
			return ""
		}
		start := end
		for start > 0 && roles[start-1] != codexLineIgnored {
			start--
		}
		return strings.Join(lines[start:end+1], "\n")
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
