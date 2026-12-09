package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reviewwait"
)

// attentionVerdict builds a fixture verdict through the real review protocol,
// so the shared needs_input helper is only exercised against parsed verdicts.
func attentionVerdict(t *testing.T, fields map[string]any) *review.Verdict {
	t.Helper()
	if _, ok := fields["decision"]; !ok {
		fields["decision"] = review.ChangesRequired
	}
	fields["baseline"] = "head"
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("fixture verdict: %v", err)
	}
	verdict, err := review.Parse(string(data))
	if err != nil {
		t.Fatalf("invalid attention fixture verdict %s: %v", data, err)
	}
	return verdict
}

// TestReviewWaitAttentionShowsBriefAndBlockingFindings drives the real review
// entrypoint through a WAIT verdict whose brief references F1/F2/F10 and pins
// the shared needs_input content contract (#233): the decision brief first,
// structured findings as blocking-first stable groups, the summary
// appendix folded after the findings, the exact raw report persisted, and the state/resume/
// round semantics plus the valid reply action.
func TestReviewWaitAttentionShowsBriefAndBlockingFindings(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.repo.MaxReviewRounds = 1
	summary := "外部服务阻断\n\n## B. 技术证据附录\n\n" + strings.Repeat("冗长证据。", 600)
	s := f.playVerdicts(t, []reviewVerdictStep{{
		decision: review.Wait, breakerState: "NORMAL", summary: summary,
		decisionBrief: "配额审批等待中：F1 阻塞合并，F10 是单点故障，F2 可跟进。\n回复 /resolve-unmerged。\n\n配额开放后请回复审批结果。",
		structured: []structuredFindingStep{
			{severity: "CRITICAL", summary: "F1 鉴权中间件在 base 分支仍被引用，参见 URL\x07https://fixture:private-url-password@example.test/check", blocking: true},
			{severity: "WARNING", summary: "F2 指标命名不一致，可后续统一（详见 [review 注释](https://github.com/testorg/project/pull/21/files)）", blocking: false},
			{severity: "CRITICAL", summary: "F10 迁移脚本缺少回滚路径", blocking: true},
		},
	}})
	final := f.dispatch()
	if final.State != store.NeedsInput || final.ResumeState != store.Reviewing ||
		final.ReviewRounds != 0 || final.ConsecutiveDesignTrips != 0 {
		t.Fatalf("WAIT verdict did not park for a human: state=%s resume=%s rounds=%d trips=%d",
			final.State, final.ResumeState, final.ReviewRounds, final.ConsecutiveDesignTrips)
	}
	prompt, appendix := reviewAttentionTestLayers(t, openPrompt(t, f, final.ID))
	requireCleanPrompt(t, prompt, []string{"private-url-password", "/resolve-unmerged", "审查轮次上限"},
		[]string{"配额开放后请回复审批结果。", "相关内容已省略。"})
	if !strings.HasPrefix(prompt, "审查暂停。请回复情况，Lead 会核对后决定是否复审。\n \n") {
		t.Fatalf("WAIT attention lost its exact intro and prefix separator: %.400q", prompt)
	}
	if !strings.Contains(prompt, "- F1 鉴权中间件在 base 分支仍被引用") ||
		!strings.Contains(prompt, "- F10 迁移脚本缺少回滚路径") ||
		!strings.Contains(prompt, "- F2 指标命名不一致") {
		t.Fatalf("WAIT attention lost the finding bodies: %.800q", prompt)
	}
	// Safe Markdown links survive the shared redaction untouched.
	if !strings.Contains(prompt, "https://github.com/testorg/project/pull/21/files") {
		t.Fatalf("WAIT attention stripped a safe Markdown link: %.800q", prompt)
	}
	// The bounded prompt fits Feishu's 2600-rune main block.
	if runes := len([]rune(prompt)); runes > 2600 {
		t.Fatalf("WAIT attention prompt exceeded Feishu's main block: %d runes", runes)
	}
	// The brief leads and blocking findings group ahead of the non-blocking
	// one, with stable order inside each group (F1 before F10, both before F2).
	briefAt := strings.Index(prompt, "配额审批等待中")
	f1At, f10At, f2At := strings.Index(prompt, "F1 鉴权"),
		strings.Index(prompt, "F10 迁移"), strings.Index(prompt, "F2 指标")
	if briefAt < 0 || f1At < 0 || f10At < 0 || f2At < 0 ||
		!(briefAt < f1At && f1At < f10At && f10At < f2At) {
		t.Fatalf("attention order wrong (brief first, blockers first): brief=%d f1=%d f10=%d f2=%d\n%s",
			briefAt, f1At, f10At, f2At, prompt)
	}
	// Filtering removed an unavailable action. Keep the distinct summary
	// with the visible decision, while its evidence stays in the appendix.
	requireCleanPrompt(t, prompt, []string{"冗长证据。"}, []string{"外部服务阻断"})
	requireCleanPrompt(t, appendix, []string{"外部服务阻断", "F10 迁移", "private-url-password"}, []string{"冗长证据。"})
	// The persisted report stays the exact raw verdict JSON, appendix included.
	if final.ReviewReport != s.lastRaw || !strings.Contains(final.ReviewReport, "技术证据附录") ||
		!strings.Contains(final.ReviewReport, "/resolve-unmerged") {
		t.Fatalf("raw ReviewReport was altered: %.400q", final.ReviewReport)
	}
	// The valid action for this state is a reply: it resolves the attention
	// and re-enters review on the same frozen candidate.
	f.hitl("reply", "quota approved")
	s.setSteps([]reviewVerdictStep{
		{decision: review.Approve, breakerState: "NORMAL", summary: "approved"},
	})
	final = f.dispatch()
	if final.State != store.Merged || final.ReviewRounds != 1 {
		t.Fatalf("reply did not resume review to merge: state=%s rounds=%d",
			final.State, final.ReviewRounds)
	}
	if _, err := f.db.OpenAttention(f.ctx, final.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("merged task kept an open attention: %v", err)
	}
}

func TestReviewWaitAttentionBadBrief(t *testing.T) {
	const (
		nested  = `{"decision":"WAIT","baseline":"private-head","summary":"nested verdict text"}`
		blocker = "尚无法判断代码是否有缺陷。候选版本和基准版本均有 3 项测试等待配额。"
		secret  = "fixture-review-secret-123456"
		quote   = "这是维护者私下提供的完整答复"
	)
	for _, tc := range []struct {
		name, brief, reason string
		wanted, banned      []string
	}{
		{name: "empty", reason: "审查未提供供人工处理的简报"},
		{name: "whitespace", brief: " \t\r\n\x07 ", reason: "审查未提供供人工处理的简报"},
		{name: "malformed", brief: `{"summary": "broken JSON`, reason: "审查简报格式有误", banned: []string{"broken JSON"}},
		{name: "nested verdict", brief: "错误地贴出了裁决 " + nested, reason: "审查简报格式有误", banned: []string{"错误地贴出了裁决", "private-head", "nested verdict text"}},
		{name: "string-encoded verdict", brief: fmt.Sprintf("%q", nested), reason: "审查简报格式有误", banned: []string{"private-head", "nested verdict text"}},
		{name: "oversized", brief: blocker + strings.Repeat("长", reviewBriefLimit) + "尾部内容",
			reason: "审查简报超出显示长度", wanted: []string{blocker, "…"}, banned: []string{"尾部内容"}},
		{name: "private", brief: "人工回复为：" + quote,
			reason: "审查简报引用了私下提供的内容", banned: []string{quote, "人工回复为"}},
		{name: "credential", brief: blocker + "\napi_token: " + secret,
			reason: "审查简报中的敏感信息已隐藏", wanted: []string{blocker, "api_token: [REDACTED]"}, banned: []string{secret}},
		{name: "unavailable command", brief: "回复 /resolve-\x07unmerged 后直接合并。",
			reason: "审查简报包含此阶段无法执行的命令", banned: []string{"/resolve-unmerged", "直接合并"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdict := attentionVerdict(t, map[string]any{
				"decision": review.Wait, "decisionBrief": tc.brief,
				"summary":  "审查环境仍缺少配额。\n\n## B. 技术证据附录\n\n两次配额申请已记录。",
				"findings": []string{"F1 配额不足，集成测试尚未运行。"},
			})
			prompt, evidence := reviewAttentionTestLayers(t, reviewAttentionContent(verdict, &store.Task{ReplyText: quote}))
			requireCleanPrompt(t, prompt, append(tc.banned, "两次配额申请"), append(tc.wanted, tc.reason,
				"请在原讨论中回复处理结果", "F1 配额不足，集成测试尚未运行。"))
			requireCleanPrompt(t, evidence, tc.banned, []string{"两次配额申请已记录。"})
			if len([]rune(prompt)) > 2600 {
				t.Fatal("WAIT guidance displaced the bounded main block")
			}
		})
	}
}

