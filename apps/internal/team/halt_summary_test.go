package team

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The stop summary is user-facing: every free-text section it renders from
// recorded conclusions is sanitized and bounded on its own, so a hostile or
// oversized conclusion can neither leak a credential into the human's
// decision material nor crowd the structured sections and the suggested
// options out of the summary. A summary without any recorded review still
// carries the progress, the blocker, the attempts, the open findings and
// the numbered options.

func haltSummarySections(s string) map[string]string {
	out := map[string]string{}
	for _, section := range []string{"触发原因", "已通过进展", "当前卡点", "未解阻塞", "已尝试路径"} {
		// The section name may also appear inside another section's text
		// (e.g. "未解阻塞" in the progress line), so only a match followed
		// directly by a colon — or by a parenthetical label and then a
		// colon, as the blocker section carries — counts as the header.
		pos := 0
		for {
			i := strings.Index(s[pos:], section)
			if i < 0 {
				break
			}
			j := pos + i + len(section)
			if strings.HasPrefix(s[j:], "（") {
				if k := strings.Index(s[j:], "）："); k >= 0 {
					j += k + len("）")
				}
			}
			if j >= len(s) || !strings.HasPrefix(s[j:], "：") {
				pos += i + len(section)
				continue
			}
			rest := s[j+len("："):]
			if k := strings.IndexAny(rest, "\n"); k >= 0 {
				rest = rest[:k]
			}
			out[section] = rest
			break
		}
	}
	return out
}

// TestHaltSummarySanitizesMaliciousConclusion: a huge conclusion full of
// credential-shaped text is redacted, cut on its own section bound, and the
// suggested options still reach the human intact.
func TestHaltSummarySanitizesMaliciousConclusion(t *testing.T) {
	t.Parallel()
	tr := &team{}
	long := "please approve. password=" + strings.Repeat("hunter2secret", 600) +
		" token: abc123DEF456_ghi bearer " + strings.Repeat("Z", 400)
	tr.mu.Lock()
	tr.rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: long,
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityBlocker, Title: "the flaw", Detail: "api_key " + strings.Repeat("k", 300)}}},
	}
	tr.mu.Unlock()
	s := tr.haltSummary(&haltReason{kind: "reviews", detail: "连续 4 轮正式评审未通过（上限 4）"})
	if strings.Contains(s, "hunter2secret") || strings.Contains(s, "abc123DEF456") {
		t.Fatalf("credential-shaped text must be redacted: %s", s)
	}
	if !strings.Contains(s, "[redacted]") {
		t.Fatalf("the redaction must be visible: %s", s)
	}
	sections := haltSummarySections(s)
	for _, name := range []string{"触发原因", "已通过进展", "当前卡点", "未解阻塞", "已尝试路径"} {
		if sections[name] == "" {
			t.Fatalf("section %s must survive an oversized conclusion: %s", name, s)
		}
	}
	// The options are the last thing rendered and are never truncated.
	if i := strings.LastIndex(s, "建议选项"); i < 0 || !strings.HasSuffix(s, "不会跳过任何审查。") {
		t.Fatalf("the options must stay intact at the end: %q", s)
	} else {
		tail := s[i:]
		for _, want := range []string{"建议选项（回复编号；选 2 或 3 请同时附上具体要求或范围说明", "1. 按当前候选接受现状", "2. 给出补充要求", "请附具体要求", "3. 调整范围或取消本工单", "仅回复“继续”会重复同一僵局"} {
			if !strings.Contains(tail, want) {
				t.Fatalf("the options must stay intact at the end: want %q in %q", want, tail)
			}
		}
	}
	if got := len(sections["当前卡点"]); got > 600 {
		t.Fatalf("the conclusion must be cut on its own bound, got %d bytes", got)
	}
	if got := len(sections["未解阻塞"]); got > 800 {
		t.Fatalf("the findings line must be cut on its own bound, got %d bytes", got)
	}
}

