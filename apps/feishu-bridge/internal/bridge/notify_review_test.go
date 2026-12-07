package bridge

// Behavioral tests for the two-layer review report composition (issue #239
// review F3): approval and matched review needs_input cards compose the
// decision core and the B evidence appendix independently per verdict field,
// legacy prompts match the original verdict field before display normalization.
// Synthesized prompts and mismatched reports use the prompt body alone.
// Ordinary and design-trip prompts retain their existing presentation. Delivery itself is covered by the stream tests; these
// exercise attentionOutbox directly, mirroring the PR #281 repro evidence.

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// wireVerdict marshals real verdict wire fields; the round trip proves the
// composition reads exactly what review.Parse-style JSON decodes to.
func wireVerdict(t *testing.T, fields map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// fenced wraps a verdict in the complete Markdown JSON envelope accepted by
// apps/daemon/internal/review/protocol.go Parse.
func fenced(verdict string) string {
	return "```json\n" + verdict + "\n```"
}

// renderNeedsInput renders one needs_input payload for a report and prompt.
func renderNeedsInput(t *testing.T, report, prompt string) store.OutboundPayload {
	t.Helper()
	detail := daemonclient.TaskDetail{Task: testTask(stateNeedsInput)}
	detail.ReviewReport = report
	detail.PRURL = prLink
	attention := daemonclient.Attention{ID: 12, Kind: kindNeedsInput, PromptText: prompt}
	binding := &store.Binding{IssueKey: testIssue, RequesterOpenID: testRequester}
	return decodePayload(t, (&Service{}).attentionOutbox(binding, detail, attention))
}

// TestReviewTwoLayerAttention reproduces the PR #281 review evidence: the
// approval card keeps the brief core and the summary's B appendix in the
// collapsible panel (never in the text fallback), the round-limit needs_input
// prompt restores the decision brief the daemon prompt omitted, and matched
// WAIT prompts keep the generated brief core, feeding only the summary's
// appendix layer. The name stays local so the original repro overlay adds
// alongside it; verdicts carry daemon-valid baseline/breaker/scope fields.
func TestReviewTwoLayerAttention(t *testing.T) {
	const brief = "## A. 决策简报\n\n合并前必须修复审批通知"
	const appendix = "F1 证据。HTTP 回执复现"
	const summary = "## B. 技术证据附录\n\n" + appendix
	t.Run("approval", func(t *testing.T) {
		p := renderReadyToMerge(t, wireVerdict(t, map[string]any{
			"decision": "APPROVE", "baseline": "abc123def", "breakerState": "NORMAL", "scopeAudit": "COMPLETE",
			"decisionBrief": "## A. 决策简报\n\n验证通过", "summary": summary,
		}), prLink)
		card := p.AttentionCard
		wantCore := mergeReadyHeader + "\n\n## A. 决策简报\n\n验证通过"
		if card == nil || card.Core != wantCore || card.Appendix != appendix ||
			strings.Contains(p.Text, appendix) || !strings.Contains(p.Text, "/approve") ||
			!strings.HasSuffix(p.Text, "\n"+prLink) || card.Link != prLink {
			t.Errorf("core=%q appendix=%q text=%q", card.Core, card.Appendix, p.Text)
		}
	})
	t.Run("review_round_limit", func(t *testing.T) {
		p := renderNeedsInput(t, wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "baseline": "abc123def", "breakerState": "NORMAL", "scopeAudit": "COMPLETE",
			"decisionBrief": brief, "summary": summary,
			"findings": []any{"合并前必须修复审批通知"},
		}), reviewRoundLimitPromptPrefix+summary)
		card := p.AttentionCard
		wantCore := reviewRoundLimitIntro + "\n\n" + brief
		if card == nil || card.Core != wantCore || card.Appendix != appendix ||
			!strings.Contains(p.Text, "合并前必须修复审批通知") || strings.Contains(p.Text, appendix) ||
			!strings.HasSuffix(p.Text, "\n"+prLink) {
			t.Errorf("core=%q appendix=%q text=%q", card.Core, card.Appendix, p.Text)
		}
	})
	t.Run("wait_matched_brief_with_appendix_summary", func(t *testing.T) {
		p := renderNeedsInput(t, wireVerdict(t, map[string]any{
			"decision": "WAIT", "baseline": "abc123def", "breakerState": "NORMAL",
			"decisionBrief": "外部服务不可用。", "summary": summary,
			"findings": []any{"额外提醒"},
		}), reviewWaitPromptPrefix+"外部服务不可用。")
		card := p.AttentionCard
		wantCore := reviewWaitIntro + "\n\n" + "外部服务不可用。"
		if card == nil || card.Core != wantCore || strings.Contains(card.Core, "额外提醒") ||
			card.Appendix != appendix || strings.Contains(p.Text, appendix) ||
			!strings.HasSuffix(p.Text, "\n"+prLink) {
			t.Errorf("core=%q appendix=%q text=%q", card.Core, card.Appendix, p.Text)
		}
	})
	t.Run("wait_plain_summary_moves_to_appendix", func(t *testing.T) {
		p := renderNeedsInput(t, wireVerdict(t, map[string]any{
			"decision": "WAIT", "baseline": "abc123def", "breakerState": "NORMAL",
			"decisionBrief": "等待人工授权。", "summary": "重试三次均失败，等待配额恢复。",
		}), reviewWaitPromptPrefix+"等待人工授权。")
		card := p.AttentionCard
		wantCore := reviewWaitIntro + "\n\n" + "等待人工授权。"
		if card == nil || card.Core != wantCore || card.Appendix != "重试三次均失败，等待配额恢复。" ||
			strings.Contains(p.Text, "重试三次均失败") || !strings.HasSuffix(p.Text, "\n"+prLink) {
			t.Errorf("core=%q appendix=%q text=%q", card.Core, card.Appendix, p.Text)
		}
	})
	t.Run("wait_repeated_a_stays_single_with_headed_b", func(t *testing.T) {
		p := renderNeedsInput(t, wireVerdict(t, map[string]any{
			"decision": "WAIT", "baseline": "abc123def",
			"decisionBrief": brief, "summary": brief + "\n\n" + summary,
		}), reviewWaitPromptPrefix+brief)
		card := p.AttentionCard
		wantCore := reviewWaitIntro + "\n\n" + brief
		if card == nil || card.Core != wantCore || strings.Count(card.Core, "合并前必须修复审批通知") != 1 ||
			card.Appendix != appendix || strings.Contains(p.Text, appendix) {
			t.Errorf("core=%q appendix=%q text=%q", card.Core, card.Appendix, p.Text)
		}
	})
	t.Run("wait_without_brief_uses_findings_stand_in", func(t *testing.T) {
		p := renderNeedsInput(t, wireVerdict(t, map[string]any{
			"decision": "WAIT", "baseline": "abc123def", "decisionBrief": " ",
			"summary": summary, "findings": []any{"等待配额恢复"},
		}), reviewWaitPromptPrefix+summary)
		card := p.AttentionCard
		wantCore := reviewWaitIntro + "\n\n- 等待配额恢复"
		if card == nil || card.Core != wantCore || card.Appendix != appendix ||
			strings.Contains(p.Text, appendix) {
			t.Errorf("core=%q appendix=%q text=%q", card.Core, card.Appendix, p.Text)
		}
	})
}

// TestReviewNeedsInputEnrichmentGates locks the no-enrichment boundary: only
// the exact daemon-generated prompt for the report's own verdict may pull in
// report content; mismatched bodies, wrong verdicts, wrong source field,
// arbitrary and design-trip prompts, plus legacy and malformed reports, all
// use their prompt content alone.
func TestReviewNeedsInputEnrichmentGates(t *testing.T) {
	changesRequired := wireVerdict(t, map[string]any{
		"decision": "CHANGES_REQUIRED", "baseline": "abc123def",
		"decisionBrief": "不应出现的简报。", "summary": "不应出现的摘要。",
	})
	approveVerdict := wireVerdict(t, map[string]any{
		"decision": "APPROVE", "baseline": "abc123def",
		"decisionBrief": "不应出现的简报。", "summary": "不应出现的摘要。",
	})
	waitVerdict := wireVerdict(t, map[string]any{
		"decision": "WAIT", "decisionBrief": "不应出现的简报。", "summary": "不应出现的摘要。",
	})
	designTrip := wireVerdict(t, map[string]any{
		"decision": "CHANGES_REQUIRED", "breakerState": "DESIGN_TRIPPED",
		"decisionBrief": "不应出现的简报。", "summary": "不应出现的摘要。",
	})
	for _, tc := range []struct {
		name, report, prompt string
	}{
		{"wrong verdict carries a round-limit prompt", approveVerdict,
			reviewRoundLimitPromptPrefix + "不应出现的摘要。"},
		{"mismatched round-limit body", changesRequired,
			reviewRoundLimitPromptPrefix + "与报告不一致的人工文本。"},
		{"wait prompt built from the wrong source field", waitVerdict,
			reviewWaitPromptPrefix + "不应出现的摘要。"},
		{"arbitrary prompt", changesRequired, "请人工确认发布窗口。"},
		{"wire heading appears below first line", waitVerdict, "上下文\n\n" + reviewWaitPromptPrefix + "请确认。"},
		{"different separator stays ordinary", waitVerdict,
			strings.TrimSuffix(reviewWaitPromptPrefix, "\n\n") + "\n\t\n请确认。"},
		{"design trip prompt", designTrip,
			"连续 2 轮独立审查判定设计熔断（CHANGES_REQUIRED + DESIGN_TRIPPED），" +
				"已按配置提前暂停，等待人工决定。\n\n审查结论：\n触发设计熔断的结论\n\n" +
				"请回复设计修复方向或范围调整决定；回复后任务将回到开发阶段按答复继续。"},
		{"legacy plain report", "上一轮审查留下的普通文本报告。", reviewRoundLimitPromptPrefix + "旧提示。"},
		{"malformed fenced report", "```json\n" + `{"decision" "CHANGES_REQUIRED", summary 截断` + "\n```",
			reviewRoundLimitPromptPrefix + "坏报告提示。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := renderNeedsInput(t, tc.report, tc.prompt)
			intro, body := needsInputIntro, tc.prompt
			if text, ok := strings.CutPrefix(body, reviewRoundLimitPromptPrefix); ok {
				intro, body = reviewRoundLimitIntro, text
			} else if text, ok := strings.CutPrefix(body, reviewWaitPromptPrefix); ok {
				intro, body = reviewWaitIntro, text
			}
			splitCore, wantAppendix := splitAttentionAppendix(body)
			wantCore := intro + "\n\n" + splitCore
			if got := p.AttentionCard.Core; got != wantCore {
				t.Fatalf("core = %q, want ordinary split %q", got, wantCore)
			}
			if got := p.AttentionCard.Appendix; got != wantAppendix {
				t.Fatalf("appendix = %q, want ordinary split %q", got, wantAppendix)
			}
			for _, marker := range []string{"不应出现的简报"} {
				if strings.Contains(p.Text, marker) {
					t.Fatalf("stale report content %q leaked into the fallback: %q", marker, p.Text)
				}
			}
			if strings.Contains(p.Text, "/approve") {
				t.Fatalf("needs_input fallback must keep the needs_input instructions: %q", p.Text)
			}
		})
	}
}