func TestReviewWaitAttentionPreservesKnownBlocker(t *testing.T) {
	const cause = "配额不足，3 项集成测试无法运行。"
	const evidence = "额度服务回执已记录。"
	const appendix = "## B. 技术证据附录\n\n" + evidence
	const command = "请回复 /resolve-unmerged。"
	const credential = "fixture-review-secret-123456"
	const independent = "候选版本已冻结。"
	for _, tc := range []struct {
		name, brief, summary, reason string
		wanted                       []string
	}{
		{"array brief", `["格式无效"]`, cause + "\n\n" + appendix, "审查简报格式有误", nil},
		{"same-line command", cause + command, appendix, "审查简报包含此阶段无法执行的命令", nil},
		{"command-only brief", command, cause + "\n\n" + appendix, "审查简报包含此阶段无法执行的命令", nil},
		{"command in fallback summary", "", cause + command + "\n" + independent + "\n\n" + appendix,
			"审查未提供供人工处理的简报", []string{cause + "\n" + independent}},
		{"credential and command", cause + " api_token: " + credential + " 已过期。" + command + "\n" + independent,
			appendix, "审查简报包含此阶段无法执行的命令", []string{"api_token: [REDACTED] 已过期。\n" + independent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			s := f.playVerdicts(t, []reviewVerdictStep{{
				decision: review.Wait, breakerState: "NORMAL", decisionBrief: tc.brief, summary: tc.summary,
			}})
			final := f.dispatch()
			if final.State != store.NeedsInput || final.ResumeState != store.Reviewing || final.ReviewRounds != 0 || final.ReviewReport != s.lastRaw {
				t.Fatalf("WAIT changed state, rounds, or report: state=%s resume=%s rounds=%d report preserved=%t",
					final.State, final.ResumeState, final.ReviewRounds, final.ReviewReport == s.lastRaw)
			}
			prompt := openPrompt(t, f, final.ID)
			content, hasHeading := strings.CutPrefix(prompt, reviewwait.LeadReplyHeading+"\n \n")
			if !hasHeading || !strings.HasPrefix(content, cause) {
				t.Fatalf("WAIT prompt lost its heading, separator, or blocker: %q", prompt)
			}
			banned := []string{"格式无效", "请回复", "/resolve-unmerged", credential}
			requireCleanPrompt(t, content, banned, append(tc.wanted, tc.reason, reviewWaitReplyGuide))
			core, gotEvidence := reviewAttentionTestLayers(t, prompt)
			if strings.Contains(core, evidence) || gotEvidence != evidence {
				t.Fatalf("WAIT prompt misplaced the appendix: %q", prompt)
			}
		})
	}
}

func TestReviewWaitAttentionPreservesBlockerAfterFilteringCommand(t *testing.T) {
	const opening = "未发现代码缺陷。"
	const cause = "配额不足，3 项集成测试无法运行"
	const command = "请回复 /resolve-unmerged。"
	const evidence = "额度服务回执已记录。"
	const appendix = "\n\n## B. 技术证据附录\n\n" + evidence
	for _, tc := range []struct {
		name, brief, summary, blocker string
	}{
		{"fullwidth semicolon", opening + cause + "；" + command, cause + "。", cause + "。"},
		{"ASCII semicolon", opening + cause + "; " + command, "", cause + "."},
		{"filtered summary fallback", opening + cause + "，" + command,
			opening + cause + "。请回复 /merge；随后的指令。", cause + "。"},
		{"command-only clause with trailing punctuation", opening + "\n" + command + "；随后的指令。",
			cause + "。", cause + "。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			s := f.playVerdicts(t, []reviewVerdictStep{{
				decision: review.Wait, breakerState: "NORMAL", decisionBrief: tc.brief, summary: tc.summary + appendix,
			}})
			final := f.dispatch()
			if final.State != store.NeedsInput || final.ResumeState != store.Reviewing || final.ReviewReport != s.lastRaw {
				t.Fatalf("WAIT changed state or report: state=%s resume=%s report preserved=%t",
					final.State, final.ResumeState, final.ReviewReport == s.lastRaw)
			}
			prompt := openPrompt(t, f, final.ID)
			content, hasHeading := strings.CutPrefix(prompt, reviewwait.LeadReplyHeading+"\n \n")
			if !hasHeading {
				t.Fatalf("WAIT prompt lost its Lead reply heading: %q", prompt)
			}
			core, gotEvidence := reviewAttentionTestLayers(t, prompt)
			requireCleanPrompt(t, core, []string{evidence}, []string{opening, tc.blocker, reviewWaitReplyGuide})
			requireCleanPrompt(t, content, []string{"请回复", "/resolve-unmerged", "/merge", "随后的指令"}, nil)
			if strings.Count(prompt, cause) != 1 || strings.Count(prompt, opening) != 1 || gotEvidence != evidence {
				t.Fatalf("WAIT prompt repeated prose or changed the appendix: %q", prompt)
			}
		})
	}
}

func TestMalformedReviewProseJSONArray(t *testing.T) {
	for _, input := range []string{
		`["格式无效"]`, `[12, -5]`, `[true, false, null]`, `[false`, `[null,`, `[]`,
		`[ [`, `[{"message":`, `["truncated`, `"[\"truncated`,
		fmt.Sprintf("%q", `["格式无效"]`), "```text\n[1, 2]\n```", "~~~json\n[\n~~~",
	} {
		if !malformedReviewProse(input) {
			t.Errorf("accepted array-shaped JSON as prose: %q", input)
		}
	}
	for _, input := range []string{
		"- 配额不足\n- 集成测试等待中", "1. 配额不足", "[待核实] 配额不足。",
		"[3 项测试](https://example.test/checks)", `["集成测试"](/checks)`,
	} {
		if malformedReviewProse(input) {
			t.Errorf("rejected Markdown prose: %q", input)
		}
	}
}

func TestReviewWaitAttentionFallbackProse(t *testing.T) {
	const (
		heading = "\n\n## B. 技术证据附录\n\n"
		summary = "环境配额不足，仍有 3 项集成测试等待执行。"
		finding = "F1 需要维护者补充访问权限。"
		log     = `{"event":"quota check","pending":3}`
	)
	t.Run("safe summary and findings", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"decision": review.Wait, "decisionBrief": `{"decision":` + heading + "离线验证已完成。",
			"summary":  summary + heading + log,
			"findings": []string{finding},
		})
		core, evidence := reviewAttentionTestLayers(t, reviewAttentionContent(verdict, &store.Task{}))
		requireCleanPrompt(t, core, []string{`"decision"`, log, "离线验证已完成。"},
			[]string{summary + "\n\n- " + finding, "审查简报格式有误"})
		requireCleanPrompt(t, evidence, []string{summary}, []string{log, "离线验证已完成。"})
	})

	t.Run("malformed summary and findings", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"decision": review.Wait,
			"summary":  "```json\n" + `{"summary":"truncated summary` + "\n```" + heading + log,
			"findings": []string{fmt.Sprintf("%q", `{"decision":"WAIT","summary":"nested verdict"}`), finding},
			"structuredFindings": []map[string]any{
				{"severity": "CRITICAL", "blocking": true, "summary": `F2 {"decision": "truncated finding`},
			},
		})
		core, evidence := reviewAttentionTestLayers(t, reviewAttentionContent(verdict, &store.Task{}))
		requireCleanPrompt(t, core, []string{"truncated summary", "nested verdict", "truncated finding", log},
			[]string{"- " + finding, "请在原讨论中回复处理结果"})
		requireCleanPrompt(t, evidence, []string{"truncated summary", "nested verdict", "truncated finding"}, []string{log})
	})
}

func TestReviewAttentionSuppressesIncompatibleCommandsInBothPauses(t *testing.T) {
	for _, decision := range []string{review.Wait, review.ChangesRequired} {
		t.Run(decision, func(t *testing.T) {
			verdict := attentionVerdict(t, map[string]any{
				"decision": decision, "decisionBrief": "请回复 `/approve`。",
				"summary":  "配额审批尚未完成。\n\n## B. 技术证据附录\n\n请使用 /retry-merge 或 /cancel。",
				"findings": []string{"请执行 /resume。", "请发送 /steer 修改意见。"},
				"structuredFindings": []map[string]any{
					{"severity": "CRITICAL", "summary": "请执行 /merge。", "blocking": true},
				},
			})
			requireCleanPrompt(t, reviewAttentionContent(verdict, &store.Task{}),
				[]string{"/approve", "/retry-merge", "/resume", "/merge", "/steer", "/cancel"}, []string{"配额审批尚未完成。"})
		})
	}
}

