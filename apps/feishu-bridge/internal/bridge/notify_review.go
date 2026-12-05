package bridge

import (
	"encoding/json"
	"strings"
	"unicode"
)

// This file composes the two-layer review report (issue #239 review F3):
// a reviewer verdict stores a core layer (decision brief / findings) plus a
// technical evidence appendix, and the daemon folds only one selected field
// into each needs_input prompt. The Feishu card must show the core as the
// card body and keep the B appendix in the collapsible panel, without
// duplicating content across fields or exposing raw verdict JSON.
//
// The prompt prefixes mirror apps/daemon/internal/runner/review.go
// completeReview verbatim, so matching only accepts prompts the daemon
// actually generated for the persisted report.

const (
	// reviewRoundLimitPromptPrefix precedes safeAttentionReport(verdict.Summary)
	// when CHANGES_REQUIRED reaches the configured review round limit.
	reviewRoundLimitPromptPrefix = "达到配置的审查轮次上限。请确认如何处理以下审查发现。\n\n"
	// reviewWaitPromptPrefix precedes safeAttentionReport(brief), where brief
	// is the trimmed decisionBrief falling back to the summary when blank,
	// for a WAIT verdict that needs a human decision.
	reviewWaitPromptPrefix = "审查遇到需要人工处理的阻断。处理后回复即可重新审查。\n\n"

	reviewDecisionChangesRequired = "CHANGES_REQUIRED"
	reviewDecisionWait            = "WAIT"
)

// safeAttentionReport mirrors apps/daemon/internal/runner/prompts.go
// safeAttentionReport: the daemon assembles attention prompts from
// safeAttentionReport of a raw verdict field, so the bridge must apply the
// identical transform before comparing a prompt against a report field.
func safeAttentionReport(report string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.TrimSpace(report))
}

// visualReviewNewlines turns literal escaped newline pairs (double-escaped
// JSON from model output) into real newlines for display only; prompt
// matching always runs on the raw decoded field before this normalization.
func visualReviewNewlines(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\\r\\n", "\n"), "\\n", "\n")
}

// reviewFindingWire is one findings entry decoded tolerantly: strings and
// objects with a summary are usable content; numbers, objects without a
// summary, and other shapes contribute nothing (never raw JSON).
type reviewFindingWire struct {
	Summary string `json:"summary"`
}

// UnmarshalJSON accepts a string or an object with a summary member and
// ignores every other shape without failing the surrounding decode.
func (f *reviewFindingWire) UnmarshalJSON(raw []byte) error {
	if err := json.Unmarshal(raw, &f.Summary); err == nil {
		return nil
	}
	f.Summary = ""
	var obj struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil // unknown shape: skipped, never surfaced as raw JSON
	}
	f.Summary = obj.Summary
	return nil
}

// reviewFindingsWire collects findings entries; a wrong-typed findings
// member (not an array) simply yields no findings.
type reviewFindingsWire []reviewFindingWire

// UnmarshalJSON isolates per-entry decoding so one malformed element never
// hides the readable siblings.
func (l *reviewFindingsWire) UnmarshalJSON(raw []byte) error {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil // wrong-typed member: no findings, siblings unaffected
	}
	for _, entry := range entries {
		var finding reviewFindingWire
		_ = json.Unmarshal(entry, &finding)
		if strings.TrimSpace(finding.Summary) != "" {
			*l = append(*l, finding)
		}
	}
	return nil
}

// reviewVerdictWire is the tolerant wire projection of a review verdict,
// reusing reviewContentField so key folding and wrong-typed member
// isolation match the historical merge summary semantics.
type reviewVerdictWire struct {
	Decision      reviewContentField `json:"decision"`
	DecisionBrief reviewContentField `json:"decisionBrief"`
	Summary       reviewContentField `json:"summary"`
	Findings      reviewFindingsWire `json:"findings"`
	Structured    reviewFindingsWire `json:"structuredFindings"`
}

