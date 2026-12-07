package bridge

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
)

const (
	// The wire headings mirror the daemon runner. The historical prefixes
	// additionally identify reports that can supply legacy evidence.
	reviewRoundLimitHeading      = "达到配置的审查轮次上限。请确认如何处理以下审查发现。"
	reviewWaitHeading            = "审查遇到需要人工处理的阻断。处理后回复即可重新审查。"
	reviewRoundLimitPromptPrefix = reviewRoundLimitHeading + "\n\n"
	reviewWaitPromptPrefix       = reviewWaitHeading + "\n\n"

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
// objects are usable content; numbers, nulls and other shapes contribute
// nothing (never raw JSON). The structured members mirror the reviewer
// protocol objects, so a shaped object without a summary renders the same
// daemon-style textual parts as apps/daemon/internal/review/protocol.go.
type reviewFindingWire struct {
	Summary  string `json:"summary"`
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Blocking *bool  `json:"blocking"`
	Location string `json:"location"`
	Impact   string `json:"impact"`
	Fact     string `json:"fact"`
}

// UnmarshalJSON keeps readable members even if finding metadata is malformed.
func (f *reviewFindingWire) UnmarshalJSON(raw []byte) error {
	if err := json.Unmarshal(raw, &f.Summary); err == nil {
		return nil
	}
	type findingObject reviewFindingWire
	var obj findingObject
	_ = json.Unmarshal(raw, &obj)
	*f = reviewFindingWire(obj)
	return nil
}

// reviewFindingsWire collects findings entries; a wrong-typed findings
// member (not an array) simply yields no findings. Blank summaries are kept
// here: shaped objects gain their display text at rendering time.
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
		*l = append(*l, finding)
	}
	return nil
}

// Finding priority tiers for the matched round-limit prompt: true blocking
// flags or case-insensitive trimmed CRITICAL severities first, then
// unclassified legacy findings, then explicitly nonblocking observations.
const (
	reviewFindingBlocking = iota
	reviewFindingLegacy
	reviewFindingObservation
)

// rankedReviewFinding is one display-ready finding with its folded dedup
// key and priority tier.
type rankedReviewFinding struct {
	text string
	key  string
	tier int
}

func reviewDedupeForm(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

type reviewParagraph struct {
	text string
	key  string
}

func reviewParagraphs(text string) []reviewParagraph {
	lines := strings.Split(text, "\n")
	var paragraphs []reviewParagraph
	var fence string
	var start int
	var fenced bool
	appendParagraph := func(end int) {
		if start == end {
			return
		}
		body := strings.Join(lines[start:end], "\n")
		key := body
		if !fenced {
			key = reviewDedupeForm(body)
		}
		paragraphs = append(paragraphs, reviewParagraph{text: body, key: key})
	}
	for i, line := range lines {
		if fence == "" && strings.TrimSpace(line) == "" {
			appendParagraph(i)
			start, fenced = i+1, false
			continue
		}
		fence = attentionFenceAfterLine(fence, line)
		// Whitespace within fenced evidence can be significant.
		fenced = fenced || fence != ""
	}
	appendParagraph(len(lines))
	return paragraphs
}

// Compare against the bounded main text so a paragraph clipped from the
// core can still be read in the appendix.
func dedupeReviewAppendix(core, appendix string) string {
	if appendix == "" {
		return ""
	}
	visible := make(map[string]bool)
	for _, paragraph := range reviewParagraphs(core) {
		visible[paragraph.key] = true
	}
	paragraphs := reviewParagraphs(appendix)
	kept := make([]string, 0, len(paragraphs))
	for _, paragraph := range paragraphs {
		if !visible[paragraph.key] {
			kept = append(kept, paragraph.text)
		}
	}
	if len(kept) == len(paragraphs) {
		return appendix
	}
	return strings.Join(kept, "\n\n")
}

// reviewFindingEntry shapes one decoded entry into display text, a folded
// dedup key and a priority tier. The text mirrors the daemon protocol's
// shaped fallback (ID · Severity · Location · Impact · Fact) when the
// summary is blank; entries with neither a summary nor textual parts
// contribute nothing and never surface as raw JSON.
func (s *Service) reviewFindingEntry(finding reviewFindingWire) (string, string, int) {
	var tier int
	switch {
	case (finding.Blocking != nil && *finding.Blocking) ||
		strings.EqualFold(strings.TrimSpace(finding.Severity), "CRITICAL"):
		tier = reviewFindingBlocking
	case finding.Blocking != nil || strings.TrimSpace(finding.Severity) != "":
		tier = reviewFindingObservation
	default:
		tier = reviewFindingLegacy
	}
	text := strings.TrimSpace(finding.Summary)
	if text == "" {
		parts := make([]string, 0, 5)
		for _, value := range []string{finding.ID, finding.Severity, finding.Location, finding.Impact, finding.Fact} {
			if part := strings.TrimSpace(value); part != "" {
				parts = append(parts, part)
			}
		}
		if len(parts) == 0 {
			return "", "", 0
		}
		text = strings.Join(parts, " · ")
	}
	text = s.reviewPauseText(text, false)
	return text, reviewDedupeForm(text), tier
}

// reviewPriorityFindings collects the findings strings, the shaped objects
// and the structuredFindings into one priority-ordered list. Duplicates
// collapse across fields on the folded key to the highest priority;
// equal-priority entries keep their report order.
func (s *Service) reviewPriorityFindings(verdict *reviewVerdictWire) []rankedReviewFinding {
	ranked := make([]rankedReviewFinding, 0, len(verdict.Findings)+len(verdict.Structured))
	position := make(map[string]int, len(verdict.Findings)+len(verdict.Structured))
	for _, source := range [][]reviewFindingWire{verdict.Findings, verdict.Structured} {
		for _, finding := range source {
			text, key, tier := s.reviewFindingEntry(finding)
			if key == "" {
				continue
			}
			if at, ok := position[key]; ok {
				if tier < ranked[at].tier {
					ranked[at].tier = tier
				}
				continue
			}
			position[key] = len(ranked)
			ranked = append(ranked, rankedReviewFinding{text: text, key: key, tier: tier})
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].tier < ranked[j].tier })
	return ranked
}

