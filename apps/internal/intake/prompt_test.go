package intake

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The prepared tool result must carry the same default acceptance-environment
// rule as docs/issue-contract.md, so drafts do not turn post-deployment
// real-machine checks into pre-merge blockers or report skipped checks as
// passed.
func TestPromptDefaultAcceptanceEnvironment(t *testing.T) {
	raw := buildPreparePrompt("demo", nil, nil, "", nil, issueContract)
	for _, want := range []string{
		"no real-machine acceptance environment by default",
		"PR gate requires only objective evidence that can be self-verified in this environment or CI",
		"post-deployment verification",
		"not as a precondition blocking PR submission",
		"post-deployment verification and residual risk, never as passed",
		"user explicitly requires pre-merge real-machine testing and has provided a usable environment",
		"Verification gaps that the authorized environment can close",
		"do not use the default premise to skip them",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("prepare prompt missing default acceptance environment rule %q", want)
		}
	}
}

func TestDiscussPromptCarriesConfirmedHistoryAndCurrentMessageOnly(t *testing.T) {
	atts := []Attachment{{Name: "shot", Ref: "repo://b/shot"}}
	hist := []message{
		{Role: "user", Text: "上一轮确认过：只交付结果，不引入新依赖", Attachments: []Attachment{{Name: "log", Ref: "repo://a/log"}}},
		{Role: "assistant", Text: "缺少信息\n请补充截图"},
	}
	cur := message{Role: "user", Text: "第三轮消息", Attachments: atts}
	raw := buildDiscussPrompt("demo", hist, &cur)
	if !strings.HasPrefix(raw, modelInstructions) {
		t.Fatalf("prompt must start with standing instructions")
	}
	if json.Valid([]byte(raw)) {
		t.Fatalf("prompt must be readable Markdown, got JSON: %s", raw)
	}
	for _, want := range []string{"demo", "repo://a/log", "上一轮确认过：只交付结果，不引入新依赖", "缺少信息\n> 请补充截图", "第三轮消息", "repo://b/shot"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("discuss prompt missing %q: %s", want, raw)
		}
	}
	for _, p := range [][2]string{{"User:", "上一轮确认过：只交付结果，不引入新依赖"}, {"Assistant:", "缺少信息"}, {"User:", "第三轮消息"}} {
		if !strings.Contains(raw, p[0]+"\n> "+p[1]) {
			t.Fatalf("history must pair role with its own message: %s", raw)
		}
	}
	if strings.Contains(raw, "\n缺少信息") || strings.Contains(raw, "\n请补充截图") {
		t.Fatalf("history lines must not leak unquoted: %s", raw)
	}
	if strings.Count(raw, "第三轮消息") != 1 || strings.Count(raw, "repo://b/shot") != 1 {
		t.Fatalf("current message and attachment must appear exactly once: %s", raw)
	}
	for _, forbidden := range []string{
		issueContract,
		"# Issue Drafting Notes",
		"When drafting an issue, only the outcomes confirmed",
		"## Open Issues",
		"### Issue ",
		"关联 Issue",
		"当前项目没有开放工单",
	} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("discuss prompt must not carry issue facts or drafting notes %q: %s", forbidden, raw)
		}
	}
}

