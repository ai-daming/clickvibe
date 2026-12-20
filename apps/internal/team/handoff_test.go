package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestReassignKeepsUnintegratedWork(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/pending"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add first"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"docs","task":"intervening work"}]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["docs"]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"extend first"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"retry failed extension"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"wrong result"}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 1 ]; then
echo first > file
elif [ "$n" = 2 ]; then
echo docs > docs
elif [ "$n" = 3 ]; then
grep -q first file && grep -q docs docs || exit 13
echo incomplete >> file
exit 11
else
grep -q first file && grep -q docs docs || exit 14
echo second >> file
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"first edit"}}`,
		`{"name":"cv_done","arguments":{"summary":"added docs"}}`,
		"",
		`{"name":"cv_done","arguments":{"summary":"second edit"}}`,
	})
	review := fakeModel(t, dir, "review", "grep -q first file && grep -q second file || exit 14", []string{
		`{"name":"cv_approve","arguments":{"summary":"both edits"}}`,
	})
	sink := &memSink{repo: repo}
	got, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review}, dir, sink)
	if err != nil || got.Status != "ready" || !sink.hasEvent("failure", "exit status 11") {
		t.Fatal(got, err)
	}
	out, err := exec.Command("git", "-C", repo, "show", got.Head+":file").Output()
	if err != nil || string(out) != "first\nsecond\n" {
		t.Fatalf("worker lost prior edit: %q %v", string(out), err)
	}

	// The structured collaboration record distinguishes dev's three
	// delegations and attributes every result and interruption to the
	// exact round that produced it — no log wording needed.
	assertSessionMarker(t, sink, j.Claim)
	wantAssigns := []struct {
		to, task   string
		delegation int
	}{{"dev", "add first", 1}, {"docs", "intervening work", 1},
		{"dev", "extend first", 2}, {"dev", "retry failed extension", 3}}
	var assigns []p.Event
	for _, e := range eventsOfKind(t, sink, "assign") {
		if e.Agent != "lead" {
			t.Fatalf("assign event not the Lead's: %+v", e)
		}
		assigns = append(assigns, e)
	}
	if !slices.EqualFunc(assigns, wantAssigns, func(e p.Event, w struct {
		to, task   string
		delegation int
	}) bool {
		return e.To == w.to && e.Text == w.task && e.Delegation == w.delegation
	}) {
		t.Fatalf("assignment record wrong: %+v, want %+v", assigns, wantAssigns)
	}
	doneByDeleg := map[int][]string{}
	for _, e := range eventsOfKind(t, sink, "done") {
		if e.Agent == "dev" {
			doneByDeleg[e.Delegation] = e.Commits
		}
	}
	if len(doneByDeleg) != 2 || len(doneByDeleg[1]) == 0 || len(doneByDeleg[3]) == 0 {
		t.Fatalf("dev done events wrong: %+v", doneByDeleg)
	}
	var devFailure *p.Event
	for _, e := range eventsOfKind(t, sink, "failure") {
		if e.Agent == "dev" {
			e := e
			devFailure = &e
		}
	}
	if devFailure == nil || devFailure.Delegation != 2 {
		t.Fatalf("dev failure not attributed to delegation 2: %+v", devFailure)
	}
	// dev's newest round was adopted into the delivered candidate; its
	// earlier round was carried forward by the re-assignment, so its
	// delivered commit stays traceable into the final candidate by
	// ancestry, attributed to the round's own done record.
	devAdopted := 0
	for _, e := range eventsOfKind(t, sink, "adopt") {
		switch e.To {
		case "dev":
			devAdopted++
			if e.Delegation != 3 || e.Candidate != got.Head || !slices.Equal(e.Commits, doneByDeleg[e.Delegation]) {
				t.Fatalf("dev adoption wrong: %+v (delivered %s, commits %v)", e, got.Head, doneByDeleg[e.Delegation])
			}
		case "docs":
			if e.Delegation != 1 || e.Candidate == "" || e.Candidate == got.Head {
				t.Fatalf("docs adoption bound the wrong candidate: %+v (delivered %s)", e, got.Head)
			}
		default:
			t.Fatalf("unexpected adoption: %+v", e)
		}
	}
	if devAdopted != 1 {
		t.Fatalf("dev's newest round must be the traceable adoption: %d", devAdopted)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for _, d := range []int{1, 3} {
		for _, c := range doneByDeleg[d] {
			if ok, err := gitIsAncestor(ctx, repo, c, got.Head); err != nil || !ok {
				t.Fatalf("dev round %d commit %s is not traceable into the delivered candidate: %v", d, c, err)
			}
		}
	}
}

func TestLeadCanReviewSubsetBeforeAnotherWorkerEnds(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/early"
	marker := filepath.Join(os.Getenv("GOCACHE"), "release-slow")
	lead := fakeModel(t, dir, "lead", fmt.Sprintf(`if [ "$n" = 3 ]; then
  [ "$(git -C %q rev-parse refs/heads/clickvibe/early)" = "$(git -C %q rev-parse main)" ] || exit 24
  touch %q