// TestReviewRoundLimitAttentionBoundsBriefKeepsFindings covers the
// max_review_rounds needs_input outlet (#233): a long decision brief and an
// earlier long finding are truncated at their own bounds while F10, a later
// blocking finding, still renders complete; the summary appendix follows
// the core; and the valid reply action resumes the Lead with rounds and
// the raw report preserved.
func TestReviewRoundLimitAttentionBoundsBriefKeepsFindings(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.repo.MaxReviewRounds = 1
	credential := strings.Repeat("live-cred-abc123", 4)
	s := f.playVerdicts(t, []reviewVerdictStep{{
		decision: review.ChangesRequired, breakerState: "NORMAL",
		summary: "超出轮次限制\n\n## B. 技术证据附录\n\n" + strings.Repeat("附录。", 400),
		// The credential crosses the cutoff. Redacting it first leaves room
		// for the follow-up text immediately after it.
		decisionBrief: strings.Repeat("简报", 380) + " api_token: " + credential + " 已轮换。" +
			strings.Repeat("后", 100) + "尾部哨兵",
		structured: []structuredFindingStep{
			{severity: "CRITICAL", summary: strings.Repeat("长", reviewFindingLimit) + "超限哨兵", blocking: true},
			{severity: "WARNING", summary: "F9 文档笔误", blocking: false},
			{severity: "CRITICAL", summary: "F10 迁移脚本缺少回滚路径（位置 apps/db/migrate.sql:42；最小关闭：补齐 down 迁移并通过回滚演练）", blocking: true},
		},
	}})
	final := f.dispatch()
	if final.State != store.NeedsInput || final.ResumeState != store.Running || final.ReviewRounds != 1 {
		t.Fatalf("round limit did not park for a human: state=%s resume=%s rounds=%d",
			final.State, final.ResumeState, final.ReviewRounds)
	}
	prompt, appendix := reviewAttentionTestLayers(t, openPrompt(t, f, final.ID))
	requireCleanPrompt(t, prompt, []string{"/resolve-unmerged"}, nil)
	if !strings.HasPrefix(prompt, "达到配置的审查轮次上限。请确认如何处理以下审查发现。\n \n") {
		t.Fatalf("round-limit attention lost its exact intro and prefix separator: %.400q", prompt)
	}
	// The long brief is redacted first, then bounded: the credential inside
	// the head is redacted while the redacted tail is truncated.
	if !strings.Contains(prompt, strings.Repeat("简报", 300)) ||
		!strings.Contains(prompt, "api_token: [REDACTED] 已轮换。") ||
		strings.Contains(prompt, "live-cred-abc123") || strings.Contains(prompt, "尾部哨兵") {
		t.Fatalf("stored prompt did not redact before truncation: %.200q", prompt)
	}
	// The earlier long finding is bounded on its own; the later blocking F10
	// still renders complete with its location and minimum closure, ahead of
	// the non-blocking F9 (stable groups).
	if strings.Contains(prompt, "超限哨兵") ||
		!strings.Contains(prompt, "- F10 迁移脚本缺少回滚路径（位置 apps/db/migrate.sql:42；最小关闭：补齐 down 迁移并通过回滚演练）") {
		t.Fatalf("a long earlier finding displaced the blocking F10 detail: %.800q", prompt)
	}
	headAt := strings.Index(prompt, strings.Repeat("简报", 300))
	f10At, f9At := strings.Index(prompt, "- F10 迁移脚本"), strings.Index(prompt, "F9 文档笔误")
	if headAt < 0 || f10At < 0 || f9At < 0 || !(headAt < f10At && f10At < f9At) {
		t.Fatalf("attention not brief-first with blockers ahead of follow-ups: head=%d f10=%d f9=%d\n%s",
			headAt, f10At, f9At, prompt)
	}
	requireCleanPrompt(t, prompt, []string{"超出轮次限制", "附录。"}, nil)
	requireCleanPrompt(t, appendix, []string{"超出轮次限制", "F10 迁移", "live-cred-abc123"}, []string{"附录。"})
	// The bounded prompt fits Feishu's 2600-rune main block.
	if runes := len([]rune(prompt)); runes > 2600 {
		t.Fatalf("round-limit attention prompt exceeded Feishu's main block: %d runes", runes)
	}
	// The raw report keeps the unredacted brief, appendix and finding.
	if final.ReviewReport != s.lastRaw || !strings.Contains(final.ReviewReport, "尾部哨兵") ||
		!strings.Contains(final.ReviewReport, credential) ||
		!strings.Contains(final.ReviewReport, "超限哨兵") || !strings.Contains(final.ReviewReport, "技术证据附录") {
		t.Fatalf("raw ReviewReport was altered: %.400q", final.ReviewReport)
	}
	f.hitl("reply", "close the follow-ups")
	s.setSteps([]reviewVerdictStep{
		{decision: review.Approve, breakerState: "NORMAL", summary: "approved"},
	})
	final = f.dispatch()
	if final.State != store.Merged || final.ReviewRounds != 2 || final.ConsecutiveDesignTrips != 0 {
		t.Fatalf("reply did not resume the lead to merge: state=%s rounds=%d trips=%d",
			final.State, final.ReviewRounds, final.ConsecutiveDesignTrips)
	}
}

// TestReviewAttentionContentFallbacks pins the shared content builder's
// component selection (#233): structured findings win over legacy strings
// only while at least one structured text survives sanitization, the summary
// is suppressed while anything useful exists, and empty or fully private
// verdicts still yield an informative nonempty, control-free body.
func TestReviewAttentionContentFallbacks(t *testing.T) {
	task := &store.Task{}
	t.Run("structured-findings-suppress-legacy-and-summary", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary":  "附录式总结",
			"findings": []string{"旧式发现"},
			"structuredFindings": []map[string]any{
				{"severity": "CRITICAL", "summary": "F1 阻塞正文", "blocking": true},
			},
		})
		content := reviewAttentionContent(verdict, task)
		requireCleanPrompt(t, content, []string{"旧式发现", "附录式总结"}, []string{"- F1 阻塞正文"})
	})
	t.Run("blank-structured-fall-back-to-legacy", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary":  "附录式总结",
			"findings": []string{"旧式发现甲", "旧式发现乙"},
			"structuredFindings": []map[string]any{
				{"severity": "WARNING", "summary": "   "},
				{"severity": "WARNING", "summary": "\x07"},
			},
		})
		content := reviewAttentionContent(verdict, task)
		if content != "- 旧式发现甲\n- 旧式发现乙" {
			t.Fatalf("blank structured findings did not fall back to the legacy list: %q", content)
		}
		requireCleanPrompt(t, content, []string{"附录式总结"}, nil)
	})
	t.Run("legacy-list-after-brief-when-no-structured", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary":       "附录式总结",
			"decisionBrief": "先修 F3",
			"findings":      []string{"旧式发现"},
		})
		content := reviewAttentionContent(verdict, task)
		if content != "先修 F3\n\n- 旧式发现" {
			t.Fatalf("brief-first legacy list broken: %q", content)
		}
		requireCleanPrompt(t, content, []string{"附录式总结"}, nil)
	})
	t.Run("summary-only-keeps-markdown-and-bound", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{"summary": "第一行\n\n- 列表项\x07"})
		if content := reviewAttentionContent(verdict, task); content != "第一行\n\n- 列表项" {
			t.Fatalf("summary-only lost its Markdown structure or control hygiene: %q", content)
		}
		verdict = attentionVerdict(t, map[string]any{
			"summary": strings.Repeat("附", reviewSummaryLimit) + "尾部哨兵"})
		content := reviewAttentionContent(verdict, task)
		requireCleanPrompt(t, content, []string{"尾部哨兵"}, []string{strings.Repeat("附", 100)})
		if runes := len([]rune(content)); runes > reviewSummaryLimit {
			t.Fatalf("summary fallback exceeded its strict bound: %d runes", runes)
		}
	})
	t.Run("all-empty-or-control-falls-back", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary": "\x07 \x07", "decisionBrief": "   ",
			"findings":           []string{"\x07", "\t\t"},
			"structuredFindings": []map[string]any{{"severity": "WARNING", "summary": "\x07"}},
		})
		content := reviewAttentionContent(verdict, task)
		if content != reviewAttentionFallback || strings.TrimSpace(content) == "" {
			t.Fatalf("empty verdict did not produce the informative fallback: %q", content)
		}
		requireCleanPrompt(t, content, nil, []string{"审查结论"})
	})
	t.Run("private-reviewer-input-is-suppressed-whole", func(t *testing.T) {
		private := &store.Task{ReplyText: "please rotate token seal sk-replysecret-987654321012 now",
			Steering: []string{"focus password hunter2-secret first"}}
		verdict := attentionVerdict(t, map[string]any{
			"summary":       "safe summary stays",
			"decisionBrief": "Reviewer notes: please rotate token seal sk-replysecret-987654321012 now applies",
			"findings":      []string{"legacy quoting focus password hunter2-secret first"},
			"structuredFindings": []map[string]any{
				{"severity": "WARNING", "summary": "quoting focus password hunter2-secret first"},
				{"severity": "CRITICAL", "summary": "F5 安全的阻塞发现 api_token: live-cred-abc123", "blocking": true},
			},
		})
		content := reviewAttentionContent(verdict, private)
		// The brief and the finding quoting private text are suppressed whole;
		// the safe blocking finding remains with its credential redacted, so
		// the summary stays suppressed.
		requireCleanPrompt(t, content,
			[]string{"sk-replysecret-987654321012", "hunter2-secret", "token seal", "focus password",
				"Reviewer notes", "safe summary", "live-cred-abc123"},
			[]string{"F5 安全的阻塞发现", "[REDACTED]"})
	})
	t.Run("all-private-falls-back", func(t *testing.T) {
		private := &store.Task{ReplyText: "redesign the cache layer first"}
		verdict := attentionVerdict(t, map[string]any{
			"summary":       "Plan: redesign the cache layer first, then index hot paths",
			"decisionBrief": "redesign the cache layer first",
			"findings":      []string{"redesign the cache layer first"},
			"structuredFindings": []map[string]any{
				{"severity": "CRITICAL", "summary": "redesign the cache layer first", "blocking": true},
			},
		})
		content := reviewAttentionContent(verdict, private)
		if content != reviewAttentionFallback {
			t.Fatalf("fully private verdict leaked components: %q", content)
		}
		requireCleanPrompt(t, content, []string{"redesign the cache layer", "Plan:"}, []string{"审查结论"})
	})
}