// reviewSections joins only the nonempty parts of the core.
func reviewSections(parts ...string) string {
	var sections []string
	for _, part := range parts {
		if part != "" {
			sections = append(sections, part)
		}
	}
	return strings.Join(sections, "\n\n")
}

func reviewFindingsBlock(findings []rankedReviewFinding, summary, brief string) string {
	foldedSummary, foldedBrief := reviewDedupeForm(summary), reviewDedupeForm(brief)
	var bullets []string
	for _, finding := range findings {
		if !strings.Contains(foldedSummary, finding.key) && !strings.Contains(foldedBrief, finding.key) {
			bullets = append(bullets, "- "+finding.text)
		}
	}
	return strings.Join(bullets, "\n")
}

func reviewCoreFits(core string) bool {
	return utf8.RuneCountInString(core) <= feishu.AttentionCoreRunes &&
		feishu.AttentionCardCoreFits(reviewRoundLimitIntro+"\n\n"+core)
}

// reviewFairSplit splits a prose allowance evenly, giving each piece what
// the other cannot use.
func reviewFairSplit(firstLen, secondLen, budget int) (int, int) {
	firstKeep := min(firstLen, max(budget/2, budget-secondLen))
	return firstKeep, min(secondLen, budget-firstKeep)
}

// reviewFitProse holds the finding block fixed when measuring prose. A
// single trailing ellipsis marks any cut, so each longer trial can only
// use more space until the full prose fits and the marker is unnecessary.
func reviewFitProse(block string, summary, brief []rune) (keptSummary, keptBrief, marked string, cut bool) {
	full := reviewSections(string(summary), string(brief))
	if reviewCoreFits(reviewSections(block, full)) {
		return string(summary), string(brief), full, false
	}

	prefix := func(n int) (string, string) {
		s, b := reviewFairSplit(len(summary), len(brief), n)
		return string(summary[:s]), string(brief[:b])
	}
	limit := min(len(summary)+len(brief), feishu.AttentionCoreRunes+1)
	firstTooLarge := sort.Search(limit, func(n int) bool {
		s, b := prefix(n)
		return !reviewCoreFits(reviewSections(block, reviewSections(s, b)+"…"))
	})
	if firstTooLarge == 0 {
		return "", "", "", true
	}
	keptSummary, keptBrief = prefix(firstTooLarge - 1)
	return keptSummary, keptBrief, reviewSections(keptSummary, keptBrief) + "…", true
}