// TestReviewNeedsInputFencedVerdictMatches keeps the fenced envelope
// tolerance on the needs_input matching path.
func TestReviewNeedsInputFencedVerdictMatches(t *testing.T) {
	verdict := wireVerdict(t, map[string]any{
		"decision": "CHANGES_REQUIRED", "decisionBrief": "围栏简报。",
		"summary": "## B. 技术证据附录\n\n围栏证据。",
	})
	p := renderNeedsInput(t, fenced(verdict), reviewRoundLimitPromptPrefix+
		"## B. 技术证据附录\n\n围栏证据。")
	card := p.AttentionCard
	if !strings.HasPrefix(card.Core, reviewRoundLimitIntro+"\n\n") || !strings.Contains(card.Core, "围栏简报。") ||
		card.Appendix != "围栏证据。" || strings.Contains(p.Text, "围栏证据。") {
		t.Fatalf("fenced verdict did not compose: core=%q appendix=%q", card.Core, card.Appendix)
	}
}

// TestReviewApprovalFindingsCore covers the appendix-only approval report
// with no brief: the concise public findings stand in as the core, deduped
// across the findings and structuredFindings paths, never raw JSON, and the
// historical placeholder survives when there are no findings either.
func TestReviewApprovalFindingsCore(t *testing.T) {
	t.Run("string and object findings dedupe", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "APPROVE", "baseline": "abc123def",
			"breakerState": "NORMAL", "scopeAudit": "COMPLETE",
			"decisionBrief": " ",
			"summary":       "## B. 技术证据附录\n\n证据正文",
			"findings": []any{"问题一", 42, map[string]any{"summary": "问题二", "severity": "MAJOR", "id": "F1"},
				map[string]any{"no_summary": "跳过"}, "问题一"},
			"structuredFindings": []any{map[string]any{"severity": "WARNING", "blocking": false, "summary": "问题二"}},
		})
		p := renderReadyToMerge(t, report, prLink)
		card := p.AttentionCard
		if card == nil || card.Core != mergeReadyHeader+"\n\n- 问题一\n- 问题二" || card.Appendix != "证据正文" {
			t.Fatalf("findings core = %q, appendix = %q", card.Core, card.Appendix)
		}
		for _, marker := range []string{"{", "}", "severity", "F1", "跳过", `"summary"`} {
			if strings.Contains(card.Core, marker) {
				t.Fatalf("core leaks raw JSON marker %q: %q", marker, card.Core)
			}
		}
	})
	t.Run("appendix-only without findings keeps the placeholder", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "APPROVE", "baseline": "abc123def", "breakerState": "NORMAL", "scopeAudit": "COMPLETE",
			"decisionBrief": " ",
			"summary":       "## B. 技术证据附录\n\n只有证据",
		})
		p := renderReadyToMerge(t, report, prLink)
		card := p.AttentionCard
		// No core exists and no findings stand in: the recognized review shape
		// keeps the readable placeholder while the B-only appendix is retained,
		// with no raw envelope anywhere.
		if card == nil || card.Core != mergeReadyHeader+"\n\n"+emptyReviewSummary || card.Appendix != "只有证据" {
			t.Fatalf("core=%q appendix=%q; want the placeholder with the retained appendix", card.Core, card.Appendix)
		}
		if strings.Contains(card.Core, "{") || strings.Contains(p.Text, "只有证据") {
			t.Fatalf("raw envelope or appendix leaked: core=%q text=%q", card.Core, p.Text)
		}
	})
	t.Run("blank fields without findings keep the placeholder", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "APPROVE", "decisionBrief": " ", "summary": "",
		})
		p := renderReadyToMerge(t, report, prLink)
		if card := p.AttentionCard; card == nil || !strings.Contains(card.Core, emptyReviewSummary) {
			t.Fatalf("core = %q; want the readable placeholder", card.Core)
		}
	})
}

// TestReviewApprovalBothLayerSingleField pins the fence-aware split on a
// single field carrying both layers: the A core stays in the card body, the
// B appendix moves to the panel, and a distinct plain brief is never merged
// with or duplicated by the summary's own core.
func TestReviewApprovalBothLayerSingleField(t *testing.T) {
	t.Run("blank brief with both-layer summary", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "APPROVE", "decisionBrief": " ",
			"summary": "## A. 决策简报\n\n核心结论\n\n## B. 技术证据附录\n\n附录证据",
		})
		p := renderReadyToMerge(t, report, prLink)
		card := p.AttentionCard
		if card == nil || !strings.Contains(card.Core, "核心结论") || !strings.Contains(card.Core, "## A. 决策简报") ||
			card.Appendix != "附录证据" || strings.Contains(p.Text, "附录证据") {
			t.Fatalf("core=%q appendix=%q text=%q", card.Core, card.Appendix, p.Text)
		}
	})
	t.Run("plain brief keeps the summary core out", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "APPROVE", "decisionBrief": "批准合并。",
			"summary": "## A. 决策简报\n\n冗余结论\n\n## B. 技术证据附录\n\n附录证据",
		})
		p := renderReadyToMerge(t, report, prLink)
		card := p.AttentionCard
		if card == nil || card.Core != mergeReadyHeader+"\n\n批准合并。" || card.Appendix != "附录证据" ||
			strings.Contains(card.Core, "冗余结论") {
			t.Fatalf("core=%q appendix=%q; the plain brief must win and the summary A layer stay out",
				card.Core, card.Appendix)
		}
	})
	t.Run("plain distinct unheaded summary joins the appendix", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "APPROVE", "baseline": "abc123def", "breakerState": "NORMAL", "scopeAudit": "COMPLETE",
			"decisionBrief": "批准合并。",
			"summary":       "发布包体积缩小近半：移除了冗余资源并合并重复请求。",
		})
		p := renderReadyToMerge(t, report, prLink)
		card := p.AttentionCard
		if card == nil || card.Core != mergeReadyHeader+"\n\n批准合并。" ||
			card.Appendix != "发布包体积缩小近半：移除了冗余资源并合并重复请求。" ||
			strings.Contains(p.Text, "发布包体积缩小近半") {
			t.Fatalf("core=%q appendix=%q text=%q; the distinct unheaded summary must feed the appendix",
				card.Core, card.Appendix, p.Text)
		}
	})
	t.Run("summary duplicating the plain brief stays hidden", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "APPROVE", "decisionBrief": "批准合并。", "summary": "批准合并。",
		})
		p := renderReadyToMerge(t, report, prLink)
		card := p.AttentionCard
		if card == nil || card.Core != mergeReadyHeader+"\n\n批准合并。" || card.Appendix != "" {
			t.Fatalf("core=%q appendix=%q; a duplicate summary must not repeat as appendix", card.Core, card.Appendix)
		}
	})
}

// TestReviewNeedsInputEscapedAndControls matches prompts assembled from the
// raw decoded field (safeAttentionReport, control characters stripped) and
// normalizes double-escaped newlines only for display, so the appendix
// still splits and no control character reaches the card.
func TestReviewNeedsInputEscapedAndControls(t *testing.T) {
	t.Run("double-escaped newlines split after matching", func(t *testing.T) {
		summary := "## B. 技术证据附录\\n\\n证据行" // literal backslash-n from double escaping
		report := wireVerdict(t, map[string]any{"decision": "CHANGES_REQUIRED", "summary": summary})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+safeAttentionReport(summary))
		card := p.AttentionCard
		if card == nil || !strings.HasPrefix(card.Core, reviewRoundLimitIntro) ||
			card.Appendix != "证据行" || strings.Contains(p.Text, "证据行") {
			t.Fatalf("core=%q appendix=%q; the escaped appendix must split for display only", card.Core, card.Appendix)
		}
	})
	t.Run("control characters are stripped before matching", func(t *testing.T) {
		brief := "结论\u0000\u001b[31m清洗后\u001b[0m"
		report := wireVerdict(t, map[string]any{"decision": "WAIT", "decisionBrief": brief, "summary": "背景"})
		p := renderNeedsInput(t, report, reviewWaitPromptPrefix+safeAttentionReport(brief))
		card := p.AttentionCard
		if card == nil || !strings.Contains(card.Core, "清洗后") ||
			strings.ContainsAny(card.Core, "\u0000\u001b") ||
			!strings.Contains(p.Text, "清洗后") {
			t.Fatalf("core=%q text=%q; control characters must be stripped", card.Core, p.Text)
		}
	})
}