// TestReviewAttentionFindingsBudget pins the strict findings budget (#233):
// many blocking entries are capped by the overall 1600-rune budget with a
// truncated omission-marker tail, and a CRITICAL finding without the
// blocking flag still leads the follow-up group.
func TestReviewAttentionFindingsBudget(t *testing.T) {
	task := &store.Task{}
	t.Run("many-blockers-are-capped-overall", func(t *testing.T) {
		structured := make([]map[string]any, 0, 12)
		for i := 1; i <= 12; i++ {
			structured = append(structured, map[string]any{
				"severity": "MAJOR", "blocking": true,
				"summary": fmt.Sprintf("F%d 阻塞项：", i) + strings.Repeat("证", 240)})
		}
		verdict := attentionVerdict(t, map[string]any{
			"summary": "附录式总结", "structuredFindings": structured})
		block := reviewFindingsSection(verdict, task, "")
		if runes := len([]rune(block)); runes > reviewFindingsLimit {
			t.Fatalf("many blockers exceeded the overall budget: %d runes", runes)
		}
		if !strings.HasSuffix(block, "…") {
			t.Fatalf("capped findings block lost its omission marker: %.200q", block)
		}
		// Complete entries come first in stable order; later blockers yield to
		// the budget, and only one truncated tail entry is kept.
		f1At, f6At, f8At := strings.Index(block, "F1 阻塞项"),
			strings.Index(block, "F6 阻塞项"), strings.Index(block, "F8 阻塞项")
		if f1At < 0 || f6At < 0 || !(f1At < f6At) || f8At >= 0 || strings.Count(block, "\n") != 6 {
			t.Fatalf("capped block kept the wrong entries: f1=%d f6=%d f8=%d lines=%d",
				f1At, f6At, f8At, strings.Count(block, "\n"))
		}
	})
	t.Run("minimum-overflow-prefers-cited-blockers-and-reports-omissions", func(t *testing.T) {
		var structured []map[string]any
		var refs []string
		for i := 1; i <= 40; i++ {
			id := fmt.Sprintf("F%d", i)
			refs = append(refs, id)
			structured = append(structured, map[string]any{
				"severity": "WARNING", "blocking": i > 10,
				"summary": id + " 恢复降级路径。" + strings.Repeat("证", 200),
			})
		}
		verdict := attentionVerdict(t, map[string]any{"summary": "须处理阻断项", "structuredFindings": structured})
		block := reviewFindingsSection(verdict, task, strings.Join(refs, " "))
		requireCleanPrompt(t, block, []string{"- F10 "}, []string{"- F11 恢复降级路径。", "- F40 恢复降级路径。", "条引用发现因篇幅省略"})
		if !strings.HasPrefix(block, "- F11 ") || len([]rune(block)) > reviewFindingsLimit {
			t.Fatalf("cited blocker preference or total bound failed: %.200q", block)
		}
	})
	t.Run("critical-without-blocking-flag-leads", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary": "附录式总结",
			"structuredFindings": []map[string]any{
				{"severity": "WARNING", "summary": "F7 follow-up 文字"},
				{"severity": "critical", "summary": "F3 critical 无阻塞标志"},
				{"severity": "WARNING", "summary": "F9 follow-up 二"},
			},
		})
		block := reviewFindingsSection(verdict, task, "")
		cAt, f7At, f9At := strings.Index(block, "F3 critical"),
			strings.Index(block, "F7 follow-up"), strings.Index(block, "F9 follow-up")
		if cAt < 0 || f7At < 0 || f9At < 0 || !(cAt < f7At && f7At < f9At) {
			t.Fatalf("CRITICAL without blocking flag did not lead stably: c=%d f7=%d f9=%d\n%s",
				cAt, f7At, f9At, block)
		}
		requireCleanPrompt(t, block, []string{"附录式总结"}, nil)
	})
}

// attentionLongFinding builds one realistic long finding summary whose full
// line only fits the overall findings budget when the budget has room left.
func attentionLongFinding(label string, tail string) string {
	return label + " " + strings.Repeat("证", 340) + tail
}

// TestReviewWaitAttentionPrioritizesReferencedLateFinding drives the real
// WAIT pause through enough long findings to overflow the strict budget
// (>1600 runes) with the referenced F10 last (#233): exact brief labels
// (F10, not F1) jump ahead of the unreferenced long blockers and render
// complete, the brief's clearly headed 技术证据附录 appendix is stripped so
// its F99 reference never competes, the bounded prompt fits Feishu's main
// block, and the raw report keeps the appendix verbatim.
func TestReviewWaitAttentionPrioritizesReferencedLateFinding(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.repo.MaxReviewRounds = 1
	long := []structuredFindingStep{
		{severity: "CRITICAL", summary: attentionLongFinding("F1", "尾部一"), blocking: true},
		{severity: "CRITICAL", summary: attentionLongFinding("F2", "尾部二"), blocking: true},
		{severity: "CRITICAL", summary: attentionLongFinding("F3", "尾部三"), blocking: true},
		{severity: "CRITICAL", summary: attentionLongFinding("F4", "尾部四"), blocking: true},
		{severity: "CRITICAL", summary: attentionLongFinding("F5", "尾部五"), blocking: true},
		{severity: "CRITICAL", summary: "F10 迁移脚本缺少回滚路径；回滚哨兵", blocking: true},
	}
	s := f.playVerdicts(t, []reviewVerdictStep{{
		decision: review.Wait, breakerState: "NORMAL", summary: "外部服务阻断",
		decisionBrief: "等待配额审批：先修 F10 迁移回滚。\n\n## B. 技术证据附录\n\n附录引用 F99。" +
			strings.Repeat("证据。", 200),
		structured: long,
	}})
	final := f.dispatch()
	if final.State != store.NeedsInput || final.ResumeState != store.Reviewing || final.ReviewRounds != 0 {
		t.Fatalf("WAIT verdict did not park for a human: state=%s resume=%s rounds=%d",
			final.State, final.ResumeState, final.ReviewRounds)
	}
	prompt, appendix := reviewAttentionTestLayers(t, openPrompt(t, f, final.ID))
	requireCleanPrompt(t, appendix, []string{"回滚哨兵"}, []string{"附录引用 F99", "证据。"})
	requireCleanPrompt(t, prompt,
		[]string{"技术证据附录", "附录引用 F99", "证据。", "尾部五", "/resolve-unmerged", "审查轮次上限"},
		[]string{"审查暂停", "等待配额审批：先修 F10 迁移回滚。",
			"- F10 迁移脚本缺少回滚路径；回滚哨兵", "尾部一", "尾部四"})
	// Exact label matching: the brief cites F10 only, so the late referenced
	// finding leads ahead of the unreferenced long F1 (a prefix bug would
	// pull F1 into the reference tier ahead of it).
	f10At, f1At := strings.Index(prompt, "- F10 迁移"), strings.Index(prompt, "- F1 证")
	if f10At < 0 || f1At < 0 || f10At > f1At {
		t.Fatalf("referenced late F10 did not lead: f10=%d f1=%d\n%s", f10At, f1At, prompt)
	}
	// The budget was real: the last unreferenced entry lost its tail.
	if !strings.HasSuffix(prompt, "…") {
		t.Fatalf("overflowing findings lost the omission marker: %.200q", prompt)
	}
	if runes := len([]rune(prompt)); runes > 2600 {
		t.Fatalf("WAIT attention prompt exceeded Feishu's main block: %d runes", runes)
	}
	// The persisted report stays the exact raw verdict JSON, appendix included.
	if final.ReviewReport != s.lastRaw || !strings.Contains(final.ReviewReport, "技术证据附录") ||
		!strings.Contains(final.ReviewReport, "附录引用 F99") {
		t.Fatalf("raw ReviewReport was altered: %.400q", final.ReviewReport)
	}
}