// decodeReviewVerdict unwraps the complete Markdown JSON envelope accepted
// by apps/daemon/internal/review/protocol.go Parse and decodes the verdict
// tolerantly. It matches the daemon review.Parse tagged-struct field
// semantics: keys fold case-insensitively (Unicode-aware, e.g. "Summary" or
// "ſummary" match "summary") with exact keys preferred, the last matching
// string in input order wins for a field, and null never clears a string
// already decoded into the same field. ok reports that a non-nil object was
// decoded; emptyObject reports that the candidate after the fence unwrap was
// only an empty object literal (whitespace tolerated). Legacy plain text,
// malformed or truncated JSON, and null return ok=false.
func decodeReviewVerdict(report string) (verdict *reviewVerdictWire, emptyObject, ok bool) {
	trimmed := strings.TrimSpace(report)
	if trimmed == "" {
		return nil, false, false
	}
	candidate := trimmed
	if body, opened := strings.CutPrefix(trimmed, "```json\n"); opened {
		inner, closed := strings.CutSuffix(body, "\n```")
		if !closed {
			return nil, false, false
		}
		candidate = inner
	}
	if err := json.Unmarshal([]byte(candidate), &verdict); err != nil || verdict == nil {
		return nil, false, false
	}
	return verdict, emptyObjectLiteral(candidate), true
}

// reviewFieldLayers splits one decoded verdict field into its core and B
// appendix with the existing fence-aware splitter, applying the visual
// newline normalization first so double-escaped appendix headings split.
func reviewFieldLayers(field reviewContentField) (core, appendix string) {
	if !field.usable || strings.TrimSpace(field.text) == "" {
		return "", ""
	}
	return splitAttentionAppendix(visualReviewNewlines(field.text))
}

// publicReviewFindings collects the concise public findings: the findings
// strings plus the structuredFindings summaries, blank and duplicate entries
// removed (the reviewer protocol repeats findings across both paths).
func publicReviewFindings(verdict *reviewVerdictWire) []string {
	seen := make(map[string]bool, len(verdict.Findings)+len(verdict.Structured))
	out := make([]string, 0, len(verdict.Findings)+len(verdict.Structured))
	for _, finding := range append(append([]reviewFindingWire{}, verdict.Findings...), verdict.Structured...) {
		text := strings.TrimSpace(finding.Summary)
		if text == "" || seen[text] {
			continue
		}
		seen[text] = true
		out = append(out, text)
	}
	return out
}

// reviewFindingsCore renders findings as a concise bullet list, skipping
// entries already contained in avoid (the generated prompt core), so a
// finding repeated by the report never appears twice.
func reviewFindingsCore(findings []string, avoid string) string {
	lines := make([]string, 0, len(findings))
	for _, finding := range findings {
		if avoid != "" && strings.Contains(avoid, finding) {
			continue
		}
		lines = append(lines, "- "+finding)
	}
	return strings.Join(lines, "\n")
}

// distinctPlainSummary returns a plain (unheaded) field text when it is
// usable, nonempty and distinct from the core already shown, so a separate
// readable summary survives as appendix content instead of being dropped.
func distinctPlainSummary(field reviewContentField, core string) string {
	if !field.usable {
		return ""
	}
	text := strings.TrimSpace(visualReviewNewlines(field.text))
	if text == "" || strings.Contains(core, text) {
		return "" // blank or already carried by the core
	}
	return text
}

// reviewApprovalLayers composes the ready_to_merge card layers from the
// persisted review report: the decision brief core when present, otherwise
// the summary core, with the B appendix retained from either field. A plain
// distinct unheaded summary next to a nonempty brief core with no headed
// appendix anywhere moves to the appendix; without a brief the plain
// historical summary stays the core. When neither field supplies a core,
// the concise public findings stand in, then the historical placeholder for
// a recognized review shape (retaining a B-only appendix); unknown shapes,
// malformed reports and legacy text keep the ordinary split of the trimmed
// original, with the placeholder when that is blank.
func reviewApprovalLayers(report string) (string, string) {
	verdict, emptyObject, ok := decodeReviewVerdict(report)
	if !ok {
		if strings.TrimSpace(report) == "" {
			return emptyReviewSummary, ""
		}
		return splitAttentionAppendix(report)
	}
	briefCore, briefAppendix := reviewFieldLayers(verdict.DecisionBrief)
	summaryCore, summaryAppendix := reviewFieldLayers(verdict.Summary)
	coreOut := briefCore
	coreFromBrief := coreOut != ""
	if coreOut == "" {
		coreOut = summaryCore
	}
	appendixOut := summaryAppendix
	if appendixOut == "" {
		appendixOut = briefAppendix
	}
	if coreOut == "" {
		if findings := reviewFindingsCore(publicReviewFindings(verdict), ""); findings != "" {
			return findings, appendixOut
		}
		if verdict.DecisionBrief.usable || verdict.Summary.usable || emptyObject {
			// Recognized review shape with no core (blank fields or B-only):
			// readable placeholder, retaining the appendix.
			return emptyReviewSummary, appendixOut
		}
		// Unknown shape: ordinary split of the original text.
		return splitAttentionAppendix(report)
	}
	if appendixOut == "" && coreFromBrief {
		appendixOut = distinctPlainSummary(verdict.Summary, coreOut)
	}
	return coreOut, appendixOut
}

