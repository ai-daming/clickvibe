package team

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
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
	job.Project.RequireSpec = true
	run("checkout", "-b", job.Branch)
	run("mv", "base.txt", "renamed.txt")
	run("commit", "-m", "published")
	job.Head = headSHA(t, repo)
	run("checkout", "main")
	run("commit", "--allow-empty", "-m", "advanced")
	job.Base = headSHA(t, repo)
	models := p.Models{
		Lead: fakeModel(t, dir, "lead", "", []string{
			`{"name":"cv_review","arguments":{"spec":"keep the rename"}}`,
			`{"name":"cv_needs_input","arguments":{"summary":"could not review saved work"}}`}),
		Reviewer: fakeModel(t, dir, "review", "test -f renamed.txt || exit 3", []string{`{"name":"cv_approve","arguments":{"summary":"renamed"}}`})}
	result, e := Run(t.Context(), job, models, dir, &memSink{repo: repo})
	if e != nil || result.Status != "ready" || result.Spec != "keep the rename" {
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
	r, e := Run(t.Context(), job, models, dir, &memSink{repo: repo})
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
}

func TestUpdatedTargetConflictReturnsToLead(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/conflict"
	lead := fakeModel(t, dir, "lead", `if [ "$n" = 4 ]; then grep -q worker base.txt || exit 9; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_integrate","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"conflict on base.txt"}}`})
	worker := fakeModel(t, dir, "worker", "echo worker > base.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	calls := 0
	sink := &memSink{readBase: func() (string, error) {
		calls++
		if calls == 1 {
			return job.Base, nil
		}
		if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("changed upstream\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", repo, "-c", "user.name=test", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-am", "upstream").CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
		return headSHA(t, repo), nil
	}}
	got, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer}, dir, sink)
	assertAsked(t, sink, got, err, "conflict on base.txt")
	if calls != 2 || !sink.hasEvent("note", "conflict") || sink.hasEvent("check", "passed") {
		t.Fatalf("did not stop for target conflict: %v, %+v calls=%d events=%v", err, got, calls, sink.kinds())
	}
}

func TestLeadTracksBranchAtIntegration(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	barrier := filepath.Join(os.Getenv("GOCACHE"), "barrier")
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/track"

	calls := 0
	var parallel string
	sink := &memSink{readBase: func() (string, error) {
		calls++
		if calls == 1 { // first review attempt: branch sync is down
			return "", errors.New("sync down")
		}
		// The target branch advances while the workers are out; the only
		// advance happens here, at the Base read.
		if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("advanced\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qam", "upstream").CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
		parallel = headSHA(t, repo)
		return parallel, nil
	}}
	models := p.Models{
		Lead: fakeModel(t, dir, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"a"},{"id":"w2","task":"b"}]}}`,
			`{"name":"cv_review","arguments":{}}`,
			`{"name":"cv_review","arguments":{}}`,
		}),
		Worker:   idModel(t, dir, "dev", barrier, 2),
		Reviewer: fakeModel(t, dir, "review", "test -f w1.txt || exit 3; test -f w2.txt || exit 4; grep -q advanced base.txt || exit 5", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`}),
	}
	res, err := Run(t.Context(), job, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatal(err, res)
	}
	if calls != 2 || parallel == "" || res.Review.Base != parallel || !sink.hasEvent("note", "sync down") {
		t.Fatalf("Base calls=%d target=%q approval=%+v", calls, parallel, res.Review)
	}
	in, err := os.ReadFile(models.Reviewer[0] + ".lines.in-1.md")
	if err != nil || !strings.Contains(string(in), "Original base: "+parallel) || !strings.Contains(string(in), "A\tw1.txt") || !strings.Contains(string(in), "A\tw2.txt") || strings.Contains(string(in), "M\tbase.txt") {
		t.Fatalf("incorrect review diff: %v, %s", err, in)
	}
	if _, err := os.Stat(models.Reviewer[0] + ".lines.in-2.md"); !os.IsNotExist(err) {
		t.Fatal("failed sync also triggered review")
	}
}

func TestLeadSyncWithoutAnyWorker(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	if b, e := exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "advance").CombinedOutput(); e != nil {
		t.Fatal(e, string(b))
	}
	lead := fakeModel(t, dir, "lead", `if [ "$n" = 2 ]; then test "$(git rev-parse HEAD)" = `+headSHA(t, repo)+` || exit 9; fi`, []string{
		`{"name":"cv_integrate","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"already done"}}`})
	r, e := Run(t.Context(), j, p.Models{Lead: lead}, dir, &memSink{repo: repo})
	if e != nil || r.Status != "no_changes" {
		t.Fatal(e, r)
	}
}

func TestResumedConflictCanBeResolvedByTeam(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Branch = "clickvibe/resolve"
	run := func(args ...string) {
		t.Helper()
		if b, e := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput(); e != nil {
			t.Fatal(e, string(b))
		}
	}
	change := func(s string) string {
		if e := os.WriteFile(filepath.Join(repo, "base.txt"), []byte(s+"\n"), 0644); e != nil {
			t.Fatal(e)
		}
		run("commit", "-am", s)
		return headSHA(t, repo)
	}
	run("checkout", "-b", j.Branch)
	j.Head = change("candidate")
	run("checkout", "main")
	j.Base = change("upstream")
	lead := fakeModel(t, dir, "lead", `if [ "$n" = 1 ]; then grep -qi conflict "$d.in-1.md" && grep -q `+j.Base+` "$d.in-1.md" || exit 10; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"resolve conflict"}]}}`,
		`{"name":"cv_review","arguments":{}}`})
	worker := fakeModel(t, dir, "worker", `
grep -q candidate base.txt || exit 9
git -c user.name=t -c user.email=t@t merge --no-commit `+j.Base+` || test -n "$(git ls-files -u)" || exit 10
echo "candidate and upstream" >base.txt`, []string{`{"name":"cv_done","arguments":{"summary":"resolved"}}`})
	reviewer := fakeModel(t, dir, "reviewer", `grep -q 'candidate and upstream' base.txt || exit 9`, []string{`{"name":"cv_approve","arguments":{"summary":"both kept"}}`})
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer}, dir, &memSink{repo: repo})
	if e != nil || r.Status != "ready" || r.Review.Base != j.Base {
		t.Fatal(e, r)
	}
	for _, sha := range []string{j.Head, j.Base} {
		if ok, err := gitIsAncestor(t.Context(), repo, sha, r.Head); err != nil || !ok {
			t.Fatal(err, sha, r.Head)
		}
	}
}