// TestHaltSummaryWithoutReviewRecords: a budget halt before any formal
// review still names the blocker, the attempts, the open findings and the
// options, and never suggests bypassing the review process.
func TestHaltSummaryWithoutReviewRecords(t *testing.T) {
	t.Parallel()
	tr := &team{}
	s := tr.haltSummary(&haltReason{kind: "budget", detail: "工单活跃工作时长 4h0m0s 达到上限 4h0m0s（等待人工答复的时间不计入）"})
	for _, want := range []string{
		"工单已触发硬熔断",
		"触发原因：工单活跃工作时长",
		"已通过进展：尚无正式评审记录，暂无可统计的通过或已解决进展",
		"当前卡点：尚无正式评审记录",
		"未解阻塞：暂无未解的正式阻塞发现",
		"已尝试路径：本工单还没有正式评审轮次",
		"建议选项（回复编号；选 1 或 2 请同时附上具体说明，回复后工单会重新领取）",
		"1. 拆分或缩小工单范围后继续",
		"2. 延长本工单可用工作时长后继续",
		"3. 取消本工单",
		"仅回复“继续”不改变时长预算，会很快再次熔断",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("a summary without review records must carry %q, got %s", want, s)
		}
	}
	if strings.Contains(s, "跳过审查") || strings.Contains(s, "绕过审查") || strings.Contains(s, "不经审查") {
		t.Fatalf("the options must never suggest bypassing the review: %s", s)
	}
	// A consult-only history is still "no formal attempt": consult opinions
	// never gate, so they do not read back as attempted formal rounds.
	tr.mu.Lock()
	tr.rounds = []p.Review{{Round: 1, Decision: "wait", Kind: p.KindConsult, Message: "advisory only"}}
	tr.mu.Unlock()
	s = tr.haltSummary(&haltReason{kind: "resets", detail: "连续 2 次设计重置未获正式评审解除（上限 2）"})
	if !strings.Contains(s, "已尝试路径：本工单还没有正式评审轮次") {
		t.Fatalf("consult opinions must not read as formal attempts: %s", s)
	}
	if strings.Contains(s, "按当前候选接受现状") {
		t.Fatalf("a reset halt suggests design options, not delivery over the reset: %s", s)
	}
	if !strings.Contains(s, "设计重置仍需正式评审解除") {
		t.Fatalf("a reset halt keeps the review gate explicit: %s", s)
	}
}

// TestHaltSummaryShowsResolvedProgress: the progress line counts each
// uniquely resolved finding once under ledger replay semantics, states the
// historical approvals separately from the current candidate's verification
// status, never infers the current candidate is approved from historical
// totals, and never lets a bare tracker id be the only information —
// finding titles travel with the ids and the impact detail.
func TestHaltSummaryShowsResolvedProgress(t *testing.T) {
	t.Parallel()
	tr := &team{}
	tr.mu.Lock()
	tr.rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "round one",
			Findings: []p.Finding{
				{ID: "F1", Severity: p.SeverityBlocker, Title: "旧头边界缺口"},
				{ID: "F2", Severity: p.SeverityGap, Title: "缺基准测试"},
			}},
		{Round: 2, Decision: "changes", Message: "round two",
			Findings: []p.Finding{
				{ID: "F1", Severity: p.SeverityBlocker, Title: "旧头边界缺口", Status: p.StatusResolved, Basis: "边界已修并回归"},
				// F1 resolved in the very round that reopens F2 and adds F3:
				// the ledger counts F1 resolved exactly once.
				{ID: "F2", Severity: p.SeverityGap, Title: "缺基准测试"},
				{ID: "F3", Severity: p.SeverityBlocker, Title: "checks 故障回退缺口"},
			}},
	}
	tr.mu.Unlock()
	s := tr.haltSummary(&haltReason{kind: "reviews", detail: "连续 4 轮正式评审未通过（上限 4）"})
	sections := haltSummarySections(s)
	if want := "已有 2 轮正式评审（历史通过 0 轮）；累计 1 项发现已解决或被推翻，当前仍有 2 项未解阻塞；最近一次正式结论是第 2 轮「要求修改」，属历史轮次记录；仅凭这些记录无法确认当前候选是否已获正式通过。"; sections["已通过进展"] != want {
		t.Fatalf("progress line disagrees with the ledger, want %q, got %q", want, sections["已通过进展"])
	}
	if want := "还有 2 项未解决"; !strings.HasPrefix(sections["未解阻塞"], want) {
		t.Fatalf("open count wrong, want prefix %q, got %q", want, sections["未解阻塞"])
	}
	for _, title := range []string{"缺基准测试", "checks 故障回退缺口"} {
		if !strings.Contains(sections["未解阻塞"], title) {
			t.Fatalf("open findings must carry plain-language titles, got %q", sections["未解阻塞"])
		}
	}

	// Resolving F2 and F3 with a later formal round flips the progress
	// line to the settled state; the historical approval counts once.
	tr.mu.Lock()
	tr.rounds = append(tr.rounds,
		p.Review{Round: 3, Decision: "changes", Message: "fixes landed",
			Findings: []p.Finding{
				{ID: "F2", Severity: p.SeverityGap, Title: "缺基准测试", Status: p.StatusResolved, Basis: "基准已补"},
				{ID: "F3", Severity: p.SeverityBlocker, Title: "checks 故障回退缺口", Status: p.StatusResolved, Basis: "回退已补"},
			}},
		p.Review{Round: 4, Decision: "approve", Message: "candidate passes"},
	)
	tr.mu.Unlock()
	s = tr.haltSummary(&haltReason{kind: "budget", detail: "工单活跃工作时长 4h0m0s 达到上限 4h0m0s（等待人工答复的时间不计入）"})
	sections = haltSummarySections(s)
	if want := "已有 4 轮正式评审（历史通过 1 轮）；累计 3 项发现已解决或被推翻，当前仍有 0 项未解阻塞；最近一次正式结论是第 4 轮「评审通过」，属历史轮次记录；仅凭这些记录无法确认当前候选是否已获正式通过。"; sections["已通过进展"] != want {
		t.Fatalf("settled progress disagrees with the ledger, want %q, got %q", want, sections["已通过进展"])
	}
	if !strings.Contains(s, "未解阻塞：暂无未解的正式阻塞发现") {
		t.Fatalf("no open findings must read plainly, got %s", s)
	}
}