// reviewPackFindings tries each whole finding in the tier before clipping
// the first skipped entry. The clipped entry goes back at its original
// position. The boolean reports an omission that still needs a marker.
func reviewPackFindings(block string, findings []rankedReviewFinding, summary, brief string, fits func(string) bool) (string, bool) {
	foldedSummary, foldedBrief := reviewDedupeForm(summary), reviewDedupeForm(brief)
	var lines []string
	if block != "" {
		lines = append(lines, block)
	}
	var skipped string
	var position int
	for _, finding := range findings {
		if strings.Contains(foldedSummary, finding.key) || strings.Contains(foldedBrief, finding.key) {
			continue
		}
		line := "- " + finding.text
		trial := append(lines, line)
		if fits(strings.Join(trial, "\n")) {
			lines = trial
		} else if skipped == "" {
			skipped, position = finding.text, len(lines)
		}
	}
	if skipped == "" {
		return strings.Join(lines, "\n"), false
	}

	packed := strings.Join(lines, "\n")
	lines = slices.Insert(lines, position, "")
	runes := []rune(skipped)
	limit := min(len(runes), feishu.AttentionCoreRunes+1)
	firstTooLarge := sort.Search(limit, func(n int) bool {
		lines[position] = "- " + string(runes[:n]) + "…"
		return !fits(strings.Join(lines, "\n"))
	})
	if firstTooLarge > 1 {
		lines[position] = "- " + string(runes[:firstTooLarge-1]) + "…"
		return strings.Join(lines, "\n"), false
	}
	return packed, true
}

func reviewOverflowMarker(core string) string {
	if reviewCoreFits(core + "…") {
		return core + "…"
	}
	return core
}

// reviewRoundLimitCore preserves all content when it fits. On overflow,
// keep the round-limit context and allocate space to explicit blockers, then
// legacy findings, prose, and finally nonblocking observations.
func reviewRoundLimitCore(summary, complement string, findings []rankedReviewFinding) string {
	prose := reviewSections(summary, complement)
	if len(findings) == 0 {
		return prose
	}
	complete := reviewSections(prose, reviewFindingsBlock(findings, prose, ""))
	if reviewCoreFits(complete) {
		return complete
	}

	endBlocking := sort.Search(len(findings), func(i int) bool {
		return findings[i].tier != reviewFindingBlocking
	})
	endLegacy := sort.Search(len(findings), func(i int) bool {
		return findings[i].tier == reviewFindingObservation
	})
	prioritized, observations := findings[:endLegacy], findings[endLegacy:]
	keptSummary, keptBrief := summary, complement
	kept := reviewSections(summary, complement)
	block := reviewFindingsBlock(prioritized, summary, complement)
	proseCut := false
	if !reviewCoreFits(reviewSections(block, kept)) {
		block = reviewFindingsBlock(prioritized, "", "")
		if !reviewCoreFits(block) {
			block, blockersNeedMarker := reviewPackFindings("", prioritized[:endBlocking], "", "", reviewCoreFits)
			block, legacyNeedsMarker := reviewPackFindings(block, prioritized[endBlocking:], "", "", reviewCoreFits)
			if blockersNeedMarker || legacyNeedsMarker {
				return reviewOverflowMarker(block)
			}
			return block
		}

		summaryRunes, briefRunes := []rune(summary), []rune(complement)
		// More visible prose can cover more findings. Each pass removes at
		// least one bullet or stops, and never cuts back the visible prose.
		for {
			keptSummary, keptBrief, kept, proseCut = reviewFitProse(block, summaryRunes, briefRunes)
			deduped := reviewFindingsBlock(prioritized, keptSummary, keptBrief)
			if deduped == block {
				break
			}
			block = deduped
		}
	}
	block, findingNeedsMarker := reviewPackFindings(block, observations, keptSummary, keptBrief, func(block string) bool {
		return reviewCoreFits(reviewSections(block, kept))
	})
	core := reviewSections(block, kept)
	if (proseCut && kept == "") || (findingNeedsMarker && !proseCut) {
		return reviewOverflowMarker(core)
	}
	return core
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

// detectReviewPause recognizes the wire heading and only its two known separators.
func detectReviewPause(prompt string) (phase, body string) {
	heading, rest, _ := strings.Cut(prompt, "\n")
	switch heading {
	case reviewWaitHeading:
		phase = feishu.PhaseReviewWait
	case reviewRoundLimitHeading:
		phase = feishu.PhaseReviewRoundLimit
	default:
		return "", ""
	}
	if body, ok := strings.CutPrefix(rest, "\n"); ok {
		return phase, body
	}
	if body, ok := strings.CutPrefix(rest, " \n"); ok {
		return phase, body
	}
	return "", ""
}

var (
	reviewPauseCommand     = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_./-])/(?:approve|merge|rework|resume|cancel|steer|retry[-_]merge|resolve[-_][a-z0-9_-]+)\b|(?:回复|发送|输入)\s*[「『“](?:批准|同意合并|合并)[」』”]`)
	reviewPauseSentenceEnd = regexp.MustCompile(`[。！？]`)
	reviewWaitClauseEnd    = regexp.MustCompile(`[。！？；;]|[.!?](?:[ \t]+|$)`)
	reviewVerdictField     = regexp.MustCompile(`(?i)\\?"(?:decisionBrief|decision|breakerState|structuredFindings)\\?"\s*:`)
	reviewEvidenceVerdict  = regexp.MustCompile(`(?i)"(?:(?:decisionBrief|breakerState|structuredFindings)\\*"\s*:|decision\\*"\s*:\s*\\*"(?:APPROVE|WAIT|CHANGES_REQUIRED)\\*")`)
	reviewJSONArray        = regexp.MustCompile(`^\[\s*(?:[\[{"\]0-9-]|true\b|false\b|null\b)`)
)

