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
// carries the blocker, the attempts, the open findings and the options.

func haltSummarySections(s string) map[string]string {
	out := map[string]string{}
	for _, section := range []string{"触发原因", "当前卡点", "未解阻塞", "已尝试路径", "建议选项"} {
		if i := strings.Index(s, section+"："); i >= 0 {
			rest := s[i+len(section)+len("："):]
			if j := strings.IndexAny(rest, "\n"); j >= 0 {
				rest = rest[:j]
			}
			out[section] = rest
		}
	}
	return out
}

// TestHaltSummarySanitizesMaliciousConclusion: a huge conclusion full of
// credential-shaped text is redacted, cut on its own section bound, and the
// suggested options still reach the human intact.
func TestHaltSummarySanitizesMaliciousConclusion(t *testing.T) {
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
	for _, name := range []string{"触发原因", "当前卡点", "未解阻塞", "已尝试路径", "建议选项"} {
		if sections[name] == "" {
			t.Fatalf("section %s must survive an oversized conclusion: %s", name, s)
		}
	}
	if !strings.Contains(sections["建议选项"], "回复后工单会重新领取") {
		t.Fatalf("the options must stay intact: %q", sections["建议选项"])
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
	tr := &team{}
	s := tr.haltSummary(&haltReason{kind: "budget", detail: "工单活跃工作时长 4h0m0s 达到上限 4h0m0s（等待人工答复的时间不计入）"})
	for _, want := range []string{
		"工单已触发硬熔断",
		"触发原因：工单活跃工作时长",
		"当前卡点：尚无正式评审记录",
		"未解阻塞：暂无未解的正式阻塞发现",
		"已尝试路径：本工单还没有正式评审轮次",
		"建议选项：回复后工单会重新领取",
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
	if strings.Contains(s, "授权按现候选交付") {
		t.Fatalf("a reset halt suggests design options, not delivery over the reset: %s", s)
	}
}
