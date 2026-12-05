package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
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
// structured findings as blocking-first stable groups, the long summary
// appendix suppressed, the exact raw report persisted, and the state/resume/
// round semantics plus the valid reply action.
func TestReviewWaitAttentionShowsBriefAndBlockingFindings(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.repo.MaxReviewRounds = 1
	summary := "外部服务阻断\n\n## B. 技术证据附录\n\n" + strings.Repeat("冗长证据。", 300)
	s := f.playVerdicts(t, []reviewVerdictStep{{
		decision: review.Wait, breakerState: "NORMAL", summary: summary,
		decisionBrief: "配额审批等待中：F1 阻塞合并，F10 是单点故障，F2 可跟进。",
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
	prompt := openPrompt(t, f, final.ID)
	requireCleanPrompt(t, prompt, []string{"private-url-password", "/resolve-unmerged", "审查轮次上限"}, nil)
	if !strings.Contains(prompt, "审查遇到需要人工处理的阻断。处理后回复即可重新审查。") {
		t.Fatalf("WAIT attention lost its intro and valid action: %.400q", prompt)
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
	// The long summary appendix is suppressed so it cannot displace findings.
	if strings.Contains(prompt, "技术证据附录") || strings.Contains(prompt, "外部服务阻断") {
		t.Fatalf("summary appendix leaked into the attention: %.400q", prompt)
	}
	// The persisted report stays the exact raw verdict JSON, appendix included.
	if final.ReviewReport != s.lastRaw || !strings.Contains(final.ReviewReport, "技术证据附录") {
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

// TestReviewRoundLimitAttentionBoundsBriefKeepsFindings covers the
// max_review_rounds needs_input outlet (#233): a long decision brief and an
// earlier long finding are truncated at their own bounds while F10, a later
// blocking finding, still renders complete; the summary appendix stays
// suppressed; and the valid reply action resumes the Lead with rounds and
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
	prompt := openPrompt(t, f, final.ID)
	requireCleanPrompt(t, prompt, []string{"/resolve-unmerged"}, nil)
	if !strings.Contains(prompt, "达到配置的审查轮次上限。请确认如何处理以下审查发现。") {
		t.Fatalf("round-limit attention lost its intro and valid action: %.400q", prompt)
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
	if strings.Contains(prompt, "技术证据附录") || strings.Contains(prompt, "超出轮次限制") {
		t.Fatalf("summary appendix leaked into the attention: %.400q", prompt)
	}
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
		block := reviewFindingsSection(verdict, task)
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
	t.Run("critical-without-blocking-flag-leads", func(t *testing.T) {
		verdict := attentionVerdict(t, map[string]any{
			"summary": "附录式总结",
			"structuredFindings": []map[string]any{
				{"severity": "WARNING", "summary": "F7 follow-up 文字"},
				{"severity": "critical", "summary": "F3 critical 无阻塞标志"},
				{"severity": "WARNING", "summary": "F9 follow-up 二"},
			},
		})
		block := reviewFindingsSection(verdict, task)
		cAt, f7At, f9At := strings.Index(block, "F3 critical"),
			strings.Index(block, "F7 follow-up"), strings.Index(block, "F9 follow-up")
		if cAt < 0 || f7At < 0 || f9At < 0 || !(cAt < f7At && f7At < f9At) {
			t.Fatalf("CRITICAL without blocking flag did not lead stably: c=%d f7=%d f9=%d\n%s",
				cAt, f7At, f9At, block)
		}
		requireCleanPrompt(t, block, []string{"附录式总结"}, nil)
	})
}