// TestHaltSummaryRendersFindingImpact: the open-findings line renders
// title-first with each finding's own impact detail, each detail redacted
// and bounded independently — one oversized, credential-bearing detail
// must not leak secrets or crowd the other findings' readable titles or
// the numbered options out of the summary.
func TestHaltSummaryRendersFindingImpact(t *testing.T) {
	t.Parallel()
	tr := &team{}
	longDetail := "impact: " + strings.Repeat("x", 250) + " token: " + strings.Repeat("hunter2secret", 40) + " api_key abc123DEF456"
	tr.mu.Lock()
	tr.rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "review",
			Findings: []p.Finding{
				{ID: "F1", Severity: p.SeverityBlocker, Title: "旧头边界缺口", Detail: "影响：旧请求读到新配置"},
				{ID: "F2", Severity: p.SeverityBlocker, Title: "checks 故障回退缺口", Detail: longDetail},
				// A credential planted in the id or the title itself must be
				// redacted too, not only the detail.
				{ID: "F3 token " + strings.Repeat("hunter2secret", 30), Severity: p.SeverityBlocker,
					Title: "密钥泄露缺口 api_key abc123DEF456", Detail: "影响：环境变量可被读取"},
			}},
	}
	tr.mu.Unlock()
	s := tr.haltSummary(&haltReason{kind: "reviews", detail: "连续 4 轮正式评审未通过（上限 4）"})
	if strings.Contains(s, "hunter2secret") || strings.Contains(s, "abc123DEF456") {
		t.Fatalf("finding id, title or detail credentials must be redacted: %s", s)
	}
	sections := haltSummarySections(s)
	for _, want := range []string{"F1 旧头边界缺口", "影响：旧请求读到新配置", "F2 checks 故障回退缺口"} {
		if !strings.Contains(sections["未解阻塞"], want) {
			t.Fatalf("open findings must carry titles and impact title-first, want %q in %q", want, sections["未解阻塞"])
		}
	}
	if i := strings.LastIndex(s, "建议选项"); i < 0 || !strings.HasSuffix(s, "不会跳过任何审查。") {
		t.Fatalf("the options must stay intact at the end: %q", s)
	}
}

