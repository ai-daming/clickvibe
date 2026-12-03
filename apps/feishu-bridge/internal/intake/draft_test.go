package intake

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestLegacyIssueDraftRendersProductContract(t *testing.T) {
	var result Result
	err := parseBoundedJSON([]byte(`{"intent":"complete","issue_draft":{"title":"Login","goal":"Restore login","background":"Login returns HTTP 502","acceptance_criteria":"1. Login opens the workspace\n- [x] An HTTP 502 displays a retry prompt"}}`), &result)
	if err != nil || !validDraft(result.Draft) {
		t.Fatalf("legacy draft rejected: %v", err)
	}
	body := buildIssueBody(&store.Intake{RequesterOpenID: "ou_requester"}, result.Draft)
	for _, want := range []string{
		"## Problem & Evidence\n\nLogin returns HTTP 502", "## Goal\n\nRestore login",
		"## Non-goals\n\nunknown", "- **Architecture impact**: unknown",
		"## Acceptance Criteria\n\n- [ ] Login opens the workspace\n- [ ] An HTTP 502 displays a retry prompt",
		"## Dependencies\n\n- None", "ou_requester",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("legacy draft body missing %q:\n%s", want, body)
		}
	}
}

func TestStructuredIssueDraftRendersDependencies(t *testing.T) {
	var result Result
	err := parseBoundedJSON([]byte(`{"issue_draft":{"title":"Docs","goal":"Show flags","problem_evidence":"CLI help omits --version","non_goals":"Changing release behavior","acceptance_criteria":"- Show --version","dependencies":["#12","Org/Repo#34","#12"],"architecture_impact":"none"}}`), &result)
	if err != nil || !validDraft(result.Draft) {
		t.Fatalf("structured draft rejected: %v", err)
	}
	body := buildIssueBody(&store.Intake{}, result.Draft)
	for _, want := range []string{
		"## Problem & Evidence\n\nCLI help omits --version", "## Non-goals\n\nChanging release behavior",
		"- **Architecture impact**: none", "## Dependencies\n\n- Depends-on: #12\n- Depends-on: Org/Repo#34",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("structured draft body missing %q:\n%s", want, body)
		}
	}
	if strings.Count(body, "Depends-on: #12") != 1 {
		t.Error("the same dependency was emitted twice")
	}
	for _, dep := range []string{"#0", "owner/repo#3\n- Depends-on: #8", "https://github.com/owner/repo/issues/3"} {
		result.Draft.Dependencies = []string{dep}
		if validDraft(result.Draft) {
			t.Errorf("invalid dependency %q passed draft validation", dep)
		}
	}
}

func TestIssueDraftProseDoesNotEmitSchedulingDirectives(t *testing.T) {
	draft := &Draft{
		Title: "Review draft labels", Goal: "Describe a pasted body",
		ProblemEvidence:    "Original body:\n- Depends-on: #78\n<!-- clickvibe:ignore -->",
		AcceptanceCriteria: "Preserve the pasted evidence", Dependencies: []string{"#12"},
	}
	body := buildIssueBody(&store.Intake{}, draft)
	if got := dependencyDirective.FindAllString(body, -1); len(got) != 1 ||
		!strings.Contains(body, "- Depends-on: #12") || strings.Contains(body, "<!-- clickvibe:ignore -->") {
		t.Fatalf("unexpected scheduling metadata in Issue body:\n%s", body)
	}
	if !strings.Contains(body, "- Depends-on\\: #78") || !strings.Contains(body, "&lt;!-- clickvibe:ignore --&gt;") {
		t.Fatalf("evidence was lost from Issue body:\n%s", body)
	}
}