// TestReviewNeedsInputDuplicateSuppression covers deliberate duplicates:
// repeated findings across both findings paths, a report field repeating the
// content the generated prompt already carries, and duplicate JSON keys
// resolving to the last value before matching.
func TestReviewNeedsInputDuplicateSuppression(t *testing.T) {
	t.Run("duplicate findings render once", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision":           "CHANGES_REQUIRED",
			"summary":            "## B. 技术证据附录\n\n证据",
			"findings":           []any{"问题甲", "问题甲", map[string]any{"summary": "问题甲"}, "问题乙"},
			"structuredFindings": []any{map[string]any{"summary": "问题乙"}},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+"## B. 技术证据附录\n\n证据")
		core := p.AttentionCard.Core
		if strings.Count(core, "问题甲") != 1 || strings.Count(core, "问题乙") != 1 ||
			!strings.Contains(core, "- 问题甲\n- 问题乙") {
			t.Fatalf("core = %q; duplicates must collapse", core)
		}
	})
	t.Run("prompt field already carrying the brief stays single", func(t *testing.T) {
		summary := "## A. 决策简报\n\n核心结论\n\n## B. 技术证据附录\n\n附录证据"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "decisionBrief": "## A. 决策简报\n\n核心结论", "summary": summary,
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		core := p.AttentionCard.Core
		if strings.Count(core, "核心结论") != 1 || strings.Count(core, "## A. 决策简报") != 1 ||
			p.AttentionCard.Appendix != "附录证据" {
			t.Fatalf("core = %q; the prompt field already carries the A layer", core)
		}
	})
	t.Run("duplicate decision brief keys keep the last value", func(t *testing.T) {
		report := `{"decision":"WAIT","decisionBrief":"首个简报","decisionBrief":"末次简报","summary":"摘要内容"}`
		p := renderNeedsInput(t, report, reviewWaitPromptPrefix+"末次简报")
		core := p.AttentionCard.Core
		if !strings.Contains(core, "末次简报") || strings.Contains(core, "首个简报") {
			t.Fatalf("core = %q; the last duplicate key must win before matching", core)
		}
	})
	t.Run("wait summary core keeps findings out", func(t *testing.T) {
		summary := "## A. 决策简报\n\n需要人工授权。\n\n## B. 技术证据附录\n\n附录证据"
		report := wireVerdict(t, map[string]any{
			"decision": "WAIT", "summary": summary, "findings": []any{"额外发现"},
		})
		p := renderNeedsInput(t, report, reviewWaitPromptPrefix+summary)
		wantCore := reviewWaitIntro + "\n\n" + "## A. 决策简报\n\n需要人工授权。"
		if p.AttentionCard.Core != wantCore || strings.Contains(p.Text, "额外发现") ||
			p.AttentionCard.Appendix != "附录证据" {
			t.Fatalf("core=%q appendix=%q text=%q", p.AttentionCard.Core, p.AttentionCard.Appendix, p.Text)
		}
	})
	t.Run("unclassified finding joins a summary-carried core", func(t *testing.T) {
		summary := "## A. 决策简报\n\n需要回滚开关。\n\n## B. 技术证据附录\n\n附录证据"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "summary": summary, "findings": []any{"额外发现"},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		wantCore := reviewRoundLimitIntro + "\n\n" +
			"## A. 决策简报\n\n需要回滚开关。\n\n- 额外发现"
		if p.AttentionCard.Core != wantCore || p.AttentionCard.Appendix != "附录证据" ||
			!strings.Contains(p.Text, "额外发现") || strings.Contains(p.Text, "附录证据") {
			t.Fatalf("core=%q appendix=%q text=%q", p.AttentionCard.Core, p.AttentionCard.Appendix, p.Text)
		}
	})
	t.Run("round limit brief and finding complement a summary", func(t *testing.T) {
		const summary = "## B. 技术证据附录\n\n证据"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "decisionBrief": "需要回滚开关。", "summary": summary,
			"findings": []any{"合并前修复通知"},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		wantCore := reviewRoundLimitIntro + "\n\n" +
			"需要回滚开关。\n\n- 合并前修复通知"
		if p.AttentionCard.Core != wantCore || p.AttentionCard.Appendix != "证据" ||
			!strings.Contains(p.Text, "合并前修复通知") || strings.Contains(p.Text, "证据") ||
			!strings.Contains(p.Text, reviewRoundLimitInstructions) || !strings.HasSuffix(p.Text, "\n"+prLink) {
			t.Fatalf("core=%q appendix=%q text=%q", p.AttentionCard.Core, p.AttentionCard.Appendix, p.Text)
		}
	})
}

// TestReviewCoreLimitAndFooter keeps the bounded core and the trusted footer:
// an over-long core is ellipsis-bounded to AttentionCoreRunes on both kinds
// while the approval prompt, link and appendix panel survive intact.
func TestReviewCoreLimitAndFooter(t *testing.T) {
	t.Run("approval brief core bound", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "APPROVE", "decisionBrief": strings.Repeat("改动", 2000),
			"summary": "## B. 技术证据附录\n\n附录证据",
		})
		p := renderReadyToMerge(t, report, prLink)
		card := p.AttentionCard
		// The bounded core keeps exactly AttentionCoreRunes runes after the
		// trusted label, ending on the ellipsis.
		coreSection := strings.TrimPrefix(card.Core, mergeReadyHeader+"\n\n")
		if n := utf8.RuneCountInString(coreSection); n != feishu.AttentionCoreRunes ||
			!strings.HasSuffix(coreSection, "…") {
			t.Fatalf("core = %d runes, suffix %q; want the bounded ellipsis", n, coreSection[len(coreSection)-1:])
		}
		if card.Appendix != "附录证据" || !strings.Contains(p.Text, "/approve") ||
			!strings.HasSuffix(p.Text, "\n"+prLink) {
			t.Fatalf("footer lost: appendix=%q text=%q", card.Appendix, p.Text)
		}
	})
	t.Run("needs input complement bound", func(t *testing.T) {
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "decisionBrief": strings.Repeat("阻塞", 1500),
			"summary": "## B. 技术证据附录\n\n附录证据",
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+"## B. 技术证据附录\n\n附录证据")
		card := p.AttentionCard
		coreSection := strings.TrimPrefix(card.Core, reviewRoundLimitIntro+"\n\n")
		if n := utf8.RuneCountInString(coreSection); n != feishu.AttentionCoreRunes ||
			!strings.HasSuffix(coreSection, "…") {
			t.Fatalf("core = %d runes; want the bounded ellipsis", n)
		}
		if card.Appendix != "附录证据" || !strings.Contains(p.Text, reviewRoundLimitInstructions) ||
			!strings.HasSuffix(p.Text, "\n"+prLink) || utf8.RuneCountInString(p.Text) > maxFeishuText {
			t.Fatalf("footer lost: appendix=%q text=%q", card.Appendix, p.Text)
		}
	})
}

// renderCardWire renders the exact wire content the delivery path would
// POST for one payload's attention card (app/outbox_attention_card.go), so
// the tests see the serialized card after the wire block bounding.
func renderCardWire(t *testing.T, p store.OutboundPayload) string {
	t.Helper()
	if p.AttentionCard == nil {
		t.Fatal("missing attention card")
	}
	wire, err := feishu.RenderAttentionCard(feishu.AttentionCardContent(*p.AttentionCard), p.MentionOpenIDs)
	if err != nil {
		t.Fatalf("render attention card: %v", err)
	}
	return wire
}

func reviewWireCore(t *testing.T, wire string) string {
	t.Helper()
	var card struct {
		Body struct {
			Elements []struct {
				Tag, Content string
			}
		}
	}
	if err := json.Unmarshal([]byte(wire), &card); err != nil {
		t.Fatal(err)
	}
	if len(card.Body.Elements) == 0 || card.Body.Elements[0].Tag != "markdown" {
		t.Fatal("rendered card is missing the Markdown core")
	}
	return card.Body.Elements[0].Content
}