// TestReviewAttentionLegacyReferencedLateFinding covers the legacy-only
// fallback (#233): without usable structured entries, a brief-referenced
// late F10 still jumps ahead of earlier long findings that overflow the
// strict budget, rendering complete while the overflowing tail is cut.
func TestReviewAttentionLegacyReferencedLateFinding(t *testing.T) {
	task := &store.Task{}
	verdict := attentionVerdict(t, map[string]any{
		"summary":       "附录式总结",
		"decisionBrief": "先处理 F10 迁移回滚。",
		"findings": []string{
			attentionLongFinding("F1", "尾部一"), attentionLongFinding("F2", "尾部二"),
			attentionLongFinding("F3", "尾部三"), attentionLongFinding("F4", "尾部四"),
			attentionLongFinding("F5", "尾部五"), "F10 迁移脚本缺少回滚路径；回滚哨兵",
		},
	})
	content := reviewAttentionContent(verdict, task)
	requireCleanPrompt(t, content, []string{"尾部五"},
		[]string{"先处理 F10 迁移回滚。", "- F10 迁移脚本缺少回滚路径；回滚哨兵", "尾部一", "尾部四"})
	f10At, f1At := strings.Index(content, "- F10 迁移"), strings.Index(content, "- F1 证")
	if f10At < 0 || f1At < 0 || f10At > f1At {
		t.Fatalf("legacy referenced F10 did not lead: f10=%d f1=%d\n%s", f10At, f1At, content)
	}
	if !strings.HasSuffix(content, "…") {
		t.Fatalf("overflowing legacy findings lost the omission marker: %.200q", content)
	}
}

// TestReviewAttentionMixedStructuredAndLegacyFindings checks that structured
// entries win for duplicate labels and only referenced legacy entries are added.
func TestReviewAttentionMixedStructuredAndLegacyFindings(t *testing.T) {
	task := &store.Task{}
	t.Run("duplicate-prefers-structured-and-supplements-referenced-only", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary":       "附录式总结",
			"decisionBrief": "**F10** 与 `F9` 都必须先处理。",
			"findings": []string{
				"F10 旧式重复条目", "F11 无关旧式条目", "F9 旧式补充：指标缺失",
			},
			"structuredFindings": []map[string]any{
				{"severity": "CRITICAL", "summary": "[F10] 结构化回滚条目", "blocking": true},
				{"severity": "CRITICAL", "summary": "回滚检查与 F9 有关。"},
			},
		})
		content := reviewAttentionContent(verdict, task)
		requireCleanPrompt(t, content, []string{"旧式重复条目", "无关旧式条目"},
			[]string{"- [F10] 结构化回滚条目", "- F9 旧式补充：指标缺失"})
		f10At, f9At := strings.Index(content, "- [F10] 结构化"), strings.Index(content, "- F9 旧式补充")
		unrelatedAt := strings.Index(content, "- 回滚检查")
		if f10At < 0 || f9At <= f10At || unrelatedAt <= f9At {
			t.Fatalf("expected referenced blocker, referenced legacy entry, then unrelated blocker: %s", content)
		}
	})
	t.Run("unusable-structured-label-supplements-from-legacy", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary":       "附录式总结",
			"decisionBrief": "F1 与 F10 都要先处理。",
			"findings":      []string{"F10 旧式补充条目", "F11 无关旧式条目"},
			"structuredFindings": []map[string]any{
				{"severity": "CRITICAL", "summary": "F1 可用条目", "blocking": true},
				{"severity": "WARNING", "summary": "   "},
			},
		})
		content := reviewAttentionContent(verdict, task)
		requireCleanPrompt(t, content, []string{"无关旧式条目"},
			[]string{"- F1 可用条目", "- F10 旧式补充条目"})
	})
}

// TestReviewAttentionBriefAppendixBounds pins the brief-side appendix rules
// (#233): a clearly headed 技术证据附录 appendix is stripped from the shown
// brief and its references never drive priority, a fenced code example is
// not a true heading, and references are derived from the untruncated brief
// even when the rendered bound cuts the label away.
func TestReviewAttentionBriefAppendixBounds(t *testing.T) {
	task := &store.Task{}
	structured := []map[string]any{
		{"severity": "CRITICAL", "summary": "F99 附录误引条目", "blocking": true},
		{"severity": "CRITICAL", "summary": "F10 主文引用条目", "blocking": true},
	}
	referencedFirst := func(t *testing.T, content string) {
		t.Helper()
		f10At, f99At := strings.Index(content, "- F10 主文引用条目"), strings.Index(content, "- F99 附录误引条目")
		if f10At < 0 || f99At < 0 || f10At > f99At {
			t.Fatalf("appendix reference F99 wrongly outranked the main-body F10: f10=%d f99=%d\n%s",
				f10At, f99At, content)
		}
	}
	t.Run("appendix-stripped-and-references-from-main-body", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary": "附录式总结",
			"decisionBrief": "主文引用 F10。\n\n## B. 技术证据附录\n\n附录引用 F99。" +
				strings.Repeat("证据。", 120),
			"structuredFindings": structured,
		})
		content, appendix := reviewAttentionTestLayers(t, reviewAttentionContent(verdict, task))
		requireCleanPrompt(t, appendix, []string{"F10 主文引用条目"}, []string{"附录引用 F99。", "证据。"})
		requireCleanPrompt(t, content, []string{"技术证据附录", "附录引用", "证据。"},
			[]string{"主文引用 F10。", "- F10 主文引用条目"})
		referencedFirst(t, content)
	})
	t.Run("fenced-marker-is-not-a-heading", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary":            "附录式总结",
			"decisionBrief":      "主文引用 F10。\n\n```text\n## B. 技术证据附录\n示例正文，无标签。\n```\n\n正文仍在主文。",
			"structuredFindings": structured,
		})
		content := reviewAttentionContent(verdict, task)
		// The fenced example stays part of the main body, so the brief is not
		// split and the main-body reference still leads.
		requireCleanPrompt(t, content, nil,
			[]string{"## B. 技术证据附录", "示例正文，无标签。", "正文仍在主文。", "- F10 主文引用条目"})
		referencedFirst(t, content)
	})
	t.Run("references-survive-brief-truncation", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary":            "附录式总结",
			"decisionBrief":      strings.Repeat("简报。", 300) + "末尾引用 F10。",
			"structuredFindings": structured,
		})
		content := reviewAttentionContent(verdict, task)
		// The rendered brief is bounded at its own limit, yet the label beyond
		// the cut still drives priority.
		requireCleanPrompt(t, content, []string{"末尾引用"},
			[]string{strings.Repeat("简报。", 250), "- F10 主文引用条目"})
		referencedFirst(t, content)
	})
}

func reviewAttentionTestLayers(t *testing.T, prompt string) (string, string) {
	t.Helper()
	core, appendix, ok := strings.Cut(prompt, "\n\n## B. 技术证据附录\n\n")
	if !ok || strings.TrimSpace(appendix) == "" {
		t.Fatalf("expected a separate technical appendix: %.400q", prompt)
	}
	if len([]rune(appendix)) > 1800 {
		t.Fatalf("appendix exceeded its independent rune budget: %d", len([]rune(appendix)))
	}
	return core, appendix
}

func TestReviewAttentionKeepsAllFiveCitedFindingsInBothPauses(t *testing.T) {
	const short = "F10 修复迁移回滚，验证降级路径。"
	for _, decision := range []string{review.Wait, review.ChangesRequired} {
		t.Run(decision, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			f.repo.MaxReviewRounds = 1
			var findings []structuredFindingStep
			for i := 1; i <= 4; i++ {
				findings = append(findings, structuredFindingStep{
					severity: "CRITICAL", blocking: true,
					summary: fmt.Sprintf("F%d 恢复降级路径。", i) + strings.Repeat("证🙂", reviewFindingLimit),
				})
			}
			findings = append(findings, structuredFindingStep{severity: "CRITICAL", blocking: true, summary: short})
			s := f.playVerdicts(t, []reviewVerdictStep{{
				decision: decision, breakerState: "NORMAL", summary: "核对发布条件。",
				decisionBrief: "必须处理 F1、F2、F3、F4 和 F10。", structured: findings,
			}})
			final := f.dispatch()
			if final.State != store.NeedsInput || final.ReviewReport != s.lastRaw {
				t.Fatalf("review did not pause with exact raw report: %s", final.State)
			}
			core, _, _ := strings.Cut(openPrompt(t, f, final.ID), "\n\n## B. 技术证据附录\n\n")
			_, block, ok := strings.Cut(core, "\n\n- ")
			if !ok {
				t.Fatal("missing findings block")
			}
			block = "- " + block
			lines := strings.Split(block, "\n")
			if len(lines) != 5 || len([]rune(block)) > reviewFindingsLimit {
				t.Fatalf("expected five findings within %d runes, got %d lines and %d runes",
					reviewFindingsLimit, len(lines), len([]rune(block)))
			}
			for i := 1; i <= 4; i++ {
				if !strings.HasPrefix(lines[i-1], fmt.Sprintf("- F%d 恢复降级路径。", i)) || !strings.HasSuffix(lines[i-1], "…") {
					t.Fatalf("cited F%d lost its actionable prefix, stable position or truncation marker", i)
				}
			}
			if lines[4] != "- "+short {
				t.Fatalf("short F10 was changed: %q", lines[4])
			}
		})
	}
}

