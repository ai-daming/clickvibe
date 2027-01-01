package intake

import (
	_ "embed"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

//go:embed issue-contract.md
var issueContract string

// The embedded contract is a copy of the repo contract. Run
// scripts/sync-embedded-protocols.sh from the repo root after editing
// docs/issue-contract.md.
func TestEmbeddedContractMatchesDocs(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "issue-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != issueContract {
		t.Fatal("apps/internal/intake/issue-contract.md is stale; run scripts/sync-embedded-protocols.sh")
	}
	// The prompt injects this contract for drafting; its dependency example
	// must be the standalone line the server parses.
	if !strings.Contains(issueContract, "Depends-on: #") {
		t.Fatal("contract must document the standalone Depends-on dependency line")
	}
	if strings.Contains(issueContract, "Blocked by") {
		t.Fatal("contract must not advertise the unparsed legacy format")
	}
	for _, want := range []string{
		"no physical acceptance environment by default",
		"PR delivery gates only require objective evidence that the current Runner, an authorized environment, or CI can establish by itself",
		"post-deployment verification",
		"is not a prerequisite blocking PR submission and merge",
		"must honestly list untested items, the post-deployment verification checklist, and residual risks",
		"explicitly requires on-device testing before merge and has provided a usable environment",
		"gaps that this environment can close",
	} {
		if !strings.Contains(issueContract, want) {
			t.Fatalf("contract missing default acceptance environment rule %q", want)
		}
	}
}

func TestIssueTemplatesShareDomainAndScenarioStructure(t *testing.T) {
	manual, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "ISSUE_TEMPLATE", "issue.md"))
	if err != nil {
		t.Fatal(err)
	}
	prepared := buildPreparePrompt("demo", nil, nil, "", nil, issueContract)
	_, section, ok := strings.Cut(prepared, "## 6. Standard Issue template")
	if !ok {
		t.Fatal("prepared issue contract missing standard template")
	}
	template, _, _ := strings.Cut(section, "\n```\n")
	heading := regexp.MustCompile("(?m)^## .+$")
	want := strings.Join(heading.FindAllString(template, -1), "\n")
	if !strings.Contains(want, "## Domain Model & Business Rules") {
		t.Error("missing domain section in prepared template")
	}
	if got := strings.Join(heading.FindAllString(string(manual), -1), "\n"); got != want {
		t.Errorf("GitHub headings differ from contract:\n%s\nwant:\n%s", got, want)
	}
	scenario := regexp.MustCompile(`(?m)^- \[ \] .*Given.*When.*Then`)
	for name, body := range map[string]string{"Intake": template, "GitHub": string(manual)} {
		_, ac, _ := strings.Cut(body, "## Acceptance Criteria")
		ac, _, _ = strings.Cut(ac, "\n## ")
		if !scenario.MatchString(ac) {
			t.Errorf("%s missing checkable Given/When/Then scenario", name)
		}
	}
}