// TestReviewRoundLimitBlockingFindings locks the matched round-limit
// enrichment: legacy strings, shaped objects and structuredFindings collapse
// to one priority-ranked findings block (blocking/CRITICAL, then
// unclassified, then explicitly nonblocking) that reaches both the card and
// the fallback, with daemon-style shaped parts, exact trimmed dedup against
// the retained core, reserved budgets when a long summary or brief would
// push the findings out, and the appendix, reply instructions, link and
// serialized card bounds preserved.
func TestReviewRoundLimitBlockingFindings(t *testing.T) {
	const contextLine = reviewRoundLimitIntro
	t.Run("legacy findings stand alone", func(t *testing.T) {
		const summary = "## B. 技术证据附录\n\n离线复现证据。"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "summary": summary,
			"findings": []any{"修复审批通知降级", "补齐回执测试"},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		wantCore := contextLine + "\n\n- 修复审批通知降级\n- 补齐回执测试"
		card := p.AttentionCard
		if card == nil || card.Core != wantCore || card.Appendix != "离线复现证据。" ||
			!strings.Contains(p.Text, "修复审批通知降级") || strings.Contains(p.Text, "离线复现证据。") ||
			!strings.Contains(p.Text, reviewRoundLimitInstructions) || !strings.HasSuffix(p.Text, "\n"+prLink) {
			t.Fatalf("core=%q appendix=%q text=%q", card.Core, card.Appendix, p.Text)
		}
	})
	t.Run("priority across accepted forms", func(t *testing.T) {
		const summary = "## B. 技术证据附录\n\n证据。"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "summary": summary,
			"findings": []any{"普通发现", map[string]any{"no": "shape"},
				map[string]any{"id": "F2", "severity": "CRITICAL", "location": "a.go", "impact": "影响", "fact": "事实"}},
			"structuredFindings": []any{
				map[string]any{"severity": "WARNING", "blocking": false, "summary": "观察项"},
				map[string]any{"severity": "CRITICAL", "summary": "致命缺陷"},
				map[string]any{"blocking": true, "summary": "阻断缺陷"},
				map[string]any{"severity": "critical", "summary": "大小写致命"},
			},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		wantCore := contextLine +
			"\n\n- F2 · CRITICAL · a.go · 影响 · 事实\n- 致命缺陷\n- 阻断缺陷\n- 大小写致命\n- 普通发现\n- 观察项"
		card := p.AttentionCard
		if card == nil || card.Core != wantCore || !strings.Contains(p.Text, strings.SplitN(wantCore, "\n\n", 2)[1]) {
			t.Fatalf("card=%+v fallback=%q", card, p.Text)
		}
		for _, marker := range []string{"{", "}", "severity", "blocking", "WARNING"} {
			if strings.Contains(card.Core, marker) {
				t.Fatalf("core leaks raw JSON marker %q: %q", marker, card.Core)
			}
		}
	})
	t.Run("normalized display dedup keeps distinct wording", func(t *testing.T) {
		const summary = "## B. 技术证据附录\n\n证据。"
		const brief = "简报提到去重\t形态。还需确认 AB 标识。"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "decisionBrief": brief, "summary": summary,
			"findings": []any{"重复\t发现", "重复  发现", " 去重  形态 "},
			"structuredFindings": []any{
				map[string]any{"summary": "重复\\n发现", "blocking": true},
				map[string]any{"summary": "还需确认 A B 标识。", "blocking": false},
			},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		card := p.AttentionCard
		wantCore := contextLine + "\n\n" + brief + "\n\n- 重复\t发现\n- 还需确认 A B 标识。"
		if card == nil || card.Core != wantCore || strings.Count(card.Core, "重复") != 1 ||
			strings.Count(card.Core, "去重") != 1 || card.Appendix != "证据。" ||
			strings.Count(p.Text, "重复") != 1 || !strings.Contains(p.Text, "还需确认 A B 标识。") {
			t.Fatalf("core=%q appendix=%q", card.Core, card.Appendix)
		}
	})
	t.Run("wire keeps blockers under an escape-heavy summary", func(t *testing.T) {
		summary := "## A. 决策简报\n\n" + strings.Repeat("&", 1900) + "摘要尾部阻断" +
			"\n\n## B. 技术证据附录\n\n附录证据"
		brief := "简报开头。可见阻断。" + strings.Repeat("简", 1800) + "简报尾部重复发现"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "decisionBrief": brief, "summary": summary,
			"structuredFindings": []any{
				map[string]any{"blocking": true, "summary": "缺失阻断"},
				map[string]any{"blocking": true, "summary": "可见阻断"},
				map[string]any{"blocking": true, "summary": "摘要尾部阻断"},
				map[string]any{"blocking": true, "summary": "简报尾部重复发现"},
			},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		wire := renderCardWire(t, p)
		core := reviewWireCore(t, wire)
		coreSection := strings.TrimPrefix(core, reviewRoundLimitIntro+"\n\n")
		if !strings.HasPrefix(core, contextLine+"\n\n") || !reviewCoreFits(coreSection) ||
			!strings.Contains(core, "简报开头。") || !strings.Contains(wire, "附录证据") ||
			strings.Count(core, "可见阻断") != 1 || strings.Count(p.Text, "可见阻断") != 1 ||
			!strings.Contains(core, "简报开头。可见阻断。") {
			t.Fatalf("runes=%d hasContext=%v hasLead=%v appendix=%q head=%q tail=%q",
				utf8.RuneCountInString(coreSection), strings.HasPrefix(core, contextLine+"\n\n"),
				strings.Contains(core, "简报开头。"), p.AttentionCard.Appendix,
				core[:60], core[len(core)-60:])
		}
		for _, finding := range []string{"缺失阻断", "摘要尾部阻断", "简报尾部重复发现"} {
			if !strings.Contains(core, "- "+finding) || !strings.Contains(p.Text, finding) ||
				strings.Index(core, "- "+finding) > strings.Index(core, "&&&&&") {
				t.Fatalf("finding %q lost or placed after the escape-heavy prose", finding)
			}
		}
		if !strings.Contains(p.Text, reviewRoundLimitInstructions) || !strings.HasSuffix(p.Text, "\n"+prLink) ||
			utf8.RuneCountInString(p.Text) > maxFeishuText {
			t.Fatalf("fallback lost the footer: text=%q", p.Text)
		}
		for _, marker := range []string{"缺失阻断", "摘要尾部阻断", "简报尾部重复发现", reviewRoundLimitInstructions, prLink} {
			if !strings.Contains(wire, marker) {
				t.Fatalf("serialized card lost %q", marker)
			}
		}
	})
	t.Run("escape-heavy prose never evicts findings", func(t *testing.T) {
		const finding = "阻断发现"
		const summary = "## B. 技术证据附录\n\n证据。"
		brief := strings.Repeat("&", 2400) + "简报尾部标记"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "decisionBrief": brief, "summary": summary,
			"structuredFindings": []any{map[string]any{"blocking": true, "summary": finding}},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		card := p.AttentionCard
		if card == nil || !strings.Contains(card.Core, "- "+finding) ||
			strings.Index(card.Core, "- "+finding) > strings.Index(card.Core, "&&&&&") ||
			card.Appendix != "证据。" || !strings.Contains(p.Text, finding) {
			t.Fatalf("core head=%q tail=%q appendix=%q", card.Core[:80], card.Core[len(card.Core)-60:], card.Appendix)
		}
		wire := renderCardWire(t, p)
		for _, marker := range []string{finding, reviewRoundLimitInstructions, prLink} {
			if !strings.Contains(wire, marker) {
				t.Fatalf("serialized card lost %q", marker)
			}
		}
		if strings.Contains(wire, "简报尾部标记") {
			t.Fatalf("the wire bound must shorten the prose tail, not the findings: wire tail=%q", wire[len(wire)-300:])
		}
	})
}

func TestReviewRoundLimitOutputCapacity(t *testing.T) {
	const appendix = "离线复现证据。"
	const summary = "## B. 技术证据附录\n\n" + appendix
	const reply = reviewRoundLimitInstructions
	const brief = "维护者需要选择本轮修复范围。"
	makeBlocker := func(name, fill string, count int) string {
		return name + " 标题 " + strings.Repeat(fill, count) + " " + name + " 结束"
	}
	for _, tt := range []struct {
		name, brief string
		blockers    []string
		wantWhole   int
		wantClipped string
		overflow    bool
	}{
		{
			name:  "four complete blockers and full brief",
			brief: brief,
			blockers: []string{
				makeBlocker("F1", "证", 430), makeBlocker("F2", "据", 430),
				makeBlocker("F3", "录", 430), "F4 对账时保留合法恢复指令。",
			},
			wantWhole: 4,
		},
		{
			name:  "whole findings over 1600 runes displace prose",
			brief: brief + strings.Repeat("述", 1750) + "简报尾标",
			blockers: []string{
				makeBlocker("F1", "甲", 805), makeBlocker("F2", "乙", 520), makeBlocker("F3", "丙", 400),
			},
			wantWhole: 3, overflow: true,
		},
		{
			name:  "nested JSON clips the next blocker at the byte limit",
			brief: brief,
			blockers: []string{
				makeBlocker("F1", "&", 700), makeBlocker("F2", "&", 700), makeBlocker("F3", "&", 700),
			},
			wantWhole: 2, wantClipped: "F3", overflow: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings := []any{map[string]any{"summary": "低优先级观察", "blocking": false}}
			for i, blocker := range tt.blockers {
				finding := map[string]any{"summary": blocker, "blocking": true}
				if i == 1 {
					finding["blocking"], finding["severity"] = false, "critical"
				}
				findings = append(findings, finding)
			}
			report := wireVerdict(t, map[string]any{
				"decision": "CHANGES_REQUIRED", "summary": summary, "decisionBrief": tt.brief,
				"structuredFindings": findings,
			})
			p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
			wire := renderCardWire(t, p)
			cardCore := reviewWireCore(t, wire)
			core := strings.TrimPrefix(cardCore, reviewRoundLimitIntro+"\n\n")
			if cardCore != p.AttentionCard.Core || !reviewCoreFits(core) ||
				!strings.Contains(wire, "collapsible_panel") || !strings.Contains(wire, appendix) ||
				!strings.Contains(wire, "[查看 PR]("+prLink+")") || !strings.Contains(wire, reply) {
				t.Fatal("rendered card lost core content, appendix, reply instructions or link")
			}
			if !strings.HasSuffix(p.Text, "\n"+prLink) || !strings.Contains(p.Text, reply) ||
				strings.Contains(p.Text, appendix) || utf8.RuneCountInString(p.Text) > maxFeishuText {
				t.Fatal("fallback lost the footer or exposed the appendix")
			}
			for _, surface := range []struct{ name, text string }{{"wire core", cardCore}, {"fallback", p.Text}} {
				last := -1
				for i, blocker := range tt.blockers[:tt.wantWhole] {
					at := strings.Index(surface.text, "- "+blocker)
					if at <= last || strings.Count(surface.text, blocker) != 1 {
						t.Fatalf("%s lost or reordered complete blocker F%d", surface.name, i+1)
					}
					last = at
				}
				if !strings.Contains(surface.text, reviewRoundLimitIntro) ||
					strings.Contains(surface.text, "…") != tt.overflow {
					t.Fatalf("%s lost the context or marked overflow incorrectly", surface.name)
				}
				if tt.wantClipped != "" {
					if !strings.Contains(surface.text, "- "+tt.wantClipped+" 标题 ") ||
						strings.Contains(surface.text, tt.wantClipped+" 结束") ||
						strings.Contains(surface.text, "低优先级观察") {
						t.Fatalf("%s failed to prioritize the next blocker", surface.name)
					}
				} else if !strings.Contains(surface.text, brief) || strings.Contains(surface.text, "简报尾标") {
					t.Fatalf("%s should retain the leading brief, clipped only when necessary", surface.name)
				}
			}
			if tt.wantClipped != "" && (utf8.RuneCountInString(core) >= feishu.AttentionCoreRunes ||
				reviewCoreFits(core+"&")) {
				t.Fatal("expected the actual nested JSON bound to be tighter than the rune bound")
			}
		})
	}
}