func TestReviewAttentionEvidenceHygiene(t *testing.T) {
	const safe = "离线回滚验证通过。"
	const brief = "先修 F10。"
	const heading = "\n\n## B. 技术证据附录\n\n"
	const secret = "fixture-only-token-987654321"
	const private = "synthetic steering phrase reserved for reviewer"
	task := &store.Task{Steering: []string{private}}

	t.Run("deduplicates-headed-evidence", func(t *testing.T) {
		evidence := safe + " api_\x07token: " + secret
		verdict := attentionVerdict(t, map[string]any{
			"decisionBrief": brief + heading + evidence,
			"summary":       "审查汇总" + heading + evidence,
			"findings":      []string{"F10 恢复回滚能力。"},
		})
		core, appendix := reviewAttentionTestLayers(t, reviewAttentionContent(verdict, task))
		requireCleanPrompt(t, core, []string{safe, secret}, []string{brief, "F10 恢复回滚能力。"})
		requireCleanPrompt(t, appendix, []string{secret, "审查汇总"}, []string{safe, "[REDACTED]"})
		if strings.Count(appendix, safe) != 1 {
			t.Fatalf("duplicate evidence: %q", appendix)
		}
	})

	t.Run("short-evidence-survives-long-evidence-from-other-field", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"decisionBrief": brief + heading + strings.Repeat("简报证据。", 600) + "截断尾部",
			"summary":       "审查汇总" + heading + safe,
			"findings":      []string{"F10 恢复回滚能力。"},
		})
		core, appendix := reviewAttentionTestLayers(t, reviewAttentionContent(verdict, task))
		requireCleanPrompt(t, core, []string{safe, "简报证据。"}, []string{"F10 恢复回滚能力。"})
		requireCleanPrompt(t, appendix, []string{"截断尾部"}, []string{safe, "简报证据。"})
	})

	t.Run("plain-summary-stays-folded-only-for-wait-with-a-brief", func(t *testing.T) {
		for _, decision := range []string{review.Wait, review.ChangesRequired} {
			verdict := attentionVerdict(t, map[string]any{
				"decision": decision, "decisionBrief": brief, "summary": safe,
			})
			content := reviewAttentionContent(verdict, task)
			if decision == review.Wait {
				core, appendix := reviewAttentionTestLayers(t, content)
				if core != brief || appendix != safe {
					t.Fatalf("plain summary misplaced: %q", content)
				}
			} else if content != brief {
				t.Fatalf("round limit unexpectedly showed plain summary: %q", content)
			}
		}
	})

	t.Run("private-headed-evidence-is-suppressed", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"decision": review.Wait, "decisionBrief": brief, "summary": "审查汇总" + heading + "引用：" + private,
		})
		if content := reviewAttentionContent(verdict, task); content != brief {
			t.Fatalf("private evidence should leave only the brief: %q", content)
		}
	})
}

func TestReviewAttentionNewlineNormalization(t *testing.T) {
	const credential = "sk-fixture-crossline-987654321012"
	const rawEvidence = "Authorization: Bearer\n" + credential + "\n回滚演练通过。"
	const wantEvidence = "Authorization: Bearer\n[REDACTED]\n回滚演练通过。"
	const heading = "\n\n## B. 技术证据附录\n\n"
	const brief = "先修 F10 迁移回滚并核对 F9。\n\n~~~text\n### 技术证据附录\n示例标题。\n~~~"
	const structuredBody = "F10 迁移脚本缺少回滚路径\n补齐 down 迁移并演练。"
	const legacyBody = "F9 指标命名不一致\n统一命名后再合并。"
	const wantCore = brief + "\n\n- " + structuredBody + "\n- " + legacyBody

	forms := []struct{ name, sep string }{
		{"lf", "\n"}, {"crlf", "\r\n"}, {"escaped-lf", `\n`}, {"escaped-crlf", `\r\n`},
	}
	pauses := []struct {
		decision, intro, resume string
		rounds                  int
	}{
		{review.Wait, "审查暂停。请回复情况，Lead 会核对后决定是否复审。", store.Reviewing, 0},
		{review.ChangesRequired, "达到配置的审查轮次上限。请确认如何处理以下审查发现。", store.Running, 1},
	}

	for i, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			f.repo.MaxReviewRounds = 1
			encode := func(text string) string { return strings.ReplaceAll(text, "\n", form.sep) }
			// Use a different encoding for the duplicate summary evidence.
			other := forms[(i+1)%len(forms)].sep
			var steps []reviewVerdictStep
			for _, pause := range pauses {
				steps = append(steps, reviewVerdictStep{
					decision: pause.decision, breakerState: "NORMAL",
					decisionBrief: encode(brief + heading + rawEvidence),
					summary:       encode("审查汇总。"+heading) + strings.ReplaceAll(rawEvidence, "\n", other),
					structured:    []structuredFindingStep{{severity: "CRITICAL", blocking: true, summary: encode(structuredBody)}},
					findings:      []string{encode(legacyBody)},
				})
			}
			steps = append(steps, reviewVerdictStep{decision: review.Approve, breakerState: "NORMAL", summary: "approved"})
			s := f.playVerdicts(t, steps)

			for _, pause := range pauses {
				parked := f.dispatch()
				if parked.State != store.NeedsInput || parked.ResumeState != pause.resume ||
					parked.ReviewRounds != pause.rounds || parked.ConsecutiveDesignTrips != 0 {
					t.Fatalf("%s state=%s resume=%s rounds=%d trips=%d",
						pause.decision, parked.State, parked.ResumeState, parked.ReviewRounds, parked.ConsecutiveDesignTrips)
				}
				prompt := openPrompt(t, f, parked.ID)
				core, evidence := reviewAttentionTestLayers(t, prompt)
				if core != pause.intro+"\n \n"+wantCore || evidence != wantEvidence || strings.Count(prompt, heading) != 1 {
					t.Fatalf("%s expected equivalent core and one sanitized appendix, got %q", pause.decision, prompt)
				}
				if parked.ReviewReport != s.lastRaw || !strings.Contains(parked.ReviewReport, credential) {
					t.Fatalf("%s changed the stored raw review report", pause.decision)
				}
				resumed := f.hitl("reply", "按清单修复")
				if resumed.State != store.Queued || resumed.ResumeState != store.Running || resumed.ReviewRounds != pause.rounds ||
					resumed.ReviewReport != parked.ReviewReport {
					t.Fatalf("%s reply did not route through Lead with its review rounds and raw report", pause.decision)
				}
			}
			final := f.dispatch()
			if final.State != store.Merged || final.ReviewRounds != 2 || final.ConsecutiveDesignTrips != 0 {
				t.Fatalf("replies did not complete the flow: state=%s rounds=%d trips=%d",
					final.State, final.ReviewRounds, final.ConsecutiveDesignTrips)
			}
			if _, err := f.db.OpenAttention(f.ctx, final.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("merged task kept an open attention: %v", err)
			}
		})
	}
}

func TestReviewAttentionMixedNewlinePrivacySuppression(t *testing.T) {
	t.Run("reply-actual-quote-literal", func(t *testing.T) {
		task := &store.Task{ReplyText: "先轮换内部凭据\r\n再演练\\n回滚路径。"}
		verdict := attentionVerdict(t, map[string]any{
			"decision":      review.Wait,
			"decisionBrief": "独立的等待说明。",
			"summary":       "按回复执行：先轮换内部凭据\\r\\n再演练\n回滚路径。",
		})
		content := reviewAttentionContent(verdict, task)
		if content != "独立的等待说明。" {
			t.Fatalf("differently encoded reply quotation was not suppressed whole: %q", content)
		}
	})
	t.Run("steering-literal-quote-actual", func(t *testing.T) {
		task := &store.Task{Steering: []string{"聚焦缓存键设计\\r\\n先量化\n命中率。"}}
		verdict := attentionVerdict(t, map[string]any{
			"decisionBrief": "审查计划：聚焦缓存键设计\r\n先量化\\n命中率。",
			"summary":       "安全的独立总结。",
			"structuredFindings": []map[string]any{
				{"severity": "CRITICAL", "summary": "F5 安全阻塞项", "blocking": true},
			},
		})
		content := reviewAttentionContent(verdict, task)
		if content != "- F5 安全阻塞项" {
			t.Fatalf("differently encoded steering quotation was not suppressed whole: %q", content)
		}
	})
	t.Run("preserves-other-escapes", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary": "无关联制表\\t中间字\\r转义换行\\n保持显示。",
		})
		if content := reviewAttentionContent(verdict, &store.Task{}); content != "无关联制表\\t中间字\\r转义换行\n保持显示。" {
			t.Fatalf("unexpected newline normalization: %q", content)
		}
	})
}