// reviewNeedsInputLayers composes the needs_input card layers when the
// open prompt is exactly the daemon-generated review prompt for this
// report: literal runner prefix + safeAttentionReport of the raw selected
// field, matched before any visual newline normalization (the report is not
// decoded at all when the prompt carries neither prefix). CHANGES_REQUIRED
// round-limit prompts select the summary; WAIT prompts select the trimmed
// decisionBrief falling back to the summary when blank. The generated
// prompt stays the core. A WAIT prompt whose brief already supplies the A
// core never gains summary prose or findings; only the summary's headed B
// (or a distinct plain unheaded summary when no headed appendix exists)
// feeds the appendix. A summary-generated prompt gains an explicit distinct
// brief as complement, and findings only when neither applicable field
// supplies a core (the summary part of the prompt carried none). The B
// appendix of both layers stays out of the plain-text fallback. Any other
// prompt and any non-decodable report keep the ordinary prompt behavior.
func reviewNeedsInputLayers(report, prompt string) (string, string) {
	if !strings.HasPrefix(prompt, reviewRoundLimitPromptPrefix) &&
		!strings.HasPrefix(prompt, reviewWaitPromptPrefix) {
		return splitAttentionAppendix(prompt)
	}
	verdict, _, ok := decodeReviewVerdict(report)
	if !ok {
		return splitAttentionAppendix(prompt)
	}
	var prefix, body string
	briefSource := false
	switch verdict.Decision.text {
	case reviewDecisionChangesRequired:
		prefix, body = reviewRoundLimitPromptPrefix, safeAttentionReport(verdict.Summary.text)
	case reviewDecisionWait:
		prefix = reviewWaitPromptPrefix
		if strings.TrimSpace(verdict.DecisionBrief.text) != "" {
			body, briefSource = safeAttentionReport(verdict.DecisionBrief.text), true
		} else {
			body = safeAttentionReport(verdict.Summary.text)
		}
	default:
		return splitAttentionAppendix(prompt) // wrong verdict for either generated prompt
	}
	if body == "" || prompt != prefix+body {
		return splitAttentionAppendix(prompt) // stale, mismatched, arbitrary or design-trip prompt
	}
	promptCore, promptAppendix := splitAttentionAppendix(visualReviewNewlines(prompt))
	if briefSource {
		// WAIT with an explicit brief: the generated brief already supplies
		// the A core, so the core stays exactly the generated prompt and only
		// the summary feeds the appendix (its headed B, or the plain text
		// when no headed appendix exists anywhere).
		appendixOut := promptAppendix
		_, otherAppendix := reviewFieldLayers(verdict.Summary)
		if otherAppendix != "" && !strings.Contains(appendixOut, otherAppendix) {
			if appendixOut != "" {
				appendixOut += "\n\n"
			}
			appendixOut += otherAppendix
		}
		if appendixOut == "" {
			appendixOut = distinctPlainSummary(verdict.Summary, promptCore)
		}
		return promptCore, appendixOut
	}
	// Summary-generated prompt: an explicit distinct brief complements the
	// core; findings stand in only when neither the brief nor the summary
	// part of the prompt supplied a core.
	coreOut := promptCore
	complement, otherAppendix := reviewFieldLayers(verdict.DecisionBrief)
	if complement != "" {
		if strings.Contains(coreOut, complement) {
			complement = "" // already carried by the generated prompt field
		}
	} else if promptCore == strings.TrimSpace(prefix) {
		complement = reviewFindingsCore(publicReviewFindings(verdict), coreOut)
	}
	if complement != "" {
		coreOut = coreOut + "\n\n" + complement
	}
	appendixOut := promptAppendix
	if otherAppendix != "" && !strings.Contains(appendixOut, otherAppendix) {
		if appendixOut != "" {
			appendixOut += "\n\n"
		}
		appendixOut += otherAppendix
	}
	return visualReviewNewlines(coreOut), visualReviewNewlines(appendixOut)
}
