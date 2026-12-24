package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReviewObjectBindingPrompt keeps the reviewer prompts aligned with #872:
// the program binds a known review object and its archived digest, so an
// object-bound invitation is answered without repeating the bound fields,
// while a whole-candidate review can still explicitly limit its conclusion to
// one shared archived report by naming that report alone.
func TestReviewObjectBindingPrompt(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"In a review bound to an archived material, the program already binds its name and content digest",
		"without repeating the object name or a digest",
		"name that archived report with `object` (the archive name only",
		"the program resolves and records its content digest",
		"approving a partial object never approves or publishes the full candidate",
	} {
		if !strings.Contains(reviewerSpec, want) {
			t.Errorf("reviewer_default.md missing %q", want)
		}
	}
	for _, banned := range []string{
		"name it with `object` so the system binds its content digest",
	} {
		if strings.Contains(reviewerSpec, banned) {
			t.Errorf("reviewer_default.md still contains contradictory wording %q", banned)
		}
	}

	bound := reviewerBrief("lead brief", reviewerSlot{}, "design.md", "abc123")
	for _, want := range []string{
		"Review object: design.md (content digest abc123)",
		"without naming an object or digest",
		"judge only this material",
		"never approves or publishes the full candidate",
		"cv_team",
	} {
		if !strings.Contains(bound, want) {
			t.Errorf("bound-object brief missing %q:\n%s", want, bound)
		}
	}
	if strings.Contains(bound, "through the object argument") {
		t.Errorf("bound-object brief still asks the reviewer to repeat the object:\n%s", bound)
	}

	whole := reviewerBrief("lead brief", reviewerSlot{}, "", "")
	for _, want := range []string{
		"whole candidate by default",
		"name that report's archive name in `object`",
		"resolves and records its content digest",
		"never approves or publishes the full candidate",
	} {
		if !strings.Contains(whole, want) {
			t.Errorf("whole-candidate brief missing %q:\n%s", want, whole)
		}
	}
}

// TestReviewObjectBindingDesignDocs keeps the design document and the team
// README aligned with the program-bound object contract and its failure
// paths.
func TestReviewObjectBindingDesignDocs(t *testing.T) {
	t.Parallel()
	squash := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "design", "standalone-team.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := squash(string(raw))
	for _, want := range []string{
		"指定材料邀请在邀请时由程序绑定材料名和归档内容摘要",
		"Reviewer 的正式结论无需重填已绑定字段",
		"不能在交接到入库之间静默换成同名新版本",
		"整单邀请默认审整份候选",
		"明确只认可一份共享报告时可仅用 `object` 填归档名",
		"归档缺失、内容变化或旧客户端显式提交错名、错摘要时明确拒绝，不登记错误批准",
		"局部对象的通过不等于完整候选的批准，也不能据以发布整份候选",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("standalone-team.md missing %q", want)
		}
	}
	for _, banned := range []string{
		"用 `object` 指名并用归档内容摘要绑定版本",
	} {
		if strings.Contains(doc, banned) {
			t.Errorf("standalone-team.md still contains contradictory wording %q", banned)
		}
	}

	readmeRaw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := squash(string(readmeRaw))
	for _, want := range []string{
		"the program locks the object name and its archived content digest into the invitation",
		"without repeating the bound name or digest",
		"explicitly limit its conclusion to one shared archived report by naming it with `object`",
		"stale or conflicting explicit legacy digests are refused",
	} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.md missing %q", want)
		}
	}
	for _, banned := range []string{
		"every formal handoff in that review must name the bound object",
	} {
		if strings.Contains(readme, banned) {
			t.Errorf("README.md still contains contradictory wording %q", banned)
		}
	}
}