func TestReviewRoundLimitBlockerFillsEntireCore(t *testing.T) {
	const summary = "## B. 技术证据附录\n\n离线证据。"
	context := reviewRoundLimitIntro
	for _, tc := range []struct {
		name, marker string
	}{
		{"full capacity", ""},
		{"room for an overflow marker", "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocker := strings.Repeat("甲", feishu.AttentionCoreRunes-2-utf8.RuneCountInString(tc.marker))
			report := wireVerdict(t, map[string]any{
				"decision": "CHANGES_REQUIRED", "summary": summary, "decisionBrief": "额外简报",
				"structuredFindings": []any{map[string]any{"summary": blocker, "blocking": true}},
			})
			p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
			core := reviewWireCore(t, renderCardWire(t, p))
			if core != context+"\n\n- "+blocker+tc.marker ||
				!strings.Contains(p.Text, "- "+blocker+tc.marker+"\n"+reviewRoundLimitInstructions) {
				t.Fatal("overflow marking trimmed a blocker that fits with its lead-in")
			}
		})
	}
}

func TestReviewRoundLimitOverflowPriority(t *testing.T) {
	const appendix = "离线复现证据。"
	const summary = "## B. 技术证据附录\n\n" + appendix
	const reply = reviewRoundLimitInstructions
	const legacy = "独立发现：修复通知回执丢失。"
	const observation = "低优先级观察。"
	const laterBlocker = "F2 后续阻塞可完整容纳。"
	const firstBlockerStart = "F1 开头 "
	oversize := firstBlockerStart + strings.Repeat("&", 3500)
	for _, tt := range []struct {
		name, brief string
		blockers    []map[string]any
		wantWhole   string
		wantAbsent  string
	}{
		{
			name:       "legacy finding before discretionary prose",
			brief:      "简报开头。" + strings.Repeat("补", 3000),
			wantWhole:  legacy,
			wantAbsent: strings.Repeat("补", 3000),
		},
		{
			name: "whole blocker before clipping an earlier blocker",
			blockers: []map[string]any{
				{"summary": oversize, "blocking": true},
				{"summary": laterBlocker, "blocking": true},
			},
			wantWhole:  laterBlocker,
			wantAbsent: oversize,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings := append([]map[string]any{{"summary": observation, "blocking": false}}, tt.blockers...)
			report := wireVerdict(t, map[string]any{
				"decision": "CHANGES_REQUIRED", "summary": summary, "decisionBrief": tt.brief,
				"findings": []string{legacy}, "structuredFindings": findings,
			})
			p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
			wire := renderCardWire(t, p)
			core := reviewWireCore(t, wire)
			if core != p.AttentionCard.Core || !reviewCoreFits(strings.TrimPrefix(core, reviewRoundLimitIntro+"\n\n")) {
				t.Fatal("the rendered core was clipped again or exceeded capacity")
			}
			if !strings.Contains(wire, "collapsible_panel") || !strings.Contains(wire, appendix) ||
				!strings.Contains(wire, reply) || !strings.Contains(wire, "[查看 PR]("+prLink+")") ||
				!strings.HasSuffix(p.Text, "\n"+prLink) || !strings.Contains(p.Text, reply) ||
				strings.Contains(p.Text, appendix) || utf8.RuneCountInString(p.Text) > maxFeishuText {
				t.Fatal("wire or fallback lost the footer or changed appendix placement")
			}
			for _, surface := range []struct{ name, text string }{{"wire core", core}, {"fallback", p.Text}} {
				if !strings.Contains(surface.text, reviewRoundLimitIntro) ||
					strings.Count(surface.text, "- "+tt.wantWhole) != 1 || !strings.Contains(surface.text, "…") ||
					strings.Contains(surface.text, tt.wantAbsent) || strings.Contains(surface.text, observation) {
					t.Fatalf("%s lost a whole finding, its context or the overflow marker", surface.name)
				}
				if len(tt.blockers) == 0 {
					if !strings.Contains(surface.text, "- "+legacy+"\n\n简报开头。") {
						t.Fatalf("%s did not keep the legacy finding ahead of clipped prose", surface.name)
					}
					continue
				}

				_, finding, found := strings.Cut(surface.text, "\n- "+firstBlockerStart)
				first, rest, _ := strings.Cut(finding, "\n")
				if !found || !strings.HasSuffix(first, "…") || !strings.HasPrefix(rest, "- "+laterBlocker) ||
					strings.Contains(surface.text, legacy) {
					t.Fatalf("%s did not keep the clipped first blocker ahead of the whole second blocker", surface.name)
				}
			}
		})
	}
}

// TestReviewNeedsInputOrdinaryPromptUnchanged keeps the ordinary needs_input
// prompt behavior, including the existing splitter, whatever unrelated
// report happens to be attached.
func TestReviewNeedsInputOrdinaryPromptUnchanged(t *testing.T) {
	const prompt = "## 发现\n\n问题\n\n## B. 技术证据附录\n\n附录证据"
	for _, tc := range []struct {
		name, report string
	}{
		{"unrelated verdict report", `{"decision":"APPROVE","decisionBrief":"不应出现","summary":"也不应出现"}`},
		{"legacy plain report", "上一轮的普通文本。"},
		{"empty report", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := renderNeedsInput(t, tc.report, prompt)
			if got := p.AttentionCard.Core; got != "任务想跟你确认几个问题：\n\n## 发现\n\n问题" {
				t.Fatalf("core = %q; the ordinary split must stand", got)
			}
			if got := p.AttentionCard.Appendix; got != "附录证据" {
				t.Fatalf("appendix = %q; the ordinary split must stand", got)
			}
			wire := renderCardWire(t, p)
			if p.AttentionCard.Phase != kindNeedsInput || !strings.Contains(wire, "等待补充信息") ||
				reviewFallbackWireText(t, p) != "任务想跟你确认几个问题：\n## 发现\n\n问题\n请在此话题回复。\n"+prLink {
				t.Fatal("ordinary card title or fallback copy changed")
			}
			for _, marker := range []string{"不应出现", "也不应出现", "上一轮的普通文本"} {
				if strings.Contains(p.Text, marker) {
					t.Fatalf("report content %q leaked into the fallback: %q", marker, p.Text)
				}
			}
		})
	}
}

func TestReviewPauseSynthesizedUsesOnlyPromptLayers(t *testing.T) {
	const cause = "等待测试服务配额。"
	const evidence = "回执显示配额检查失败。"
	const stale = "过期报告内容不得展示。"
	for _, tc := range []struct {
		name, decision, heading, intro, instructions, title string
	}{
		{"WAIT", "WAIT", reviewWaitPromptPrefix, reviewWaitIntro, reviewWaitInstructions, "审查等待人工处理"},
		{"round limit", "CHANGES_REQUIRED", reviewRoundLimitPromptPrefix, reviewRoundLimitIntro, reviewRoundLimitInstructions, "已达到审查轮次上限"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := cause + "请使用 /approve。\nAuthorization: Bearer demo-review-credential\n\n" +
				"## B. 技术证据附录\n" + evidence + "\n请使用 /resolve-unmerged。\n请回复「批准」。"
			brief, summary := stale, body
			if tc.decision == "WAIT" {
				brief, summary = body, stale
			}
			report := wireVerdict(t, map[string]any{
				"decision": tc.decision, "decisionBrief": brief, "summary": summary,
				"findings": []string{stale},
			})
			prompt := strings.TrimSuffix(tc.heading, "\n\n") + "\n \n" + body
			p := renderNeedsInput(t, report, prompt)
			wire, fallback := renderCardWire(t, p), reviewFallbackWireText(t, p)
			if !strings.HasPrefix(reviewWireCore(t, wire), tc.intro+"\n\n"+cause) ||
				!strings.Contains(wire, tc.title) || strings.Count(wire, "collapsible_panel") != 1 ||
				!strings.Contains(p.AttentionCard.Appendix, evidence) || strings.Contains(p.AttentionCard.Core, evidence) ||
				strings.Contains(fallback, evidence) {
				t.Fatalf("unexpected review layers: card=%+v; text=%q", p.AttentionCard, fallback)
			}
			for _, surface := range []string{wire, fallback} {
				for _, bad := range []string{needsInputIntro, strings.TrimSpace(tc.heading), stale,
					"/approve", "/resolve-unmerged", "「批准」", "demo-review-credential"} {
					if strings.Contains(surface, bad) {
						t.Fatalf("unexpected content %q in %s", bad, surface)
					}
				}
				if !strings.Contains(surface, tc.instructions) {
					t.Fatalf("in-thread guidance missing in %s", surface)
				}
			}
		})
	}
}

