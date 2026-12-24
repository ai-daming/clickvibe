package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func toolDescription(t *testing.T, role, name string) string {
	t.Helper()
	for _, d := range toolsFor(role, false, false) {
		if d.Name == name {
			return d.Description
		}
	}
	t.Fatalf("%s is not offered to role %s", name, role)
	return ""
}

// TestReviewerEnvironmentBoundaryPrompt keeps the Reviewer's gap/wait
// boundary aligned with the default no-real-device premise: only evidence
// the current Runner or an authorized environment can supply is a blocking
// gap, and post-deployment verification is recorded as residual risk.
func TestReviewerEnvironmentBoundaryPrompt(t *testing.T) {
	t.Parallel()
	text := memberInstructions(&team{}, &member{id: "review", role: "reviewer"})
	for _, want := range []string{
		"no real-device acceptance environment by default",
		"`gap` is missing evidence that prevents judgment and that the current Runner or an already-authorized environment could supply",
		"In-environment verification gaps that can still be closed",
		"post-deployment verification item",
		"residual risk",
		"not a blocking gap or wait",
		"never report unexecuted checks as passed",
		"allow approval and delivery",
		"pre-merge real-device testing and has provided a usable environment",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("reviewer prompt missing %q", want)
		}
	}
	for _, banned := range []string{
		"missing evidence or environment conditions",
		"gap` for missing evidence or environment conditions",
	} {
		if strings.Contains(reviewerSpec, banned) {
			t.Errorf("reviewer spec still contains contradictory wording %q", banned)
		}
	}
	for _, tc := range []struct{ name, nonBlocking string }{
		{"cv_approve", "allow approval and delivery"},
		{"cv_changes", "do not let them block approval or delivery"},
		{"cv_wait", "do not block delivery"},
	} {
		desc := toolDescription(t, "reviewer", tc.name)
		for _, want := range []string{
			"current Runner",
			"post-deployment",
			"residual risk",
			tc.nonBlocking,
			"exception: the user explicitly required pre-merge real-device testing and provided a usable environment",
		} {
			if !strings.Contains(desc, want) {
				t.Errorf("%s description missing %q: %s", tc.name, want, desc)
			}
		}
		if !strings.Contains(strings.ToLower(desc), "unexecuted") || !strings.Contains(desc, "passed") {
			t.Errorf("%s description must forbid reporting unexecuted checks as passed", tc.name)
		}
	}
	if desc := toolDescription(t, "reviewer", "cv_changes"); strings.Contains(desc, "gap for what you could not judge") {
		t.Fatalf("cv_changes keeps the contradictory gap wording: %s", desc)
	}
	for _, d := range toolsFor("reviewer", false, false) {
		if d.Name == "cv_changes" && !strings.Contains(string(d.Schema), "only missing evidence the current Runner or an authorized environment could supply") {
			t.Fatalf("finding severity schema leaves gap ambiguous: %s", d.Schema)
		}
	}
}

// TestLeadUserFacingCommunicationPrompt pins the Lead's user-facing
// language and option contract: business terms without internal IDs, SHAs
// or infrastructure jargon; no default request for real-device test
// infrastructure; and actionable options including ship-now/verify-after-
// deployment when an external environment boundary needs human judgment.
func TestLeadUserFacingCommunicationPrompt(t *testing.T) {
	t.Parallel()
	text := memberInstructions(&team{}, &member{id: "lead", role: "lead"})
	for _, want := range []string{
		"plain business language",
		"internal review IDs (such as F3/F6)",
		"commit SHAs",
		"low-level infrastructure terms",
		"do not ask the user for a real-device acceptance environment, test endpoints, or external credentials by default",
		"1–3 concise options",
		"recommendation",
		"trade-offs and risks",
		"ship on existing automated verification and verify after deployment",
		"pre-merge real-device testing and has provided a usable environment",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("lead prompt missing %q", want)
		}
	}
	needs := toolDescription(t, "lead", "cv_needs_input")
	for _, want := range []string{
		"plain business language",
		"internal review IDs (such as F3/F6)",
		"commit SHAs",
		"low-level infrastructure terms",
		"real-device acceptance environment or test endpoints by default",
		"1–3 actionable options",
		"recommendation",
		"risks and trade-offs",
		"ship on existing automated verification and verify after deployment",
	} {
		if !strings.Contains(needs, want) {
			t.Errorf("cv_needs_input description missing %q: %s", want, needs)
		}
	}
	comment := toolDescription(t, "lead", "cv_comment")
	for _, want := range []string{
		"plain business language",
		"internal review IDs (such as F3/F6)",
		"commit SHAs",
		"low-level infrastructure terms",
		"real-device acceptance environment or test endpoints by default",
	} {
		if !strings.Contains(comment, want) {
			t.Errorf("cv_comment description missing %q: %s", want, comment)
		}
	}
}

// TestStandaloneTeamDesignPolicy keeps the design document aligned with the
// role prompts and tool descriptions so no contradictory environment-wait or
// user-question wording remains.
func TestStandaloneTeamDesignPolicy(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "design", "standalone-team.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for _, want := range []string{
		"默认没有真机验收环境",
		"本环境可补齐的验证缺口仍须补齐并阻塞交付",
		"部署后核验",
		"残余风险",
		"不得把未执行项写成已通过",
		"不默认向用户索要真机验收环境、测试端点或外部凭据",
		"内部审查编号",
		"commit SHA",
		"底层基础设施术语",
		"1–3 个",
		"按现有自动化验证直接出厂、部署后实测",
		"gap（当前 Runner 或已授权环境内可补齐的缺失证据）",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("standalone-team.md missing %q", want)
		}
	}
	for _, banned := range []string{
		"缺少外部条件时 `cv_wait`",
		"说明缺少的外部条件",
	} {
		if strings.Contains(doc, banned) {
			t.Errorf("standalone-team.md still contains contradictory wording %q", banned)
		}
	}
}
