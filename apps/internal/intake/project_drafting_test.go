package intake

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

func TestProjectDrafting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
		fail  bool
	}{
		{"project", map[string]string{"AGENTS.md": "Use [form](docs/defect.md) and [rules](docs/domain.md)", "docs/defect.md": "## Report a defect", "docs/domain.md": "Only the owning tenant can view invoices.", ".github/ISSUE_TEMPLATE/bug.yml": "name: Bug", ".github/ISSUE_TEMPLATE/config.yml": "contact_links: []"}, []string{"## Report a defect", "owning tenant", "name: Bug"}, false},
		{"stale link", map[string]string{"AGENTS.md": "See [archive](docs/old.md)", "ISSUE_TEMPLATE.md": "## Business event"}, []string{"## Business event", "docs/old.md"}, false},
		{"local", map[string]string{"docs/ISSUE_TEMPLATE/change.md": "## Local change", "docs/domain/README.md": "Ownership"}, []string{"## Local change", "Ownership"}, false},
		{"fallback", map[string]string{"docs/architecture/README.md": "Tenant rules"}, []string{"Tenant rules", "Given <context>"}, false},
		{"failed", nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, url := newIssueTestBackend(t, "demo")
			b.setSource(tc.files)
			b.setFailSource(tc.fail)
			a := newIssueAccess(t.Context(), "demo", intakeapi.NewClient(url, issueTestToken, "scope"), nil)
			got, err := a.prepare()
			if tc.fail {
				if err == nil || a.snapshot() != nil {
					t.Fatal("failed lookup allowed filing")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range append(tc.want, "Draft an Issue for the target project") {
				if !strings.Contains(got, v) {
					t.Errorf("missing %q", v)
				}
			}
			if strings.Contains(got, "## 5. Close") || strings.Contains(got, "contact_links:") || tc.name == "project" && strings.Contains(got, "Given <context>") {
				t.Fatal("unexpected global contract, fallback or config")
			}
		})
	}
}

func TestRequestedHoldUsesDeskEvenForOne(t *testing.T) {
	b, url := newIssueTestBackend(t, "demo")
	item := scopeWorkbenchItem("", "")
	item = strings.TrimSuffix(item, "}") + `,"keep_ignored":true}`
	script := issueTestToolScript(t, []issueTestTool{{name: "cv_prepare_issue", args: "{}"}, {name: "cv_create_issue", args: scopeItemArgs(item)}}, "已提交")
	resp := issueTestPostOK(t, issueTestHandler(t, url, script), issueTestToken, startRequest("hold"))
	if len(b.createLog()) != 0 || resp.ProposalScope == nil || !resp.ProposalScope.Items[0].KeepIgnored {
		t.Fatalf("hold lost: %+v", resp)
	}
}