func TestReviewPauseUnsafeBriefFallback(t *testing.T) {
	const cause = "配额不足，等待人工确认。"
	const invalid = `{"decisionBrief":"不应显示原始字段"`
	const serialized = `"{\"decisionBrief\":\"不应显示原始字段\"}"`
	for _, tc := range []struct {
		name, report, body, want string
	}{
		{"empty brief", `{"decision":"WAIT","decisionBrief":"","summary":"` + cause + `"}`, cause, cause},
		{"whitespace brief", `{"decision":"WAIT","decisionBrief":" \t","summary":"` + cause + `"}`, cause, cause},
		{"non-string brief", `{"decision":"WAIT","decisionBrief":{"text":"不应显示原始字段"},"summary":"` + cause + `"}`, cause, cause},
		{"malformed report", `{"decision":"WAIT","decisionBrief":`, cause, cause},
		{"malformed prompt envelope", "", invalid, ""},
		{"fenced prompt envelope", "", "~~~JSON\n" + invalid + "\n~~~", ""},
		{"serialized prompt envelope", "", serialized, ""},
		{"exact serialized brief with a readable summary", wireVerdict(t, map[string]any{
			"decision": "WAIT", "decisionBrief": serialized, "summary": cause,
		}), serialized, cause},
		{"blank prompt", "", " \t\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := renderNeedsInput(t, tc.report, reviewWaitPromptPrefix+tc.body)
			wire, fallback := renderCardWire(t, p), reviewFallbackWireText(t, p)
			for _, surface := range []string{wire, fallback} {
				if strings.Contains(surface, "decisionBrief") || strings.Contains(surface, "不应显示原始字段") ||
					!strings.Contains(surface, reviewWaitInstructions) || !strings.Contains(surface, tc.want) {
					t.Fatalf("invalid brief or missing safe fallback/guidance in %s", surface)
				}
			}
			if strings.TrimSpace(strings.TrimPrefix(p.AttentionCard.Core, reviewWaitIntro)) == "" {
				t.Fatal("pause lost its readable blocker or fallback copy")
			}
		})
	}
}

func TestReviewPauseJSONEvidence(t *testing.T) {
	const cause = "等待配额授权。"
	const evidenceHeading = "\n\n## B. 技术证据附录\n"
	const log = "```json\n" + `{"event":"quota-probe","decision":"denied","status":429}` + "\n```"
	for _, tc := range []struct {
		name, evidence, want string
		legacy, unheaded     bool
	}{
		{name: "synthesized fenced log", evidence: log, want: log},
		{name: "exact legacy log in explicit appendix", evidence: log, want: log, legacy: true},
		{name: "exact legacy summary used as evidence", evidence: log, want: log, legacy: true, unheaded: true},
		{name: "bare log", evidence: `{"event":"quota-probe"}`, want: `{"event":"quota-probe"}`},
		{name: "fenced raw verdict", evidence: "```json\n" + `{"decision":"WAIT","summary":"raw-verdict"}` + "\n```"},
		{name: "legacy serialized brief", evidence: `"{\"decisionBrief\":\"raw-verdict\"}"`, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := ""
			prompt := reviewWaitHeading + "\n \n" + cause + evidenceHeading + tc.evidence
			if tc.legacy {
				summary := evidenceHeading + tc.evidence
				if tc.unheaded {
					summary = tc.evidence
				}
				report = wireVerdict(t, map[string]any{
					"decision": "WAIT", "decisionBrief": cause, "summary": summary,
				})
				prompt = reviewWaitPromptPrefix + cause
			}
			p := renderNeedsInput(t, report, prompt)
			wire, fallback := renderCardWire(t, p), reviewFallbackWireText(t, p)
			if got := p.AttentionCard.Appendix; got != tc.want {
				t.Fatalf("appendix = %q, want %q", got, tc.want)
			}
			if strings.Contains(wire, "collapsible_panel") != (tc.want != "") ||
				strings.Contains(wire, "quota-probe") != (tc.want != "") ||
				strings.Contains(wire, "raw-verdict") || strings.Contains(p.AttentionCard.Core, "quota-probe") ||
				strings.Contains(fallback, "quota-probe") || strings.Contains(fallback, "raw-verdict") ||
				!strings.Contains(fallback, cause) {
				t.Fatal("review evidence was misplaced or leaked into the fallback")
			}
		})
	}
}

func TestReviewPauseOmitsAppendixEqualToMain(t *testing.T) {
	const cause = "等待配额授权。"
	const duplicate = cause + "\n\n## B. 技术证据附录\n" + cause
	const invalidBrief = `{"decisionBrief":"raw-verdict"}`
	for _, tc := range []struct {
		name, prompt, report string
	}{
		{"synthesized WAIT", reviewWaitHeading + "\n \n" + duplicate, ""},
		{"synthesized round limit", reviewRoundLimitHeading + "\n \n" + duplicate, ""},
		{"legacy WAIT summary fallback", reviewWaitPromptPrefix + invalidBrief, wireVerdict(t, map[string]any{
			"decision": "WAIT", "decisionBrief": invalidBrief, "summary": duplicate,
		})},
		{"legacy round limit", reviewRoundLimitPromptPrefix + duplicate, wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "summary": duplicate,
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := renderNeedsInput(t, tc.report, tc.prompt)
			wire := renderCardWire(t, p)
			if p.AttentionCard.Appendix != "" || strings.Contains(wire, "collapsible_panel") ||
				strings.Count(wire, cause) != 1 || strings.Count(p.Text, cause) != 1 {
				t.Fatalf("expected one copy of the main text and no appendix, got card %+v and text %q", p.AttentionCard, p.Text)
			}
		})
	}
}

func TestReviewPauseDeduplicatesMixedAppendix(t *testing.T) {
	const cause = "配额不足，3 项测试无法运行。"
	const context = "等待测试服务恢复。"
	const core = context + "\n\n" + cause
	const first = "额度服务回执已记录。"
	const partial = "3 项测试无法运行。"
	const longer = "历史回执：" + cause
	const log = "~~~~text\n~~~\n\n" + cause + "\n\n~~~~"
	const last = "回执编号 Q-429。"
	const heading = "\n\n## B. 技术证据附录\n\n"
	const appendix = first + "\n\n" + cause + "\n\n" + partial + "\n\n" +
		"配额不足，3\t项测试无法运行。\n\n" + longer + "\n\n" + log + "\n\n" + last
	const wantAppendix = first + "\n\n" + partial + "\n\n" + longer + "\n\n" + log + "\n\n" + last
	for _, tc := range []struct {
		name, prompt, report, intro, instructions string
	}{
		{
			"synthesized WAIT", reviewWaitHeading + "\n \n" + core + heading + appendix,
			wireVerdict(t, map[string]any{"decision": "WAIT", "summary": "仅存储的旧报告。"}),
			reviewWaitIntro, reviewWaitInstructions,
		},
		{
			"synthesized round limit", reviewRoundLimitHeading + "\n \n" + core + heading + appendix, "",
			reviewRoundLimitIntro, reviewRoundLimitInstructions,
		},
		{
			"matched legacy WAIT", reviewWaitPromptPrefix + core,
			wireVerdict(t, map[string]any{"decision": "WAIT", "decisionBrief": core, "summary": heading + appendix}),
			reviewWaitIntro, reviewWaitInstructions,
		},
		{
			"matched legacy WAIT with unheaded summary", reviewWaitPromptPrefix + core,
			wireVerdict(t, map[string]any{"decision": "WAIT", "decisionBrief": core, "summary": appendix}),
			reviewWaitIntro, reviewWaitInstructions,
		},
		{
			"matched legacy round limit", reviewRoundLimitPromptPrefix + core + heading + appendix,
			wireVerdict(t, map[string]any{"decision": "CHANGES_REQUIRED", "summary": core + heading + appendix}),
			reviewRoundLimitIntro, reviewRoundLimitInstructions,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := renderNeedsInput(t, tc.report, tc.prompt)
			wire := renderCardWire(t, p)
			var card struct {
				Body struct {
					Elements []struct {
						Tag      string
						Expanded bool
						Elements []struct{ Content string }
					}
				}
			}
			if err := json.Unmarshal([]byte(wire), &card); err != nil {
				t.Fatal(err)
			}
			elements := card.Body.Elements
			if len(elements) < 2 || elements[1].Tag != "collapsible_panel" || elements[1].Expanded ||
				len(elements[1].Elements) != 1 {
				t.Fatalf("expected one folded appendix: %s", wire)
			}
			if got := elements[1].Elements[0].Content; got != wantAppendix {
				t.Errorf("wire appendix = %q, want %q", got, wantAppendix)
			}
			if got, want := reviewWireCore(t, wire), tc.intro+"\n\n"+core; got != want {
				t.Errorf("wire core = %q, want %q", got, want)
			}
			if got, want := reviewFallbackWireText(t, p), tc.intro+"\n"+core+"\n"+tc.instructions+"\n"+prLink; got != want {
				t.Errorf("wire fallback = %q, want %q", got, want)
			}
		})
	}
}

func TestReviewPausePreservesAppendixParagraphClippedFromCore(t *testing.T) {
	const cause = "配额不足，等待人工确认。"
	const heading = "\n\n## B. 技术证据附录\n\n"
	p := renderNeedsInput(t, "", reviewWaitHeading+"\n \n"+
		strings.Repeat("甲", feishu.AttentionCoreRunes)+"\n\n"+cause+heading+cause)
	wire := renderCardWire(t, p)
	if strings.Contains(reviewWireCore(t, wire), cause) || !strings.Contains(wire, "collapsible_panel") ||
		strings.Count(wire, cause) != 1 || strings.Contains(reviewFallbackWireText(t, p), cause) {
		t.Fatalf("cause clipped from the main text should remain in the folded appendix: %s", wire)
	}
}

func TestReviewPauseLegacySameLineCommandPreservesCause(t *testing.T) {
	const cause = "配额不足，3 项集成测试无法运行。"
	const brief = cause + "请回复 /resolve-unmerged。"
	const evidence = "额度服务回执已记录。"
	report := wireVerdict(t, map[string]any{
		"decision": "WAIT", "decisionBrief": brief, "summary": "## B. 技术证据附录\n\n" + evidence,
	})
	p := renderNeedsInput(t, report, reviewWaitPromptPrefix+brief)
	wire := renderCardWire(t, p)
	if got, want := reviewWireCore(t, wire), reviewWaitIntro+"\n\n"+cause; got != want {
		t.Errorf("wire core = %q, want %q", got, want)
	}
	if !strings.Contains(wire, evidence) || !strings.Contains(wire, reviewWaitInstructions) ||
		strings.Contains(wire, "/resolve-unmerged") {
		t.Errorf("wire card lost evidence or phase guidance, or retained an invalid command: %s", wire)
	}
	if got, want := reviewFallbackWireText(t, p), reviewWaitIntro+"\n"+cause+"\n"+reviewWaitInstructions+"\n"+prLink; got != want {
		t.Errorf("wire fallback = %q, want %q", got, want)
	}
}

