package team

import (
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestIntegratedWorkStillNeedsReview(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/integrated"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"create file"}]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"no other changes needed"}}`,
		`{"name":"cv_review","arguments":{}}`})
	worker := fakeModel(t, dir, "worker", "echo new > file", []string{`{"name":"cv_done","arguments":{"summary":"ready"}}`})
	reviewer := fakeModel(t, dir, "review", "", []string{`{"name":"cv_approve","arguments":{"summary":"approved"}}`})
	result, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer}, dir, &memSink{repo: repo})
	if e != nil || result.Status != "ready" || result.Review.Head != result.Head {
		t.Fatal(result, e)
	}
}