// Evidence may contain JSON logs. Briefs and findings require readable prose.
func (s *Service) reviewPauseText(text string, evidence bool) string {
	text, _ = s.sanitizeReviewPause(text, evidence, reviewPauseSentenceEnd)
	return text
}

func (s *Service) sanitizeReviewPause(text string, evidence bool, clauseEnd *regexp.Regexp) (string, bool) {
	text = safeAttentionReport(recoveryEscape.ReplaceAllString(visualReviewNewlines(text), ""))
	if evidence {
		if reviewEvidenceVerdict.MatchString(text) {
			return "", false
		}
	} else {
		candidate := text
		line, rest, _ := strings.Cut(candidate, "\n")
		if fence := attentionCodeFence.FindStringSubmatch(line); fence != nil {
			if strings.EqualFold(strings.TrimSpace(fence[2]), "json") {
				return "", false
			}
			candidate = rest
		}
		candidate = strings.TrimLeft(candidate, " \t\r\n\"\\\uFEFF")
		// Bracketed Markdown links can start with digits or quoted labels.
		jsonArray := reviewJSONArray.MatchString(candidate) && !strings.Contains(line, "](")
		if strings.HasPrefix(candidate, "{") || jsonArray || reviewVerdictField.MatchString(text) {
			return "", false
		}
	}
	// The recovery diagnostic flattens whitespace. Keep Markdown line breaks
	// while applying the same credential masks to legacy and synthesized text.
	if s.Config != nil {
		for _, node := range s.Config.Daemons {
			if node.Token != "" {
				text = strings.ReplaceAll(text, node.Token, "[REDACTED]")
			}
		}
		for _, bot := range s.Config.Bots {
			if bot.AppSecret != "" {
				text = strings.ReplaceAll(text, bot.AppSecret, "[REDACTED]")
			}
		}
	}
	text = RedactCredentials(text)
	text = recoveryURLCredentials.ReplaceAllString(text, "${1}[REDACTED]@")
	text = recoveryAuthorization.ReplaceAllString(text, "[REDACTED]")
	text = recoveryAssignment.ReplaceAllString(text, "[REDACTED]")
	text = intake.SanitizeSecretsKeepLinks(text)
	lines := strings.Split(text, "\n")
	commandFiltered := false
	for i, line := range lines {
		if at := reviewPauseCommand.FindStringIndex(line); at != nil {
			commandFiltered = true
			// The match can include punctuation immediately before the command.
			_, boundaryWidth := utf8.DecodeRuneInString(line[at[0]:])
			ends := clauseEnd.FindAllStringIndex(line[:at[0]+boundaryWidth], -1)
			lines[i] = ""
			if len(ends) == 0 {
				continue
			}
			line = strings.TrimRight(line[:ends[len(ends)-1][1]], " \t")
			switch {
			case strings.HasSuffix(line, "；"):
				line = strings.TrimRight(strings.TrimSuffix(line, "；"), " \t") + "。"
			case strings.HasSuffix(line, ";"):
				line = strings.TrimRight(strings.TrimSuffix(line, ";"), " \t") + "."
			}
		}
		lines[i] = line
	}
	text = strings.Join(lines, "\n")
	return feishu.AttentionMarkdown(text, len(text)), commandFiltered
}