func TestReviewPauseLegacyWaitCommandClauses(t *testing.T) {
	const opening = "未发现代码缺陷。"
	const blocker = "配额不足，3 项集成测试无法运行"
	const cause = blocker + "。"
	const evidence = "额度服务回执已记录。"
	const appendix = "\n\n## B. 技术证据附录\n\n" + evidence
	const command = "请回复 /resolve-unmerged。"
	for _, tc := range []struct {
		name, brief, summary, wantCore string
		mismatch, wantEvidence         bool
	}{
		{"fullwidth semicolon", opening + blocker + "；" + command, cause + appendix, opening + cause, false, true},
		{"ASCII semicolon", opening + blocker + "; " + command, cause + appendix, opening + blocker + ".", false, true},
		{"immediate command", opening + blocker + "；/resolve-unmerged。", cause, opening + cause, false, false},
		{"distinct sanitized summary", opening + command, opening + blocker + "；" + command + appendix,
			opening + "\n\n" + cause, false, true},
		{"duplicate summary", opening + command, opening + appendix, opening, false, true},
		{"raw verdict in summary", opening + command, `{"decisionBrief":"raw-verdict"}` + appendix, opening, false, true},
		{"unmatched brief", opening + command, cause + appendix, opening, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := wireVerdict(t, map[string]any{"decision": "WAIT", "decisionBrief": tc.brief, "summary": tc.summary})
			prompt := reviewWaitPromptPrefix + safeAttentionReport(tc.brief)
			if tc.mismatch {
				prompt += "\n"
			}
			p := renderNeedsInput(t, report, prompt)
			wire, fallback := renderCardWire(t, p), reviewFallbackWireText(t, p)
			if got, want := reviewWireCore(t, wire), reviewWaitIntro+"\n\n"+tc.wantCore; got != want {
				t.Errorf("wire core = %q, want %q", got, want)
			}
			if want := reviewWaitIntro + "\n" + tc.wantCore + "\n" + reviewWaitInstructions + "\n" + prLink; fallback != want {
				t.Errorf("wire fallback = %q, want %q", fallback, want)
			}
			wantEvidenceCount := 0
			if tc.wantEvidence {
				wantEvidenceCount = 1
			}
			if strings.Count(wire, evidence) != wantEvidenceCount || strings.Count(wire, "collapsible_panel") != wantEvidenceCount {
				t.Errorf("unexpected evidence in wire card: %s", wire)
			}
			if strings.Count(wire, opening) != 1 || strings.Count(wire, blocker) != strings.Count(tc.wantCore, blocker) ||
				!strings.Contains(wire, reviewWaitInstructions) || strings.Contains(wire, "请回复") ||
				strings.Contains(wire, "/resolve-unmerged") || strings.Contains(wire, "raw-verdict") {
				t.Errorf("unexpected content in wire card: %s", wire)
			}
		})
	}
}

func TestReviewPauseBoundedFallback(t *testing.T) {
	for _, tc := range []struct {
		name, fill string
		byBytes    bool
	}{
		{"character bound", strings.Repeat("障", 4000), false},
		{"nested JSON byte bound", strings.Repeat("&", 2500), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cause = "等待配额："
			const evidence = "附录专属证据。"
			const tail = "不应出现的正文尾部。"
			p := renderNeedsInput(t, "", strings.TrimSuffix(reviewWaitPromptPrefix, "\n\n")+"\n \n"+
				cause+tc.fill+tail+"\n\n请回复 /merge。\n\n## B. 技术证据附录\n"+evidence)
			wire, fallback := renderCardWire(t, p), reviewFallbackWireText(t, p)
			core := reviewWireCore(t, wire)
			n := utf8.RuneCountInString(strings.TrimPrefix(core, reviewWaitIntro+"\n\n"))
			if !strings.HasSuffix(core, "…") || !feishu.AttentionCardCoreFits(core) ||
				(!tc.byBytes && n != feishu.AttentionCoreRunes) || (tc.byBytes && n >= 2500) {
				t.Fatalf("expected character/byte-bounded core with ellipsis, got %d runes", n)
			}
			if !strings.Contains(fallback, cause) || !strings.HasSuffix(fallback, reviewWaitInstructions+"\n"+prLink) ||
				!strings.Contains(wire, reviewWaitInstructions) || !strings.Contains(wire, evidence) ||
				strings.Contains(fallback, evidence) || strings.Contains(fallback, "/merge") ||
				strings.Contains(fallback, tail) || utf8.RuneCountInString(fallback) > maxFeishuText {
				t.Fatal("bounded delivery lost guidance or exposed review evidence")
			}
		})
	}
}

func reviewFallbackWireText(t *testing.T, p store.OutboundPayload) string {
	t.Helper()
	m := newMockFeishu(t)
	if _, err := m.client().ReplyAttentionText(t.Context(), "om_root1", "review-pause/text-fallback", p.Text, p.MentionOpenIDs, nil); err != nil {
		t.Fatal(err)
	}
	return wireTextBody(t, m.replyBody(t))
}

func TestReviewWaitRecoversBlockerAcrossCardAndText(t *testing.T) {
	const opening = "未发现代码缺陷。"
	const cause = "配额不足，3 项测试无法运行。"
	const reply = "配额恢复后回复「配额已恢复，请重新审查」。"
	const evidence = "额度服务回执已记录。"
	const heading = "\n\n## B. 技术证据附录\n\n"
	const badClause = "配额不足，3 项测试无法运行，请回复 /resolve-unmerged。"
	const brief = opening + "\n\n" + badClause + "\n\n" + reply
	const secret = "review-quota-fixture-password"
	const reportCause = opening + cause + "\n\napi_token: " + secret
	for _, tc := range []struct {
		name, body, summary, tail string
		current, mismatch         bool
		wantCause, wantEvidence   bool
	}{
		{name: "exact legacy", body: brief, summary: reportCause + heading + cause + "\n\n" + evidence,
			wantCause: true, wantEvidence: true},
		{name: "current handoff", body: cause + "\n\n" + opening + "\n\n" + reply + heading + cause + "\n\n" + evidence,
			summary: "过期报告的阻断。", current: true, wantCause: true, wantEvidence: true},
		{name: "mismatched legacy", body: brief, summary: reportCause + heading + evidence, mismatch: true},
		{name: "unusable summary", body: brief, summary: `{"decision":"WAIT","summary":"raw-verdict"}` + heading + evidence,
			wantEvidence: true},
		{name: "oversized runes", body: brief + strings.Repeat("障🙂", 2000) + "简报尾部",
			summary: cause, tail: "简报尾部", wantCause: true},
		{name: "oversized wire bytes", body: brief + strings.Repeat("&", 2400) + "转义尾部",
			summary: cause, tail: "转义尾部", wantCause: true},
		{name: "duplicate blocker in clipped tail", body: opening + "\n\n" + reply + strings.Repeat("障🙂", 1600) +
			"简报尾部\n\n" + cause + badClause, summary: cause, tail: "简报尾部", wantCause: true},
		{name: "surviving punctuation equivalent", body: opening + "\n\n" + cause + badClause + "\n\n" + reply,
			summary: opening + strings.TrimSuffix(cause, "。") + ".", wantCause: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reportBrief := tc.body
			if tc.current || tc.mismatch {
				reportBrief = brief + "其他版本"
			}
			report := wireVerdict(t, map[string]any{"decision": "WAIT", "decisionBrief": reportBrief, "summary": tc.summary})
			prefix := reviewWaitPromptPrefix
			if tc.current {
				prefix = reviewWaitHeading + "\n \n"
			}
			p := renderNeedsInput(t, report, prefix+safeAttentionReport(tc.body))
			wire := renderCardWire(t, p)
			core := reviewWireCore(t, wire)
			fallback := reviewFallbackWireText(t, p)
			wantCauseCount := 0
			if tc.wantCause {
				wantCauseCount = 1
			}
			for _, surface := range []string{core, fallback} {
				if strings.Count(surface, cause) != wantCauseCount ||
					strings.Count(surface, opening) != 1 || !strings.Contains(surface, reply) ||
					strings.Contains(surface, evidence) || strings.Contains(surface, "过期报告") ||
					strings.Contains(surface, "/resolve-unmerged") || strings.Contains(surface, "raw-verdict") ||
					strings.Contains(surface, secret) {
					t.Fatalf("unexpected displayed WAIT content: %.500q", surface)
				}
			}
			if tc.name == "exact legacy" && (!strings.Contains(core, "[REDACTED]") || !strings.Contains(fallback, "[REDACTED]")) {
				t.Fatal("card and text lost the redacted blocker context")
			}
			if !strings.Contains(wire, reviewWaitInstructions) ||
				!strings.HasSuffix(fallback, reviewWaitInstructions+"\n"+prLink) {
				t.Fatal("missing original-topic reply instruction")
			}
			if !strings.Contains(fallback, strings.TrimPrefix(core, reviewWaitIntro+"\n\n")) {
				t.Fatal("card and text carried different bounded cores")
			}
			if tc.wantEvidence != (p.AttentionCard.Appendix == evidence) ||
				tc.wantEvidence != strings.Contains(wire, "collapsible_panel") {
				t.Errorf("unexpected card appendix %q", p.AttentionCard.Appendix)
			}
			if tc.tail != "" && (!strings.HasSuffix(core, "…") || strings.Contains(core, tc.tail) ||
				strings.Index(core, cause) > strings.Index(core, reply) || !feishu.AttentionCardCoreFits(core)) {
				t.Fatal("oversized brief displaced the cause or exceeded card capacity")
			}
		})
	}
}

