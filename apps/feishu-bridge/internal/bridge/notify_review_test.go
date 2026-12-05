package bridge

// Behavioral tests for the two-layer review report composition (issue #239
// review F3): approval and matched review needs_input cards compose the
// decision core and the B evidence appendix independently per verdict field,
// the daemon-generated needs_input prompt is matched exactly (literal runner
// prefix + safeAttentionReport of the raw selected field) before any visual
// newline normalization, and every mismatched, wrong-verdict, arbitrary or
// design-trip prompt plus every legacy/malformed report keeps the ordinary
// prompt behavior. Delivery itself is covered by the stream tests; these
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
		wantCore := "任务想跟你确认几个问题：\n\n" + reviewRoundLimitPromptPrefix + brief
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
		wantCore := "任务想跟你确认几个问题：\n\n" + reviewWaitPromptPrefix + "外部服务不可用。"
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
		wantCore := "任务想跟你确认几个问题：\n\n" + reviewWaitPromptPrefix + "等待人工授权。"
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
		wantCore := "任务想跟你确认几个问题：\n\n" + reviewWaitPromptPrefix + brief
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
		wantCore := "任务想跟你确认几个问题：\n\n审查遇到需要人工处理的阻断。处理后回复即可重新审查。\n\n- 等待配额恢复"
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
// keep the ordinary prompt split.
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
			splitCore, wantAppendix := splitAttentionAppendix(tc.prompt)
			wantCore := "任务想跟你确认几个问题：\n\n" + splitCore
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
	if !strings.Contains(card.Core, "达到配置的审查轮次上限") || !strings.Contains(card.Core, "围栏简报。") ||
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
		if card == nil || card.Core != "任务想跟你确认几个问题：\n\n达到配置的审查轮次上限。请确认如何处理以下审查发现。" ||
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
		wantCore := "任务想跟你确认几个问题：\n\n" + reviewWaitPromptPrefix + "## A. 决策简报\n\n需要人工授权。"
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
		wantCore := "任务想跟你确认几个问题：\n\n" + reviewRoundLimitPromptPrefix +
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
		wantCore := "任务想跟你确认几个问题：\n\n" + reviewRoundLimitPromptPrefix +
			"需要回滚开关。\n\n- 合并前修复通知"
		if p.AttentionCard.Core != wantCore || p.AttentionCard.Appendix != "证据" ||
			!strings.Contains(p.Text, "合并前修复通知") || strings.Contains(p.Text, "证据") ||
			!strings.Contains(p.Text, "请在此话题回复。") || !strings.HasSuffix(p.Text, "\n"+prLink) {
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
		coreSection := strings.TrimPrefix(card.Core, "任务想跟你确认几个问题：\n\n")
		if n := utf8.RuneCountInString(coreSection); n != feishu.AttentionCoreRunes ||
			!strings.HasSuffix(coreSection, "…") {
			t.Fatalf("core = %d runes; want the bounded ellipsis", n)
		}
		if card.Appendix != "附录证据" || !strings.Contains(p.Text, "请在此话题回复。") ||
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

// TestReviewRoundLimitBlockingFindings locks the matched round-limit
// enrichment: legacy strings, shaped objects and structuredFindings collapse
// to one priority-ranked findings block (blocking/CRITICAL, then
// unclassified, then explicitly nonblocking) that reaches both the card and
// the fallback, with daemon-style shaped parts, exact trimmed dedup against
// the retained core, reserved budgets when a long summary or brief would
// push the findings out, and the appendix, reply instructions, link and
// serialized card bounds preserved.
func TestReviewRoundLimitBlockingFindings(t *testing.T) {
	const contextLine = "达到配置的审查轮次上限。请确认如何处理以下审查发现。"
	t.Run("legacy findings stand alone", func(t *testing.T) {
		const summary = "## B. 技术证据附录\n\n离线复现证据。"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "summary": summary,
			"findings": []any{"修复审批通知降级", "补齐回执测试"},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		wantCore := "任务想跟你确认几个问题：\n\n" + contextLine + "\n\n- 修复审批通知降级\n- 补齐回执测试"
		card := p.AttentionCard
		if card == nil || card.Core != wantCore || card.Appendix != "离线复现证据。" ||
			!strings.Contains(p.Text, "修复审批通知降级") || strings.Contains(p.Text, "离线复现证据。") ||
			!strings.Contains(p.Text, "请在此话题回复。") || !strings.HasSuffix(p.Text, "\n"+prLink) {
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
		wantCore := "任务想跟你确认几个问题：\n\n" + contextLine +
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
		wantCore := "任务想跟你确认几个问题：\n\n" + contextLine + "\n\n" + brief + "\n\n- 重复\t发现\n- 还需确认 A B 标识。"
		if card == nil || card.Core != wantCore || strings.Count(card.Core, "重复") != 1 ||
			strings.Count(card.Core, "去重") != 1 || card.Appendix != "证据。" ||
			strings.Count(p.Text, "重复") != 1 || !strings.Contains(p.Text, "还需确认 A B 标识。") {
			t.Fatalf("core=%q appendix=%q", card.Core, card.Appendix)
		}
	})
	t.Run("wire keeps blockers under an escape-heavy summary", func(t *testing.T) {
		summary := "## A. 决策简报\n\n" + strings.Repeat("&", 1900) + "摘要尾部阻断" +
			"\n\n## B. 技术证据附录\n\n附录证据"
		brief := "简报开头。" + strings.Repeat("简", 800) + "简报尾部重复发现"
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "decisionBrief": brief, "summary": summary,
			"structuredFindings": []any{
				map[string]any{"blocking": true, "summary": "缺失阻断"},
				map[string]any{"blocking": true, "summary": "摘要尾部阻断"},
				map[string]any{"blocking": true, "summary": "简报尾部重复发现"},
			},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		card := p.AttentionCard
		coreSection := strings.TrimPrefix(card.Core, "任务想跟你确认几个问题：\n\n")
		if card == nil || !strings.HasPrefix(coreSection, contextLine) ||
			utf8.RuneCountInString(coreSection) > reviewOverflowCoreRunes ||
			!strings.Contains(card.Core, "简报开头。") || card.Appendix != "附录证据" {
			t.Fatalf("runes=%d hasContext=%v hasLead=%v appendix=%q head=%q tail=%q",
				utf8.RuneCountInString(coreSection), strings.HasPrefix(coreSection, contextLine),
				strings.Contains(card.Core, "简报开头。"), card.Appendix,
				card.Core[:60], card.Core[len(card.Core)-60:])
		}
		for _, finding := range []string{"缺失阻断", "摘要尾部阻断", "简报尾部重复发现"} {
			if !strings.Contains(card.Core, "- "+finding) || !strings.Contains(p.Text, finding) ||
				strings.Index(card.Core, "- "+finding) > strings.Index(card.Core, "&&&&&") {
				t.Fatalf("finding %q lost or placed after the escape-heavy prose", finding)
			}
		}
		if !strings.Contains(p.Text, "请在此话题回复。") || !strings.HasSuffix(p.Text, "\n"+prLink) ||
			utf8.RuneCountInString(p.Text) > maxFeishuText {
			t.Fatalf("fallback lost the footer: text=%q", p.Text)
		}
		wire := renderCardWire(t, p)
		for _, marker := range []string{"缺失阻断", "摘要尾部阻断", "简报尾部重复发现", "请在此话题回复。", prLink} {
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
		for _, marker := range []string{finding, "请在此话题回复。", prLink} {
			if !strings.Contains(wire, marker) {
				t.Fatalf("serialized card lost %q", marker)
			}
		}
		if strings.Contains(wire, "简报尾部标记") {
			t.Fatalf("the wire bound must shorten the prose tail, not the findings: wire tail=%q", wire[len(wire)-300:])
		}
	})
	t.Run("overlong findings keep highest-priority prefixes", func(t *testing.T) {
		const summary = "请确认修复范围。"
		long := strings.Repeat("&", reviewFindingRunes+100)
		report := wireVerdict(t, map[string]any{
			"decision": "CHANGES_REQUIRED", "summary": summary,
			"findings": []any{"次要观察", map[string]any{"summary": "甲" + long, "blocking": true}},
			"structuredFindings": []any{
				map[string]any{"summary": "乙" + long, "blocking": true},
				map[string]any{"summary": "丙" + long, "blocking": true},
			},
		})
		p := renderNeedsInput(t, report, reviewRoundLimitPromptPrefix+summary)
		wire := renderCardWire(t, p)
		for _, surface := range []string{wire, p.Text} {
			if !strings.Contains(surface, "- 甲") || !strings.Contains(surface, "- 乙") ||
				!strings.Contains(surface, "- 丙") || !strings.Contains(surface, "…") ||
				!strings.Contains(surface, summary) || strings.Contains(surface, "次要观察") {
				t.Fatal("truncation displaced blocking findings or review context")
			}
		}
	})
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
			for _, marker := range []string{"不应出现", "也不应出现", "上一轮的普通文本"} {
				if strings.Contains(p.Text, marker) {
					t.Fatalf("report content %q leaked into the fallback: %q", marker, p.Text)
				}
			}
		})
	}
}