// TestHaltSummaryBlockerUsesFormalConclusion: the latest raw round may be a
// consult opinion or the Lead's invitation record, or a review of another
// object; the summary names its current blocker from the latest formal
// conclusion only, and never infers the current candidate is approved from
// a historical approval while the latest formal round demanded changes.
func TestHaltSummaryBlockerUsesFormalConclusion(t *testing.T) {
	t.Parallel()
	tr := &team{}
	tr.mu.Lock()
	tr.rounds = []p.Review{
		{Round: 1, Decision: "approve", Message: "historical approval"},
		{Round: 2, Decision: "changes", Message: "formal blocker: 旧头边界仍有缺口",
			Findings: []p.Finding{{ID: "F5", Severity: p.SeverityBlocker, Title: "旧头分隔符缺口"}}},
		{Round: 3, Kind: p.KindConsult, Decision: "wait", Message: "advisory consult on another candidate"},
		{Round: 4, Decision: p.DecisionInvite, Message: "invitation record"},
	}
	tr.mu.Unlock()
	s := tr.haltSummary(&haltReason{kind: "reviews", detail: "连续 4 轮正式评审未通过（上限 4）"})
	sections := haltSummarySections(s)
	if !strings.HasPrefix(sections["当前卡点"], "第 2 轮（要求修改）：formal blocker") {
		t.Fatalf("the current blocker must come from the latest formal conclusion, not the consult or invite record: %q", sections["当前卡点"])
	}
	if !strings.Contains(s, "当前卡点（最近一次正式评审结论，未绑定当前候选）：第 2 轮（要求修改）") {
		t.Fatalf("the blocker conclusion must be labelled as latest-formal-review context, not bound to the current candidate: %q", sections["当前卡点"])
	}
	if strings.Contains(sections["当前卡点"], "advisory consult") || strings.Contains(sections["当前卡点"], "invitation record") {
		t.Fatalf("consult or invite records must not read as the current blocker: %q", sections["当前卡点"])
	}
	if strings.Contains(sections["已通过进展"], "当前候选已获得正式通过结论") {
		t.Fatalf("a historical approval must not be inferred as the current candidate being approved: %q", sections["已通过进展"])
	}
	if !strings.Contains(sections["已通过进展"], "历史通过 1 轮") || !strings.Contains(sections["已通过进展"], "仅凭这些记录无法确认当前候选是否已获正式通过") {
		t.Fatalf("history and current status must be stated separately: %q", sections["已通过进展"])
	}
}

// TestHaltSummarySpecialistApprovalNotCurrentCandidate: a specialist
// approval (or a latest formal round that approves) is historical context
// only — the progress line must never read a gating approval back as the
// current candidate being approved, because the gate records bind no
// candidate identity that could be checked without I/O.
func TestHaltSummarySpecialistApprovalNotCurrentCandidate(t *testing.T) {
	t.Parallel()
	tr := &team{}
	tr.mu.Lock()
	tr.rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "round one",
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityBlocker, Title: "旧头边界缺口"}}},
		// A specialist approval of one declared scope: it gates its own
		// scope, never the whole candidate.
		{Round: 2, Decision: "approve", Kind: p.KindSpecialist, Scope: "安全", Message: "specialist scope passes"},
	}
	tr.mu.Unlock()
	s := tr.haltSummary(&haltReason{kind: "reviews", detail: "连续 4 轮正式评审未通过（上限 4）"})
	sections := haltSummarySections(s)
	if strings.Contains(s, "当前候选已获得正式通过结论") || strings.Contains(s, "当前候选已获正式通过") {
		t.Fatalf("a specialist approval must not be read as the current candidate being approved: %s", s)
	}
	if !strings.Contains(sections["已通过进展"], "历史通过 1 轮") || !strings.Contains(sections["已通过进展"], "最近一次正式结论是第 2 轮「评审通过」，属历史轮次记录") {
		t.Fatalf("the specialist approval must be stated as historical context: %q", sections["已通过进展"])
	}
	if !strings.Contains(sections["已通过进展"], "仅凭这些记录无法确认当前候选是否已获正式通过") {
		t.Fatalf("the progress line must say the current candidate's approval cannot be established from records alone: %q", sections["已通过进展"])
	}
}
