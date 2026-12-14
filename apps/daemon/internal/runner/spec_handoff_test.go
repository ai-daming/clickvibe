package runner

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestSpecHandoffSnapshot(t *testing.T) {
	current := issue.Issue{Title: "Board", Body: "Accept work labels"}
	job := store.SpecJob{Status: store.SpecAdmitted, Generation: 4, InputRevision: 3, Result: store.SpecResult{
		Status: store.SpecReady, BaseSHA: "base1", IssueDigest: store.SpecIssueDigest(current.Title, current.Body),
		Specification: "Check both entry points", Details: []byte(`{"evidence":[{"path":"board.tsx","fact":"Two callers"}],"private":"do not copy chat"}`),
	}}
	prompt, err := specHandoff(job, current, "base1")
	if err != nil || !strings.Contains(prompt, "Check both entry points") || !strings.Contains(prompt, "board.tsx") || strings.Contains(prompt, "do not copy chat") {
		t.Fatalf("handoff=%s err=%v", prompt, err)
	}
	advanced, err := specHandoff(job, current, "base2")
	if err != nil || !strings.Contains(advanced, "base2") || !strings.Contains(advanced, "base1") {
		t.Fatalf("baseline drift=%s err=%v", advanced, err)
	}
	current.Body = "changed scope"
	changed, err := specHandoff(job, current, "base2")
	if err != nil || strings.Contains(changed, "Check both entry points") || !strings.Contains(changed, "superseded") {
		t.Fatalf("drift=%s err=%v", changed, err)
	}
	job.Status = store.SpecQuestion
	if _, err := specHandoff(job, current, "base1"); err == nil {
		t.Fatal("pending result escaped admission")
	}
}

func TestSpecHandoffKeepsHumanCheckboxUpdates(t *testing.T) {
	before := "## Acceptance Criteria\n- [ ] can read the original"
	current := issue.Issue{Title: "Board", Body: strings.Replace(before, "[ ]", "[x]", 1)}
	job := store.SpecJob{Status: store.SpecAdmitted, Result: store.SpecResult{Status: store.SpecReady, BaseSHA: "base", IssueDigest: store.SpecIssueDigest(current.Title, before), Specification: "first evidence"}}
	prompt, err := specHandoff(job, current, "base")
	if err != nil || !strings.Contains(prompt, job.Result.Specification) {
		t.Fatalf("unrelated checkbox lost evidence: %s %v", prompt, err)
	}
}