type reviewAttentionCommentRecorder struct {
	hitl.GHClient
	body string
}

func (r *reviewAttentionCommentRecorder) PostComment(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
	r.body = body
	return github.Comment{ID: 401}, nil
}

func TestReviewAttentionPauseCommentCredentialPrivacy(t *testing.T) {
	const (
		password          = "fixture-db-password-987654"
		token             = "fixture-api-token-987654"
		privateKey        = "fixture-private-key-445679"
		evidence          = "离线核对证据。"
		literalHead       = "fixture-literal-payload-head"
		literalTail       = "fixture-literal-payload-tail"
		foldedHead        = "fixture-folded-payload-head"
		foldedTail        = "fixture-folded-payload-tail"
		dottedLiteralHead = "fixture-dotted-literal-payload-head"
		dottedLiteralTail = "fixture-dotted-literal-payload-token"
		dottedFoldedHead  = "fixture-dotted-folded-payload-head"
		dottedFoldedTail  = "fixture-dotted-folded-payload-token"
		subsequentToken   = "fixture-subsequent-token-value"
	)
	for _, pause := range []struct {
		decision, intro, resume string
		rounds                  int
	}{
		{review.Wait, "审查暂停。", store.Reviewing, 0},
		{review.ChangesRequired, "达到配置的审查轮次上限。", store.Running, 1},
	} {
		t.Run(pause.decision, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			f.repo.MaxReviewRounds = 1
			feedbackRepo := f.repo
			feedbackRepo.Enabled = true
			feedbackRepo.GitHubCommentFeedback = true
			s := f.playVerdicts(t, []reviewVerdictStep{{
				decision: pause.decision, breakerState: "NORMAL",
				summary: "需人工核对。\n\n## B. 技术证据附录\n\n" + evidence + "\ntls_private_key: \"" + privateKey + "\"" +
					"\n\"service-token\": >2+\n    token: \"" + foldedHead + "\n  " + foldedTail + "\nstatus: synced" +
					"\n\"Registry.Auth.Api-Token\": >2+\n    " + dottedFoldedHead + "\n  " + dottedFoldedTail + "\nfolded_mode: verify",
				decisionBrief: "先处理 F1 数据库配置。",
				structured: []structuredFindingStep{{
					severity: "WARNING", blocking: true,
					summary: "F1 数据库配置仍使用旧凭据。\nDB_PASSWORD=" + password + "\napi_token: " + token +
						"\napi_token: |-\n    " + literalHead + "\n    " + literalTail + "\nmode: audit" +
						"\nregistry.api_token: |-\n    " + dottedLiteralHead + "\n    " + dottedLiteralTail + "\nregistry.mode: audit\napi_token: " + subsequentToken,
				}, {
					severity: "WARNING",
					summary:  "F2 验证回滚配置。",
				}},
			}})
			parked := f.dispatch()
			if parked.State != store.NeedsInput || parked.ResumeState != pause.resume || parked.ReviewRounds != pause.rounds {
				t.Fatalf("unexpected review pause: state=%s resume=%s rounds=%d", parked.State, parked.ResumeState, parked.ReviewRounds)
			}
			if parked.ReviewReport != s.lastRaw {
				t.Fatal("review did not pause with the byte-identical raw report")
			}
			attention, err := f.db.OpenAttention(f.ctx, parked.ID)
			if err != nil {
				t.Fatal(err)
			}
			endpoint := &reviewAttentionCommentRecorder{}
			poller := hitl.Poller{Store: f.db, GitHub: endpoint, Resolve: func(context.Context, string) (config.Repo, error) {
				return feedbackRepo, nil
			}}
			if err := poller.Notify(f.ctx, attention, parked); err != nil {
				t.Fatal(err)
			}
			for i, secret := range []string{
				password, token, privateKey, literalHead, literalTail, foldedHead, foldedTail,
				dottedLiteralHead, dottedLiteralTail, dottedFoldedHead, dottedFoldedTail, subsequentToken,
			} {
				if !strings.Contains(parked.ReviewReport, secret) {
					t.Errorf("synthetic credential %d was missing from the raw report", i)
				}
				if strings.Contains(endpoint.body, secret) {
					t.Errorf("synthetic credential %d reached the comment", i)
				}
			}
			for _, want := range []string{
				pause.intro, "F1 数据库配置仍使用旧凭据", "F2 验证回滚配置。", "Reply here with your answer.",
				"DB_PASSWORD=[REDACTED]\napi_token: [REDACTED]\n",
				"api_token: |-\n    [REDACTED]\nmode: audit",
				"## B. 技术证据附录\n\n" + evidence + "\ntls_private_key: \"[REDACTED]\"",
				"\"service-token\": >2+\n    [REDACTED]\nstatus: synced",
				"registry.api_token: |-\n    [REDACTED]\nregistry.mode: audit\napi_token: [REDACTED]",
				"\"Registry.Auth.Api-Token\": >2+\n    [REDACTED]\nfolded_mode: verify",
			} {
				if !strings.Contains(endpoint.body, want) {
					t.Errorf("comment lost %q", want)
				}
			}
			for _, invalid := range []string{"/approve", "/merge", "/resolve-unmerged"} {
				if strings.Contains(endpoint.body, invalid) {
					t.Errorf("comment offered invalid action %q", invalid)
				}
			}
			resumed := f.hitl("reply", "按清单修复")
			if resumed.State != store.Queued || resumed.ResumeState != store.Running ||
				resumed.ReviewRounds != pause.rounds || resumed.ReviewReport != parked.ReviewReport {
				t.Fatal("reply did not route through Lead with its review rounds and raw report")
			}
		})
	}
}

func TestReviewAttentionConfigAssignments(t *testing.T) {
	const heading = "\n\n## B. 技术证据附录\n\n"
	verdict := attentionVerdict(t, map[string]any{
		"decisionBrief": "先处理 F1 和 F2。\n" +
			"export dB_PassWord=fixture-db-123 # 核对轮换\n" +
			"Db.Passwd: 'fixture yaml''s value'\n" +
			"DB_PASSWORD=APP_SECRET=fixture-embedded\n" +
			"SECRET=\n保留下一行操作。",
		"structuredFindings": []map[string]any{{
			"severity": "CRITICAL", "blocking": true,
			"summary": "F1 核对发布配置。 " + `{"service_api_key":"fixture \"quoted\" value","status":"rotate"}`,
		}},
		"findings": []string{
			"F2 重新发布。 " + `ACCESS_KEY="fixture prefix ghp_fixtureToken0123456789 fixture suffix"` + " 后续核对。",
		},
		"summary": "配置核对。" + heading +
			`SERVICE_PRIVATE_KEY="fixture escaped\r\n tail"` + "\nservice.secret='fixture actual\n tail'\n离线核对证据。",
	})

	want := "先处理 F1 和 F2。\nexport dB_PassWord=[REDACTED] # 核对轮换\n" +
		"Db.Passwd: '[REDACTED]'\nDB_PASSWORD=[REDACTED]\nSECRET=\n保留下一行操作。\n\n" +
		"- F1 核对发布配置。 " + `{"service_api_key":"[REDACTED]","status":"rotate"}` + "\n" +
		"- F2 重新发布。 " + `ACCESS_KEY="[REDACTED]"` + " 后续核对。" + heading +
		`SERVICE_PRIVATE_KEY="[REDACTED]"` + "\nservice.secret='[REDACTED]'\n离线核对证据。"
	if got := reviewAttentionContent(verdict, &store.Task{}); got != want {
		t.Fatal("expected config values to be fully masked while preserving the brief, findings, and appendix")
	}
}

