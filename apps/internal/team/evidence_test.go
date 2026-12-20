package team

import (
	"os"
	"strconv"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// reviewerInput reads the reviewer's n-th model input payload.
func reviewerInput(t *testing.T, script string, n int) string {
	t.Helper()
	b, err := os.ReadFile(script + ".lines.in-" + strconv.Itoa(n) + ".md")
	if err != nil {
		t.Fatalf("reviewer stdin %d missing: %v", n, err)
	}
	return string(b)
}

// promptLine returns the first payload line with the given prefix.
func promptLine(in, prefix string) string {
	for _, l := range strings.Split(in, "\n") {
		if s, ok := strings.CutPrefix(l, prefix); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// A reviewer must see: the Lead's cv_review summary, the actually-integrated
// worker results (annotated as worker-reported), the concrete check commands
// bound to the exact candidate version, and not results that were withdrawn
// or never integrated.
func TestReviewerContextCarriesAdoptedWorkChecksAndBrief(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/evidence"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"v1"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"alt","task":"alternative"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["dev"],"summary":"review dev first"}}`,
		`{"name":"cv_stop","arguments":{"to":"alt","summary":"prefer dev"}}`,
		`{"name":"cv_review","arguments":{"summary":"final review after withdrawal"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 1 ]; then echo v1 > dev.txt
else echo alt > alt.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"dev v1 done"}}`,
		`{"name":"cv_done","arguments":{"summary":"alt done"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f dev.txt || exit 21
if [ "$n" = 1 ]; then test ! -e alt.txt || exit 22
else test ! -e alt.txt || exit 23
fi`, []string{
		`{"name":"cv_approve","arguments":{"summary":"dev only"}}`,
		`{"name":"cv_approve","arguments":{"summary":"all good"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, &memSink{repo: repo})
	if err != nil || r.Status != "ready" || r.Summary != "all good" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in1 := reviewerInput(t, review[0], 1)
	in2 := reviewerInput(t, review[0], 2)
	if !strings.Contains(in1, "review dev first") {
		t.Fatalf("reviewer must see the lead cv_review summary: %s", in1)
	}
	for _, want := range []string{
		"final review after withdrawal",
		"dev v1 done",
		"Checks: passed",
		"check 0 (sh -c exit 0) passed",
		r.Head,
	} {
		if !strings.Contains(in2, want) {
			t.Fatalf("re-review input missing %q: %s", want, in2)
		}
	}
	if !strings.Contains(in2, "self-reported") {
		t.Fatalf("worker-reported summaries must be annotated as such: %s", in2)
	}
	if strings.Contains(in2, "alt done") {
		t.Fatalf("withdrawn result must not reach the reviewer as current: %s", in2)
	}
}

// A rework review must carry the previous reviewer finding, the adopted
// contribution from the earlier round and the new round's evidence.
func TestReworkReviewCarriesPreviousFindings(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/rework"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"v1"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"round one"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"fix per review"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"round two"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 1 ]; then echo v1 > file
else echo v2 >> file
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"v1 shipped"}}`,
		`{"name":"cv_done","arguments":{"summary":"v2 fixed"}}`,
	})
	review := fakeModel(t, dir, "review", "test -f file || exit 21", []string{
		`{"name":"cv_changes","arguments":{"summary":"check the edge case"}}`,
		`{"name":"cv_approve","arguments":{"summary":"fixed"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, &memSink{repo: repo})
	if err != nil || r.Status != "ready" || r.Summary != "fixed" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in2 := reviewerInput(t, review[0], 2)
	for _, want := range []string{
		"changes: check the edge case",
		"round two",
		"v1 shipped",
		"self-reported",
		"Checks: passed",
	} {
		if !strings.Contains(in2, want) {
			t.Fatalf("rework review input missing %q: %s", want, in2)
		}
	}
	if !strings.Contains(in2, r.Head) {
		t.Fatalf("checks detail must be bound to the reviewed candidate %s: %s", r.Head, in2)
	}
	in1 := reviewerInput(t, review[0], 1)
	if strings.Contains(in1, "changes: check the edge case") {
		t.Fatalf("first review must not see its own finding as previous: %s", in1)
	}
}

// Only adopted contributions that were explicitly or implicitly selected by
// the Lead, are ancestors of the exact reviewed candidate and were not
// withdrawn reach the reviewer and the final delivery — once each. A pending
// result with no commits is withdrawn by cv_stop too.
func TestEvidenceCarriesOnlySelectedUnwithdrawnWork(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/evidence-select"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"qa","task":"qa fix"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"alt","task":"alternative"}]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["qa"]}}`,
		`{"name":"cv_review","arguments":{"integrate":["qa"],"summary":"review qa explicitly"}}`,
		`{"name":"cv_stop","arguments":{"to":"alt","summary":"drop the alternative"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"idle","task":"check only"}]}}`,
		`{"name":"cv_stop","arguments":{"to":"idle","summary":"nothing to change"}}`,
		`{"name":"cv_review","arguments":{"summary":"final default review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 1 ]; then echo qa > qa.txt
elif [ "$n" = 2 ]; then echo alt > alt.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"qa done"}}`,
		`{"name":"cv_done","arguments":{"summary":"alt done"}}`,
		`{"name":"cv_done","arguments":{"summary":"nothing to change"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f qa.txt || exit 21
test ! -e alt.txt || exit 22`, []string{
		`{"name":"cv_changes","arguments":{"summary":"tighten the qa fix"}}`,
		`{"name":"cv_approve","arguments":{"summary":"qa only approved"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, &memSink{repo: repo})
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in1 := reviewerInput(t, review[0], 1)
	if !strings.Contains(in1, "qa done") {
		t.Fatalf("explicit cv_review integrate must surface the adopted qa result: %s", in1)
	}
	if strings.Contains(in1, "alt done") {
		t.Fatalf("an unselected result must not reach the reviewer: %s", in1)
	}
	in2 := reviewerInput(t, review[0], 2)
	if n := strings.Count(in2, "qa done"); n != 1 {
		t.Fatalf("adopted work must appear exactly once after cv_integrate then review, got %d: %s", n, in2)
	}
	for _, gone := range []string{"alt done", "nothing to change"} {
		if strings.Contains(in2, gone) {
			t.Fatalf("withdrawn result %q must not reach the reviewer: %s", gone, in2)
		}
	}
	if !strings.Contains(r.Evidence, "qa done") || strings.Contains(r.Evidence, "nothing to change") || strings.Contains(r.Evidence, "alt done") {
		t.Fatalf("final delivery evidence must carry only the selected, unwithdrawn work: %s", r.Evidence)
	}
}

// An integrated code change plus pure verification results must all reach
// the reviewer: qa verifies the current candidate (no file changes) and is
// listed once through an explicit and later a default review; stale verified
// the pre-change base and must never be presented as current evidence.
func TestEvidenceCarriesNoCodeVerification(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/no-code-evidence"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"stale","task":"verify the old base"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit code"}]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["dev"]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"qa","task":"verify the candidate"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["qa","stale"],"summary":"explicit review"}}`,
		`{"name":"cv_review","arguments":{"summary":"final default review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 2 ]; then echo code > dev.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"stale checked"}}`,
		`{"name":"cv_done","arguments":{"summary":"code changed"}}`,
		`{"name":"cv_done","arguments":{"summary":"qa verified"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f dev.txt || exit 21`, []string{
		`{"name":"cv_wait","arguments":{"summary":"hold, double check"}}`,
		`{"name":"cv_approve","arguments":{"summary":"approved"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, &memSink{repo: repo})
	if err != nil || r.Status != "ready" || r.Summary != "approved" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in1 := reviewerInput(t, review[0], 1)
	if !strings.Contains(in1, "qa verified") {
		t.Fatalf("reviewer must see the qa verification result: %s", in1)
	}
	if strings.Contains(in1, "stale checked") {
		t.Fatalf("stale verification of the pre-change base must not be current evidence: %s", in1)
	}
	in2 := reviewerInput(t, review[0], 2)
	if n := strings.Count(in2, "qa verified"); n != 1 {
		t.Fatalf("qa verification must appear exactly once after re-review, got %d: %s", n, in2)
	}
	if strings.Contains(in2, "stale checked") {
		t.Fatalf("stale verification must never be current evidence: %s", in2)
	}
	if !strings.Contains(in2, "wait: hold, double check") {
		t.Fatalf("re-review must carry the previous wait finding: %s", in2)
	}
	if !strings.Contains(r.Evidence, "qa verified") || strings.Contains(r.Evidence, "stale checked") {
		t.Fatalf("final delivery must carry the verification, not the stale one: %s", r.Evidence)
	}
}

// workerEvidence drops adopted contributions whose commits are not ancestors
// of the exact candidate it is asked about.
func TestEvidenceFiltersAdoptedByCandidateAncestry(t *testing.T) {
	repo := initRepo(t)
	base := headSHA(t, repo)
	side := commitTree(t, repo, base, "side")
	tt := &team{repo: repo, adopted: []workResult{
		{id: "qa", base: base, summary: "qa done", commits: []string{side}},
		{id: "dev", base: base, summary: "dev done", commits: []string{base}},
	}}
	lines := tt.workerEvidence(base)
	if len(lines) != 1 || !strings.Contains(lines[0], "dev done") {
		t.Fatalf("only the candidate's own ancestry may be reported: %v", lines)
	}
}

// A re-assigned worker must see its own previous round result and the latest
// review finding (including wait reasons and the candidate), and never
// another worker's unintegrated work. Its stated workspace base is the real
// starting point of its new worktree, which can differ from the Lead's base
// when its own earlier edits are not integrated yet. The final review sees
// both the new round and the originally adopted content.
func TestReworkReviewCarriesWorkerPriorRoundAndRealStart(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/rework-worker"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add v1"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"extra","task":"extra work"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["dev"],"summary":"round one"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"fix per review"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"extra","task":"continue extra"}]}}`,
		`{"name":"cv_stop","arguments":{"to":"extra","summary":"hold extra for now"}}`,
		`{"name":"cv_review","arguments":{"summary":"round two"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 1 ]; then echo v1 > file
elif [ "$n" = 2 ]; then echo extra > extra.txt
elif [ "$n" = 3 ]; then grep -q v1 file || exit 12; echo v2 >> file
else grep -q extra extra.txt || exit 13
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"v1 shipped"}}`,
		`{"name":"cv_done","arguments":{"summary":"extra base work"}}`,
		`{"name":"cv_done","arguments":{"summary":"v2 fixed"}}`,
		`{"name":"cv_done","arguments":{"summary":"extra second round"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f file || exit 21
if [ "$n" = 1 ]; then test ! -e extra.txt || exit 22
else grep -q v1 file && grep -q v2 file && test ! -e extra.txt || exit 23
fi`, []string{
		`{"name":"cv_changes","arguments":{"summary":"check the edge case"}}`,
		`{"name":"cv_approve","arguments":{"summary":"both rounds good"}}`,
	})
	sink := &memSink{repo: repo}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Summary != "both rounds good" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	// dev's second round: own prior result + latest review finding, no leak.
	inDev := reviewerInput(t, worker[0], 3)
	if !strings.Contains(inDev, "v1 shipped") {
		t.Fatalf("re-assigned worker must see its own previous round result: %s", inDev)
	}
	if !strings.Contains(inDev, "changes: check the edge case") {
		t.Fatalf("re-assigned worker must see the latest review finding: %s", inDev)
	}
	if strings.Contains(inDev, "extra base work") {
		t.Fatalf("another worker's unintegrated result must not leak: %s", inDev)
	}
	// extra's second round (4th worker invocation): own prior edits are in
	// the worktree but not the team base, so the stated workspace base is
	// the real start.
	inExtra := reviewerInput(t, worker[0], 4)
	if !strings.Contains(inExtra, "extra base work") {
		t.Fatalf("re-assigned worker with unintegrated edits must see its own prior result: %s", inExtra)
	}
	if strings.Contains(inExtra, "v1 shipped") {
		t.Fatalf("other workers' adopted work must not leak into extra's prompt: %s", inExtra)
	}
	ws, cur := promptLine(inExtra, "Workspace base: "), promptLine(inExtra, "Current base: ")
	if ws == "" || cur == "" || ws == cur {
		t.Fatalf("worker workspace base %q must be its real start, not the current base %q: %s", ws, cur, inExtra)
	}
	// final review: new round plus the originally adopted content.
	in2 := reviewerInput(t, review[0], 2)
	for _, want := range []string{"v2 fixed", "v1 shipped", "changes: check the edge case"} {
		if !strings.Contains(in2, want) {
			t.Fatalf("final review must carry %q: %s", want, in2)
		}
	}

	// Collaboration record: dev's two delegations and extra's two, extra's
	// stop attributed to its second round, and each adoption bound to the
	// exact candidate it entered.
	assertSessionMarker(t, sink, j.Claim)
	perMember := map[string]int{}
	for _, e := range eventsOfKind(t, sink, "assign") {
		if e.Delegation != perMember[e.To]+1 {
			t.Fatalf("assign rounds of %s not consecutive from 1: %+v", e.To, e)
		}
		perMember[e.To]++
	}
	if perMember["dev"] != 2 || perMember["extra"] != 2 {
		t.Fatalf("assignment record wrong: %+v", perMember)
	}
	stops := eventsOfKind(t, sink, "stop")
	if len(stops) != 1 || stops[0].To != "extra" || stops[0].Delegation != 2 {
		t.Fatalf("extra's stop must name its second delegation: %+v", stops)
	}
	var cands []string
	for _, e := range eventsOfKind(t, sink, "candidate") {
		cands = append(cands, e.Text)
	}
	devDone := map[int][]string{}
	for _, e := range eventsOfKind(t, sink, "done") {
		if e.Agent == "dev" {
			devDone[e.Delegation] = e.Commits
		}
	}
	adopts := map[int]string{} // dev delegation -> candidate it entered
	for _, e := range eventsOfKind(t, sink, "adopt") {
		if e.To != "dev" {
			t.Fatalf("only dev's work was ever adopted: %+v", e)
		}
		adopts[e.Delegation] = e.Candidate
	}
	if len(cands) != 2 || adopts[1] != cands[0] || adopts[2] != r.Head || len(devDone[1]) == 0 || len(devDone[2]) == 0 {
		t.Fatalf("dev adoption chain wrong: candidates %v, adoptions %v, done %v", cands, adopts, devDone)
	}
}