func TestPreparePromptCarriesContractNotesAndOpenIssuesOnly(t *testing.T) {
	items := []protocol.Item{
		{Issue: protocol.Issue{ID: "d1", Title: "已关闭工单", Body: "无关内容", Closed: true}},
		{Issue: protocol.Issue{ID: "d2", Title: "仍然开放", Body: strings.Repeat("x", 300) + "TAILTAIL", Labels: []string{"bug", "p0"}}, Status: "available", Detail: "运行中详情", PR: protocol.PR{URL: "https://example/pr/2", Head: "candidate-head"}},
		{Issue: protocol.Issue{ID: "d3", Title: "多行工单", Body: "第一行\n第二行"}},
	}
	raw := buildPreparePrompt(
		"project-only-marker",
		items,
		[]message{{Role: "user", Text: "history-only-marker"}},
		"current-only-marker",
		[]Attachment{{Name: "a", Ref: "repo://current-only"}},
		issueContract,
	)
	for _, want := range []string{
		issueContract,
		"# Issue Drafting Notes",
		"When drafting an issue, only the outcomes confirmed",
		"# Open Issues",
		"### Issue d2",
		"仍然开放",
		"bug, p0",
		strings.Repeat("x", 300) + "…",
		"运行中详情",
		"https://example/pr/2 candidate candidate-head",
		"### Issue d3",
		"多行工单",
		"\n> 第一行\n> 第二行",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("prepare prompt missing %q: %s", want, raw)
		}
	}
	for _, forbidden := range []string{
		"project-only-marker",
		"history-only-marker",
		"current-only-marker",
		"repo://current-only",
		"You are a requirements discussion partner",
		"# Context",
		"## Project",
		"## Recent Conversation",
		"## Current Message",
		"已关闭工单",
		"TAILTAIL",
		"\n第一行",
	} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("prepare prompt must not carry %q: %s", forbidden, raw)
		}
	}
	empty := buildPreparePrompt("demo", nil, nil, "", nil, "契约内容")
	if !strings.Contains(empty, "当前项目没有开放工单") || !strings.Contains(empty, "契约内容") {
		t.Fatalf("prepare prompt with no open issues must say so: %s", empty)
	}
}

func TestDiscussPromptMessageClipping(t *testing.T) {
	var hist []message
	for i := 0; i < 26; i++ {
		hist = append(hist, message{Role: "user", Text: "历史消息-" + string(rune('a'+i))})
	}
	long := strings.Repeat("史", 2500) + "\n尾行"
	hist = append(hist, message{Role: "user", Text: long, Attachments: []Attachment{{Name: "f", Ref: "repo://f"}}})
	cur := strings.Repeat("当", 2500)
	curMsg := message{Role: "user", Text: cur}
	raw := buildDiscussPrompt("demo", hist, &curMsg)
	// The window/recovery layer owns which turns render; the renderer keeps
	// every turn it is given, clipped per message.
	if !strings.Contains(raw, "历史消息-a") {
		t.Fatalf("all provided history must render: %s", raw)
	}
	if strings.Count(raw, "历史消息-") != 26 {
		t.Fatalf("history must keep every provided turn: %d", strings.Count(raw, "历史消息-"))
	}
	if strings.Contains(raw, strings.Repeat("史", 2001)) || strings.Contains(raw, "尾行") {
		t.Fatalf("history must be clipped to 2000 runes with tail line gone: %s", raw)
	}
	if !strings.Contains(raw, strings.Repeat("史", 2000)+"…") || !strings.Contains(raw, "repo://f") {
		t.Fatalf("clipped history must keep ellipsis and attachment: %s", raw)
	}
	if strings.Count(raw, cur) != 1 {
		t.Fatalf("current message over 2000 runes must be kept whole and once: %s", raw)
	}
}

// TestPromptFeatureToggleContract (#1000) keeps the no-unrequested-switches
// rule present in the contract the Intake model must load before drafting:
// no feature flags or default-off configuration without an explicit
// request, Expand-Contract first for split compatibility, user consent to
// introduce temporary transition protection with downstream removal and
// default-on acceptance, and default-configuration effectiveness for new
// features.
func TestPromptFeatureToggleContract(t *testing.T) {
	raw := buildPreparePrompt("demo", nil, nil, "", nil, issueContract)
	for _, want := range []string{
		"must not introduce feature flags, gradual-release toggles, environment variables, CLI flags, or default-off configuration the user did not explicitly request",
		"prefer Expand-Contract",
		"when a preceding item genuinely needs temporary transition protection and the user approves introducing it",
		"never by a default-off product configuration",
		"take effect under the default configuration",
		"fixtures that manually enable a switch",
		"a default-off admin login",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("prepare prompt missing feature-toggle contract rule %q", want)
		}
	}
	for _, want := range []string{
		"prefers Expand-Contract without runtime switches",
		"requires the proposer's explicit consent to introduce",
		"remove it and accept the default-on behavior",
		"unrequested feature toggles, environment variables, CLI flags, or default-off configuration are never written into bodies",
	} {
		if !strings.Contains(modelInstructions, want) {
			t.Fatalf("model instructions missing split toggle rule %q", want)
		}
	}
}