func TestReviewAttentionDelimitedConfigValues(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{
			name: "markdown",
			input: "DB_PASSWORD=`fixture value` then `verify`.\n" +
				"PRIVATE_KEY=``fixture ` fragment`` then rotate.\n" +
				"Inspect ``DB_PASSWORD=`fixture nested` `` before rotate.\n" +
				"Use `DB_PASSWORD=` and `keep this safety step`.\n" +
				"Read `DB_PASSWORD=fixture-dotenv` then verify.",
			want: "DB_PASSWORD=`[REDACTED]` then `verify`.\n" +
				"PRIVATE_KEY=``[REDACTED]`` then rotate.\n" +
				"Inspect ``DB_PASSWORD=`[REDACTED]` `` before rotate.\n" +
				"Use `DB_PASSWORD=` and `keep this safety step`.\n" +
				"Read `DB_PASSWORD=[REDACTED]` then verify.",
		},
		{
			name: "yaml literal",
			input: "tls:\n  tls_private_key: |- # rotate\n" +
				"    fixture-key-head\n\n    fixture-key-tail\n\n" +
				"  endpoint: primary\nFollow the rollback steps.",
			want: "tls:\n  tls_private_key: |- # rotate\n    [REDACTED]\n\n" +
				"  endpoint: primary\nFollow the rollback steps.",
		},
		{
			name:  "yaml folded with explicit indentation",
			input: `"db_password": >2+\n    fixture-first-line\n  fixture-second-line\nstatus: verify\nnotes: |\n  keep this safety step`,
			want:  "\"db_password\": >2+\n    [REDACTED]\nstatus: verify\nnotes: |\n  keep this safety step",
		},
		{
			name:  "yaml block tail before sibling",
			input: "api_token: |- # rotate\n  fixture-body-token\nmode: audit\napi_token: fixture-subsequent-value",
			want:  "api_token: |- # rotate\n  [REDACTED]\nmode: audit\napi_token: [REDACTED]",
		},
		{
			name: "yaml token key forms",
			input: "token: |\n  fixture-bare-value\n" +
				"'registry.token': >\n  fixture-qualified-value\n" +
				"registry.api_token: fixture-scalar-value\n" +
				"registry.token_label: |\n  read-only access",
			want: "token: |\n  [REDACTED]\n" +
				"'registry.token': >\n  [REDACTED]\n" +
				"registry.api_token: [REDACTED]\n" +
				"registry.token_label: |\n  read-only access",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeAttentionComponent(tc.input, &store.Task{}); got != tc.want {
				t.Fatal("expected the full value to be masked and the surrounding context preserved")
			}
		})
	}
}

func TestReviewWaitPauseRecoversBlockerWithSurvivingReply(t *testing.T) {
	const opening = "未发现代码缺陷。"
	const blocked = "配额不足，3 项测试无法运行"
	const example = "配额恢复后回复「配额已恢复，请重新审查」。"
	const evidence = "额度服务回执已记录。"
	const heading = "\n\n## B. 技术证据附录\n\n"
	const unsafe = "请回复 /resolve-unmerged。"
	const secret = "review-quota-fixture-password"
	for _, tc := range []struct {
		name, brief, summary string
		want                 []string
		absent               []string
	}{
		{
			name:    "recover with legal example and redact",
			brief:   opening + "\n\n" + blocked + "，" + unsafe + "\n\n" + example,
			summary: opening + blocked + "。\napi_token: " + secret + heading + evidence,
			want:    []string{blocked + "。", "api_token: [REDACTED]"},
		},
		{
			name:    "recover before oversize example without bare appendix",
			brief:   opening + "\n\n" + blocked + "，" + unsafe + "\n\n" + example + strings.Repeat("障🙂", 1500) + "简报尾部",
			summary: blocked + "。" + strings.Repeat("证🙂", 1500) + "总结尾部",
			want:    []string{blocked + "。", "…"},
			absent:  []string{"简报尾部", "总结尾部", heading},
		},
		{
			name:    "keep surviving complete blocker once",
			brief:   opening + "\n\n" + blocked + "; " + unsafe + "\n\n" + example,
			summary: opening + blocked + "。",
			want:    []string{blocked + "."},
			absent:  []string{heading},
		},
		{
			name:    "appendix-only summary supplies no blocker",
			brief:   opening + "\n\n" + blocked + "，" + unsafe + "\n\n" + example,
			summary: heading + evidence,
			absent:  []string{blocked},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			s := f.playVerdicts(t, []reviewVerdictStep{{
				decision: review.Wait, breakerState: "NORMAL", decisionBrief: tc.brief, summary: tc.summary,
			}})
			final := f.dispatch()
			if final.State != store.NeedsInput || final.ResumeState != store.Reviewing || final.ReviewReport != s.lastRaw {
				t.Fatalf("WAIT changed state or raw report: state=%s resume=%s exact=%t", final.State, final.ResumeState, final.ReviewReport == s.lastRaw)
			}
			prompt := openPrompt(t, f, final.ID)
			core, appendix, _ := strings.Cut(prompt, heading)
			requireCleanPrompt(t, core, append(tc.absent, evidence, secret, unsafe),
				append(tc.want, opening, example, reviewWaitReplyGuide))
			if want := strings.Contains(tc.summary, evidence); (appendix == evidence) != want {
				t.Errorf("unexpected appendix %q", appendix)
			}
			if strings.Count(prompt, opening) != 1 || strings.Count(prompt, blocked) > 1 || len([]rune(core)) > 2600 {
				t.Errorf("duplicated or oversized core: %.400q", core)
			}
			if strings.Contains(prompt, secret) || strings.Contains(prompt, "/resolve-unmerged") {
				t.Fatal("WAIT pause exposed a credential or unavailable action")
			}
			requireCleanPrompt(t, prompt, tc.absent, nil)
		})
	}
}

func TestReviewWaitPauseRecoversBlockerFromCleanClippedBrief(t *testing.T) {
	const opening = "已核对单元测试。"
	const cause = "测试服务配额不足，集成测试无法运行。"
	const paraphrase = "额度不足，集成测试尚未启动。"
	const reply = "恢复配额后请回复「配额已恢复」。"
	const heading = "\n\n## B. 技术证据附录\n\n"
	const evidence = "额度服务回执已记录。"
	const secret = "review-wait-fixture-secret"
	const summary = cause + "\napi_token: " + secret
	const reportOnly = "维护者可另行查看申请状态。"
	long := strings.Repeat("候选和基准的编译均通过。", 100)
	visibleLead := opening + "\n\n" + strings.Repeat("候选和基准的编译均通过。", 45) + "\n\n"
	summaryLead := strings.Repeat(strings.TrimSuffix(reportOnly, "。")+"，", 100) + reportOnly + "\n\n"
	for _, tc := range []struct {
		name, brief, mainSummary string
		wantCause                string
		example, clipped         bool
	}{
		{"clean long", opening + "\n\n" + long + "\n\n" + cause + "\n\n" + reply, summary, cause, false, true},
		{"paraphrased blocker after shared opening", opening + "\n\n" + long + "\n\n" + cause + "\n\n" + reply,
			opening + "\n\n" + paraphrase, paraphrase, false, true},
		{"clean short", opening + "\n\n" + cause + "\n\n" + reply, opening + "\n\n" + paraphrase, cause, true, false},
		{"already visible", opening + "\n\n" + cause + "\n\n" + reply + "\n\n" + long, cause, cause, true, true},
		{"visible blocker with distinct lead-ins", visibleLead + cause + "\n\n" + reply + "\n\n" + long,
			summaryLead + cause, cause, true, true},
		{"clipped blocker after a shared opening", opening + "\n\n" + long + "\n\n" + cause + "\n\n" + reply,
			opening + "\n\n" + summaryLead + summary, cause, false, true},
		{"unusable summary", opening + "\n\n" + long + "\n\n" + cause, `{"decision":"WAIT","summary":"raw-verdict"}`, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			s := f.playVerdicts(t, []reviewVerdictStep{{
				decision: review.Wait, breakerState: "NORMAL", decisionBrief: tc.brief,
				summary: tc.mainSummary + heading + evidence,
			}})
			final := f.dispatch()
			if final.State != store.NeedsInput || final.ResumeState != store.Reviewing || final.ReviewReport != s.lastRaw {
				t.Fatal("WAIT failed to preserve the pause and original verdict")
			}
			prompt := openPrompt(t, f, final.ID)
			core, appendix := reviewAttentionTestLayers(t, prompt)
			visibleCause := strings.Count(core, cause) + strings.Count(core, paraphrase)
			if (tc.wantCause == "" && visibleCause != 0) ||
				(tc.wantCause != "" && (visibleCause != 1 || !strings.Contains(core, tc.wantCause))) ||
				strings.Contains(core, reply) != tc.example ||
				strings.Contains(core, "部分内容已截断。") != tc.clipped || appendix != evidence {
				t.Fatalf("unexpected WAIT layers: core=%.250q appendix=%q", core, appendix)
			}
			requireCleanPrompt(t, core, []string{evidence, "raw-verdict", reportOnly}, []string{opening, reviewwait.LeadReplyHeading})
			requireCleanPrompt(t, prompt, []string{secret, "/resolve-unmerged"}, nil)
			if tc.clipped && !strings.Contains(core, reviewWaitReplyGuide) {
				t.Fatal("clipped WAIT lost the trusted reply guidance")
			}
			if strings.Contains(tc.mainSummary, secret) && !strings.Contains(core, "[REDACTED]") {
				t.Fatal("recovered reason dropped its redacted context")
			}
			if tc.example && !strings.Contains(core, tc.brief[:strings.Index(tc.brief, reply)+len(reply)]) {
				t.Fatal("visible brief and reply were reordered")
			}
		})
	}
}
