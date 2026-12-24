package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// reviewerToolNames lists every tool a Reviewer is offered in a formal
// session, so a specialist definition used by these tests keeps the full
// Reviewer toolset.
func reviewerToolNames() []string {
	var names []string
	for _, d := range toolsFor("reviewer", false, false) {
		names = append(names, d.Name)
	}
	return names
}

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
// gap, and post-deployment verification is recorded as residual risk. #878
// AC2: the complete rule is stated exactly once in one real reviewer
// request — in the role prompt, which default and custom reviewers alike
// always receive — and the three formal review tools carry only their own
// duty plus a short pointer, never the full rule again. The three
// situations stay distinguishable — the authorized environment's fillable
// evidence (blocking), deployment-only or unauthorized verification
// (non-blocking, honest checklist and residual risk), and the user's
// explicit pre-merge real-device requirement with a usable environment
// (normal gap/wait).
func TestReviewerEnvironmentBoundaryPrompt(t *testing.T) {
	const rule = reviewerEnvironmentBoundary
	text := memberInstructions(&team{}, &member{id: "review", role: "reviewer"})
	if n := strings.Count(text, rule); n != 1 {
		t.Errorf("reviewer prompt must state the environment boundary once, found %d", n)
	}
	for _, want := range []string{ // the three situations, each from the shared rule
		"no real-device acceptance environment by default",
		"only for missing evidence the current Runner or an already-authorized environment could supply",
		"in-environment verification gaps that can still be closed",
		"post-deployment verification item and residual risk",
		"not a blocking gap or wait",
		"never report unexecuted checks as passed",
		"allow approval and delivery",
		"pre-merge real-device testing and has provided a usable environment",
		"follows the normal gap and cv_wait rules",
	} {
		if !strings.Contains(rule, want) {
			t.Errorf("shared environment boundary missing %q", want)
		}
	}
	for _, banned := range []string{
		"ClickVibe has no real-device acceptance environment by default",
		"post-deployment verification item",
	} {
		if strings.Contains(reviewerSpec, banned) {
			t.Errorf("reviewer_default.md restates %q, which the role prompt already carries", banned)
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
	// Every formal review tool carries its own duty and a short pointer to
	// the role-instruction boundary — the full rule is never restated in a
	// tool description, so one request carries it once in total.
	for _, name := range []string{"cv_approve", "cv_changes", "cv_wait"} {
		desc := toolDescription(t, "reviewer", name)
		if strings.Contains(desc, rule) {
			t.Errorf("%s description must not restate the full environment boundary", name)
		}
		if !strings.Contains(desc, "environment boundary in your role instructions") {
			t.Errorf("%s description must point at the role-instruction boundary: %s", name, desc)
		}
		for _, restated := range []string{
			"no real-device acceptance environment by default",
			"post-deployment",
			"residual risk",
			"real devices",
			"pre-merge real-device",
		} {
			if strings.Contains(strings.ToLower(desc), restated) {
				t.Errorf("%s description restates %q outside the shared rule: %s", name, restated, desc)
			}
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
	// A custom reviewer whose bound definition replaces the default spec gets
	// the complete rule once from its role prompt, and the tool descriptions
	// independent of the spec still carry it.
	custom := &member{id: "sec", role: "reviewer", prof: &specialist{def: p.Specialist{ID: "secdef", Name: "Security", Prompt: "Review security your own way.", Tools: reviewerToolNames()}, version: "v1"}}
	in := memberInstructions(&team{}, custom)
	if strings.Count(in, rule) != 1 {
		t.Errorf("custom reviewer instructions must carry the boundary once: %d", strings.Count(in, rule))
	}
	if strings.Contains(in, reviewerSpec) || !strings.Contains(in, "Review security your own way.") {
		t.Errorf("the custom reviewer definition must replace the default spec entirely")
	}
	for _, role := range []string{"lead", "worker"} {
		if in := instructions(role, toolNames(toolsFor(role, false, false))); strings.Contains(in, rule) {
			t.Errorf("%s prompt must not repeat the reviewer environment boundary", role)
		}
	}
}

// TestLeadUserFacingCommunicationPrompt pins the Lead's user-facing
// language and option contract: business terms without internal IDs, SHAs
// or infrastructure jargon; no default request for real-device test
// infrastructure; and actionable options including ship-now/verify-after-
// deployment when an external environment boundary needs human judgment.
func TestLeadUserFacingCommunicationPrompt(t *testing.T) {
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

// TestHeavyExternalEnvironmentPrompt ensures the common prompt and default
// Reviewer spec both guide members to reuse local caches/browsers and avoid
// spending a turn downloading heavy external environments, while keeping the
// wording repository-agnostic and truthful about unexecuted checks.
func TestHeavyExternalEnvironmentPrompt(t *testing.T) {
	for _, role := range []string{"lead", "worker", "reviewer"} {
		text := memberInstructions(&team{}, &member{id: role, role: role})
		for _, want := range []string{
			"Reuse existing project dependencies, local caches, and preinstalled browsers or runtimes",
			"heavy external environment (such as browser binaries, databases, or container images)",
			"downloading and installing it on the fly",
			"record the environment gap and unverified scope honestly",
			"never report unexecuted checks as passed",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s prompt missing %q", role, want)
			}
		}
	}
	for _, want := range []string{
		"Reuse existing project dependencies, local caches, and preinstalled browsers or runtimes when verifying",
		"do not spend a review turn downloading and installing it on the fly",
		"record the environment gap and unverified scope honestly",
		"never report unexecuted checks as passed",
	} {
		if !strings.Contains(reviewerSpec, want) {
			t.Errorf("reviewer spec missing %q", want)
		}
	}
}

// TestStandaloneTeamDesignPolicy keeps the design document aligned with the
// role prompts and tool descriptions so no contradictory environment-wait or
// user-question wording remains.
func TestStandaloneTeamDesignPolicy(t *testing.T) {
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
