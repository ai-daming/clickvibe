package team

import (
	"os/exec"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestUpdatedBaseKeepsPublishedHistory(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false"}, args...)...)
		if b, e := c.CombinedOutput(); e != nil {
			t.Fatal(string(b), e)
		}
	}
	job := baseJob(repo)
	job.Branch = "clickvibe/published"
	run("checkout", "-b", job.Branch)
	run("mv", "base.txt", "renamed.txt")
	run("commit", "-m", "published")
	job.Head = headSHA(t, repo)
	run("checkout", "main")
	run("commit", "--allow-empty", "-m", "advanced")
	job.Base = headSHA(t, repo)
	models := p.Models{
		Lead:     fakeModel(t, dir, "lead", "", []string{`{"name":"cv_review","arguments":{}}`}),
		Reviewer: fakeModel(t, dir, "review", "test -f renamed.txt || exit 3", []string{`{"name":"cv_approve","arguments":{"summary":"renamed"}}`})}
	result, e := Run(t.Context(), job, models, dir, &memSink{})
	if e != nil || result.Status != "ready" {
		t.Fatal(e, result)
	}
	for _, sha := range []string{job.Base, job.Head} {
		if ok, err := gitIsAncestor(t.Context(), repo, sha, result.Head); err != nil || !ok {
			t.Fatal("non-fast-forward", sha, result.Head, err)
		}
	}
}
func TestLeadCannotDeclareOwnEditsComplete(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/lead"
	models := p.Models{
		Lead: fakeModel(t, dir, "lead", `if [ "$n" = 1 ];then echo direct > in_lead;fi`, []string{
			`{"name":"cv_no_changes","arguments":{"summary":"done"}}`,
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"write"}]}}`,
			`{"name":"cv_review","arguments":{}}`}),
		Worker:   fakeModel(t, dir, "dev", "echo file > in_worker", []string{`{"name":"cv_done","arguments":{"summary":"written"}}`}),
		Reviewer: fakeModel(t, dir, "reviewer", "test -f in_worker && test ! -f in_lead || exit 4", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})}
	r, e := Run(t.Context(), job, models, dir, &memSink{})
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
}