fi`, repo, repo, marker), []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"slow","task":"slow"},{"id":"fast","task":"fast"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["fast"]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	review := fakeModel(t, dir, "review", `test -f fast.txt || exit 21
if [ "$n" = 1 ]; then test ! -e slow.txt || exit 22
else test -f slow.txt || exit 23
fi`, []string{
		`{"name":"cv_approve","arguments":{"summary":"fast only"}}`,
		`{"name":"cv_approve","arguments":{"summary":"everything checked"}}`,
	})
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{Lead: lead, Worker: slowFastWorker(t, dir, marker), Reviewer: review, MaxWorkers: 2}, dir, sink)
	if err != nil || r.Status != "ready" || !strings.Contains(r.Summary, "everything checked") || !sink.hasEvent("note", "fast only") {
		t.Fatalf("partial review did not hand back to Lead: %v %+v %v", err, r, sink.kinds())
	}
	for _, name := range []string{"fast", "slow"} {
		out, err := exec.Command("git", "-C", repo, "show", r.Head+":"+name+".txt").Output()
		if err != nil || string(out) != name+"\n" {
			t.Fatal(name, string(out), err)
		}
	}
}

func TestSubsetApprovalDoesNotDropCompletedWorker(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/completed"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"first","task":"feature"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"second","task":"docs"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["first"]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > "$n.txt"`, []string{
		`{"name":"cv_done","arguments":{"summary":"feature"}}`,
		`{"name":"cv_done","arguments":{"summary":"docs"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f 1.txt || exit 15
if [ "$n" = 1 ]; then test ! -e 2.txt || exit 16
else test -f 2.txt || exit 17
fi`, []string{
		`{"name":"cv_approve","arguments":{"summary":"feature only"}}`,
		`{"name":"cv_approve","arguments":{"summary":"both"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review}, dir, &memSink{repo: repo})
	if err != nil || r.Status != "ready" || r.Summary != "both" {
		t.Fatal(err, r)
	}
}

func TestLeadCanWithdrawCompletedAlternative(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/alternative"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"chosen","task":"feature"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"other","task":"alternative"}]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":[]}}`,
		`{"name":"cv_stop","arguments":{"to":"other","summary":"prefer the first implementation"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected incomplete work"}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > "$n.txt"`, []string{
		`{"name":"cv_done","arguments":{"summary":"first edit"}}`,
		`{"name":"cv_done","arguments":{"summary":"other edit"}}`,
	})
	review := fakeModel(t, dir, "review", "test -f 1.txt && test ! -e 2.txt || exit 9", []string{
		`{"name":"cv_approve","arguments":{"summary":"chosen implementation"}}`,
	})
	sink := &memSink{repo: repo}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review}, dir, sink)
	if err != nil || r.Status != "ready" || strings.Contains(r.Evidence, "other edit") || !strings.Contains(r.Evidence, "first edit") {
		t.Fatal(err, r)
	}
	// The withdrawal stays attributed to other's single delegation round,
	// and the delivered candidate binds the one adopted result.
	assertSessionMarker(t, sink, j.Claim)
	stops := eventsOfKind(t, sink, "stop")
	if len(stops) != 1 || stops[0].To != "other" || stops[0].Delegation != 1 {
		t.Fatalf("stop record wrong: %+v", stops)
	}
	adopts := eventsOfKind(t, sink, "adopt")
	if len(adopts) != 1 || adopts[0].To != "chosen" || adopts[0].Candidate != r.Head {
		t.Fatalf("adoption record wrong: %+v (delivered %s)", adopts, r.Head)
	}
}