// Review pauses can use stored report fields only when the historical wire
// text exactly matches the expected original field for that report.
func (s *Service) reviewNeedsInputLayers(report, prompt, phase, body string) (string, string) {
	rawCore, rawAppendix := splitAttentionAppendix(visualReviewNewlines(body))
	prefix, decision := reviewWaitPromptPrefix, reviewDecisionWait
	clauseEnd := reviewWaitClauseEnd
	if phase == feishu.PhaseReviewRoundLimit {
		prefix, decision = reviewRoundLimitPromptPrefix, reviewDecisionChangesRequired
		clauseEnd = reviewPauseSentenceEnd
	}
	core, commandFiltered := s.sanitizeReviewPause(rawCore, false, clauseEnd)
	appendix, _ := s.sanitizeReviewPause(rawAppendix, true, clauseEnd)
	if !strings.HasPrefix(prompt, prefix) || strings.TrimSpace(body) == "" {
		return core, appendix
	}
	verdict, _, ok := decodeReviewVerdict(report)
	if !ok || verdict.Decision.text != decision {
		return core, appendix
	}
	selected := verdict.Summary.text
	briefSource := phase == feishu.PhaseReviewWait && strings.TrimSpace(verdict.DecisionBrief.text) != ""
	if briefSource {
		selected = verdict.DecisionBrief.text
	}
	if body != safeAttentionReport(selected) {
		return core, appendix
	}

	other := verdict.DecisionBrief
	if briefSource {
		other = verdict.Summary
	}
	otherCore, otherAppendix := reviewFieldLayers(other)
	otherAppendix, _ = s.sanitizeReviewPause(otherAppendix, true, clauseEnd)
	if otherAppendix != "" && !strings.Contains(appendix, otherAppendix) {
		appendix = reviewSections(appendix, otherAppendix)
	}
	if phase == feishu.PhaseReviewRoundLimit {
		otherCore = s.reviewPauseText(otherCore, false)
		if otherCore != "" && strings.Contains(reviewDedupeForm(core), reviewDedupeForm(otherCore)) {
			otherCore = ""
		}
		findings := s.reviewPriorityFindings(verdict)
		return reviewRoundLimitCore(core, otherCore, findings), appendix
	}

	if core == "" {
		core, _ = s.sanitizeReviewPause(otherCore, false, clauseEnd)
		if core == "" {
			var lines []string
			seen := make(map[string]bool)
			for _, finding := range publicReviewFindings(verdict) {
				if text := s.reviewPauseText(finding, false); text != "" && !seen[text] {
					seen[text] = true
					lines = append(lines, "- "+text)
				}
			}
			core = strings.Join(lines, "\n")
		}
	} else if briefSource {
		// Filtering can leave only the opening verdict. A distinct summary
		// can supply the blocker when it passes the same prose checks.
		if commandFiltered && !strings.ContainsRune(core, '\n') {
			if end := clauseEnd.FindStringIndex(core); end == nil || end[1] == len(core) {
				summary, _ := s.sanitizeReviewPause(otherCore, false, clauseEnd)
				if summary != "" && !strings.Contains(reviewDedupeForm(core), reviewDedupeForm(summary)) {
					if end != nil {
						summary = strings.TrimSpace(strings.TrimPrefix(summary, core))
					}
					return reviewSections(core, summary), appendix
				}
			}
		}
		if appendix == "" {
			summary, _ := s.sanitizeReviewPause(otherCore, true, clauseEnd)
			if !strings.Contains(reviewDedupeForm(core), reviewDedupeForm(summary)) {
				appendix = summary
			}
		}
	}
	return core, appendix
}