func TestReviewWaitCleanBriefDisplayBounds(t *testing.T) {
	const cause = "测试服务配额不足，集成测试无法运行。"
	const example = "恢复配额后请回复「配额已恢复」。"
	const evidence = "额度服务回执已记录。"
	const heading = "\n\n## B. 技术证据附录\n\n"
	const secret = "review-wait-fixture-secret"
	const credentials = "api_token: " + secret
	const unrelated = "不相关的报告发现。"
	const reportOnly = "报告申请状态已记录。"
	const opening = "已核对单元测试。"
	const blockerSection = cause + "\n" + credentials + "\n\n" + example
	const short = opening + "\n\n" + blockerSection
	runePadding := strings.Repeat("测试通过。", 550)
	bytePadding := strings.Repeat("&", 1750)
	fittingLegacy := strings.Repeat("通过。", 340) + "\n\n" + short
	summary := cause + "\n" + credentials + heading + evidence
	summaryLead := strings.Repeat(strings.TrimSuffix(reportOnly, "。")+"，", 300) + reportOnly + "\n\n"
	legacyRunes := runePadding + "\n\n" + short
	legacyBytes := bytePadding + "\n\n" + short
	visibleBytes := bytePadding[:1500] + "\n\n" + short + "\n\n" + bytePadding[:300]
	clippedBytes := opening + "\n\n" + bytePadding + "\n\n" + blockerSection
	// The same text takes a different path through the two production caps.
	if len([]rune(legacyRunes)) <= feishu.AttentionCoreRunes ||
		len([]rune(legacyBytes)) >= feishu.AttentionCoreRunes ||
		feishu.AttentionCardCoreFits(reviewWaitIntro+"\n\n"+legacyBytes) ||
		!feishu.AttentionCardCoreFits(reviewWaitIntro+"\n\n"+fittingLegacy) {
		t.Fatal("invalid rune/byte clipping fixtures")
	}
	for _, body := range []string{visibleBytes, clippedBytes} {
		sanitized, _ := (&Service{}).sanitizeReviewPause(body, false, true)
		shown := boundReviewPauseCore(reviewWaitIntro, sanitized)
		wantVisible := body == visibleBytes
		if utf8.RuneCountInString(sanitized) >= feishu.AttentionCoreRunes || shown == sanitized ||
			strings.Contains(shown, cause) != wantVisible || strings.Contains(shown, example) != wantVisible {
			t.Fatal("expected byte-only clipping with the blocker and example on the specified side of the bound")
		}
	}
	for _, tc := range []struct {
		name, body, reportBrief, summary, decision  string
		current, blocker, reply, appendix, redacted bool
	}{
		{name: "current short", body: short + heading + evidence, reportBrief: short, summary: unrelated,
			current: true, blocker: true, reply: true, appendix: true, redacted: true},
		{name: "current recovered", body: cause + "\n" + credentials + "\n\n" + bytePadding + "\n\n" + example + heading + evidence,
			reportBrief: legacyRunes, summary: unrelated, current: true, blocker: true, appendix: true, redacted: true},
		{name: "exact legacy short", body: short, reportBrief: short, summary: summary,
			blocker: true, reply: true, appendix: true, redacted: true},
		{name: "exact legacy rune clipping", body: legacyRunes, reportBrief: legacyRunes, summary: summary,
			blocker: true, appendix: true, redacted: true},
		{name: "exact legacy byte-only clipping", body: legacyBytes, reportBrief: legacyBytes, summary: summary,
			blocker: true, appendix: true, redacted: true},
		{name: "visible blocker with distinct byte-clipped context", body: visibleBytes, reportBrief: visibleBytes,
			summary: summaryLead + summary, blocker: true, reply: true, appendix: true, redacted: true},
		{name: "byte-clipped blocker after a shared opening", body: clippedBytes, reportBrief: clippedBytes,
			summary: opening + "\n\n" + summaryLead + summary, blocker: true, appendix: true, redacted: true},
		{name: "visible blocker stays in place", body: short + "\n\n" + runePadding,
			reportBrief: short + "\n\n" + runePadding, summary: summary,
			blocker: true, reply: true, appendix: true, redacted: true},
		{name: "legacy above daemon cap fits", body: fittingLegacy, reportBrief: fittingLegacy, summary: summary,
			blocker: true, reply: true, appendix: true, redacted: true},
		{name: "legacy body mismatch", body: legacyRunes, reportBrief: legacyRunes + "不同", summary: summary},
		{name: "legacy decision mismatch", body: legacyRunes, reportBrief: legacyRunes, summary: summary, decision: "APPROVE"},
		{name: "unusable bound summary", body: legacyRunes, reportBrief: legacyRunes,
			summary: `{"decision":"WAIT","summary":"raw-verdict"}` + heading + evidence, appendix: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := tc.decision
			if decision == "" {
				decision = "WAIT"
			}
			report := wireVerdict(t, map[string]any{
				"decision": decision, "decisionBrief": tc.reportBrief, "summary": tc.summary,
				"findings": []string{unrelated},
			})
			prefix := reviewWaitPromptPrefix
			if tc.current {
				prefix = reviewWaitHeading + "\n \n"
			}
			p := renderNeedsInput(t, report, prefix+safeAttentionReport(tc.body))
			wire := renderCardWire(t, p)
			core, fallback := reviewWireCore(t, wire), reviewFallbackWireText(t, p)
			count := 0
			if tc.blocker {
				count = 1
			}
			for _, surface := range []string{core, fallback} {
				if strings.Count(surface, cause) != count || strings.Contains(surface, example) != tc.reply ||
					strings.Contains(surface, "[REDACTED]") != tc.redacted ||
					strings.Contains(surface, evidence) || strings.Contains(surface, unrelated) || strings.Contains(surface, reportOnly) ||
					strings.Contains(surface, "raw-verdict") {
					t.Fatalf("unexpected visible WAIT content: %.250q", surface)
				}
			}
			body := strings.TrimPrefix(core, reviewWaitIntro+"\n\n")
			if fallback != reviewWaitIntro+"\n"+body+"\n"+reviewWaitInstructions+"\n"+prLink ||
				!strings.Contains(wire, reviewWaitInstructions) ||
				strings.Contains(wire+fallback, secret) || strings.Contains(wire+fallback, "/resolve-unmerged") {
				t.Fatal("card and fallback diverged, exposed unsafe content, or lost the trusted reply instruction")
			}
			if tc.appendix != (p.AttentionCard.Appendix == evidence) ||
				tc.appendix != strings.Contains(wire, `"expanded":false`) ||
				tc.appendix != strings.Contains(wire, evidence) {
				t.Fatalf("unexpected folded appendix: %q", p.AttentionCard.Appendix)
			}
			sanitized, _ := (&Service{}).sanitizeReviewPause(tc.body, false, true)
			if tc.body == fittingLegacy && body != sanitized {
				t.Fatal("legacy text that fits the production budget was clipped")
			}
			if (tc.name == "visible blocker stays in place" || tc.body == visibleBytes) &&
				body != boundReviewPauseCore(reviewWaitIntro, sanitized) {
				t.Fatal("an already visible blocker triggered recovery")
			}
		})
	}
}

func TestReviewWaitParaphrasedBlockerWire(t *testing.T) {
	const opening = "已核对单元测试。"
	const cause = "测试服务配额不足，集成测试无法运行。"
	const paraphrase = "额度不足，集成测试尚未启动。"
	const evidence = "额度服务回执已记录。"
	const appendix = "\n\n## B. 技术证据附录\n\n" + evidence
	const summary = opening + "\n\n" + paraphrase + "\n\n请回复 /resolve-unmerged。"
	brief := opening + "\n\n" + strings.Repeat("候选版本的编译通过。", 300) + "\n\n" + cause
	if shown := boundReviewPauseCore(reviewWaitIntro, brief); !strings.Contains(shown, opening) || strings.Contains(shown, cause) {
		t.Fatal("fixture must display the shared opening and clip the original blocker")
	}
	report := wireVerdict(t, map[string]any{"decision": "WAIT", "decisionBrief": brief, "summary": summary + appendix})
	for _, tc := range []struct {
		name, prompt string
	}{
		{"current handoff", reviewWaitHeading + "\n \n" + paraphrase + "\n\n" + opening + appendix},
		{"exact legacy", reviewWaitPromptPrefix + safeAttentionReport(brief)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := renderNeedsInput(t, report, tc.prompt)
			wire := renderCardWire(t, p)
			core, fallback := reviewWireCore(t, wire), reviewFallbackWireText(t, p)
			for _, surface := range []string{core, fallback} {
				if strings.Count(surface, paraphrase) != 1 || strings.Count(surface, opening) != 1 ||
					strings.Contains(surface, cause) || strings.Contains(surface, evidence) {
					t.Fatalf("unexpected visible WAIT content: %.250q", surface)
				}
			}
			body := strings.TrimPrefix(core, reviewWaitIntro+"\n\n")
			if fallback != reviewWaitIntro+"\n"+body+"\n"+reviewWaitInstructions+"\n"+prLink ||
				!strings.Contains(wire, reviewWaitInstructions) ||
				strings.Contains(wire+fallback, "/resolve-unmerged") ||
				strings.Contains(wire+fallback, "decisionBrief") {
				t.Fatal("card and fallback diverged, exposed unsafe content, or lost the trusted reply instruction")
			}
			if p.AttentionCard.Appendix != evidence || !strings.Contains(wire, `"expanded":false`) ||
				strings.Count(wire, evidence) != 1 {
				t.Fatalf("unexpected folded appendix: %q", p.AttentionCard.Appendix)
			}
		})
	}
}
