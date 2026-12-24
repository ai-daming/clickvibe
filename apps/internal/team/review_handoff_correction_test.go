package team

import (
	"fmt"
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestHandoffBackgroundFixRefusalGuidance: a never-filed already-fixed fact
// cannot arrive as a resolved finding — the refusal names the item and the
// legal correction: fixed background material goes into the evidence, tracked
// findings are disposed by id plus this round's basis, and the guidance also
// holds when the basis itself is missing.
func TestHandoffBackgroundFixRefusalGuidance(t *testing.T) {
	t.Parallel()
	first := p.Finding{ID: "F1", Severity: "blocker", Title: "races on close", Status: "open"}
	rev := &member{id: "review", role: "reviewer"}
	tr := &team{rounds: []p.Review{{Round: 1, Decision: "changes", Message: "m", Reviewer: "builtin", Guidance: "g", Findings: []p.Finding{first}}}}
	// With and without the basis, the refusal states the whole item, the
	// evidence place and the id+basis rule.
	for _, tc := range []p.Finding{
		{Severity: "suggestion", Title: "log spam already fixed", Status: "resolved", Basis: "fixed last round"},
		{Severity: "suggestion", Title: "log spam already fixed", Status: "resolved"},
	} {
		err := tr.validateReviewHandoff(rev, &operation{Action: "changes", Summary: "s", Findings: []p.Finding{
			{Severity: "blocker", Title: "handler still races"},
			tc,
		}})
		if err == nil {
			t.Fatal("a never-filed fixed fact cannot arrive as a resolved finding")
		}
		for _, want := range []string{"enters the tracker open", "log spam already fixed", "finding 2", "evidence", "basis"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal must name the item and the correction (%q): %v", want, err)
			}
		}
	}
	// An unknown id names the item too and points at the evidence.
	err := tr.validateReviewHandoff(rev, &operation{Action: "changes", Summary: "s", Findings: []p.Finding{
		{ID: "F9", Severity: "gap", Title: "no such finding", Status: "open"},
	}})
	if err == nil || !strings.Contains(err.Error(), "unknown finding") || !strings.Contains(err.Error(), "no such finding") || !strings.Contains(err.Error(), "evidence") {
		t.Errorf("unknown id refusal must name the item and the correction: %v", err)
	}
	// The accurate one-shot changes: the current blocker filed open with its
	// detail, the two fixed background facts only in the evidence.
	ok := &operation{Action: "changes", Summary: "the handler still races", Evidence: "log spam was already fixed last round; the stale flag was removed earlier", Findings: []p.Finding{
		{Severity: "blocker", Title: "handler still races", Detail: "races on concurrent close"},
	}}
	if err := tr.validateReviewHandoff(rev, ok); err != nil {
		t.Fatalf("the accurate one-shot changes must validate: %v", err)
	}
	rec, err := tr.buildReviewRecord(rev, *ok, "cand000", "changes")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if len(rec.Findings) != 1 || rec.Findings[0].Status != p.StatusOpen || rec.Findings[0].Detail == "" {
		t.Fatalf("background facts stay out of the tracker, one open blocker: %+v", rec)
	}
	for _, want := range []string{"log spam", "stale flag"} {
		if !strings.Contains(rec.Evidence, want) {
			t.Errorf("the fixed background facts stay in the evidence: %q", rec.Evidence)
		}
	}
}

// TestReviewRefusalThenCorrectionRecordsOnce: the reviewer's first handoff
// files an already-fixed background fact as a resolved finding and is
// refused — nothing is recorded, the Lead sees the refusal with no formal
// receipt, the reviewer's own history carries the refused arguments, and the
// corrected handoff records exactly one accurate changes round.
func TestReviewRefusalThenCorrectionRecordsOnce(t *testing.T) {
	repo, bin, dir := reviewFlowFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "correction-digest-1"
	j.Branch = "clickvibe/correction"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first look"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"returns","evidence":"first check confirmed","findings":[{"severity":"blocker","title":"handler races","detail":"races on concurrent close"},{"severity":"suggestion","title":"log spam already fixed","status":"resolved"}]}}`,
		`{"name":"cv_changes","arguments":{"summary":"the handler races","evidence":"first check confirmed; log spam was already fixed last round; the stale flag was removed earlier","findings":[{"severity":"blocker","title":"handler races","detail":"races on concurrent close"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	rec := rounds(sink)
	if len(rec) != 1 {
		t.Fatalf("exactly one formal round after the correction: %+v", rec)
	}
	if len(rec[0].Findings) != 1 || rec[0].Findings[0].Status != p.StatusOpen {
		t.Fatalf("the fixed background facts never became fake todos: %+v", rec[0].Findings)
	}
	for _, want := range []string{"log spam", "stale flag", "first check confirmed"} {
		if !strings.Contains(rec[0].Evidence, want) {
			t.Errorf("the fixed background facts stay in the evidence: %q", rec[0].Evidence)
		}
	}
	if !sink.hasEvent("tool_error", "enters the tracker open") || !sink.hasEvent("tool_error", "nothing was recorded") {
		t.Fatal("the refusal names the misfiled item and that nothing was recorded", sink.kinds())
	}
	if !sink.hasEvent("note", "nothing was recorded") || !sink.hasEvent("note", "not a formal receipt") {
		t.Fatal("the lead must see the refusal, never a fabricated success", sink.kinds())
	}
	if !sink.hasEvent("note", "reviewer changes") || modelTurns(&sink.memSink, "review") != 2 {
		t.Fatal("the corrected session records exactly one conclusion", sink.kinds())
	}
	// The refused arguments and the legal finding detail travel in the
	// reviewer's own next prompt, so the correction restates the input.
	in := promptOf(t, bin, "review", 2)
	for _, want := range []string{"races on concurrent close", "log spam already fixed", "first check confirmed"} {
		if !strings.Contains(in, want) {
			t.Errorf("the next prompt must carry the refused handoff's detail (%q): %s", want, in)
		}
	}
	// The Lead's next turn shows both the refusal and the formal receipt.
	lin := promptOf(t, bin, "lead", 3)
	if !strings.Contains(lin, "nothing was recorded") || !strings.Contains(lin, "not a formal receipt") {
		t.Errorf("the lead must see the refusal in its own prompt: %s", lin)
	}
	if !strings.Contains(lin, "reviewer changes") {
		t.Errorf("the lead must see the formal changes receipt in its own prompt: %s", lin)
	}
}

// TestReviewRefusalThenAbnormalEndRecordsNothing: the reviewer's handoff is
// refused and the session then dies — no formal round exists, nothing
// publishes, the run fails naming the reviewer, and the Lead never sees a
// conclusion note for the refused handoff.
func TestReviewRefusalThenAbnormalEndRecordsNothing(t *testing.T) {
	repo, bin, dir := reviewFlowFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "abnormal-digest-1"
	j.Branch = "clickvibe/abnormal-end"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first look"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15
if [ "$n" = 2 ]; then exit 9; fi`, []string{
		`{"name":"cv_changes","arguments":{"summary":"returns","findings":[{"severity":"blocker","title":"handler races"},{"severity":"suggestion","title":"log spam already fixed","status":"resolved"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	_, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "reviewer review") {
		t.Fatalf("the abnormal session fails the run naming the reviewer: %v", err)
	}
	if rec := rounds(sink); len(rec) != 0 {
		t.Fatalf("a refused handoff records no formal round: %+v", rec)
	}
	if sink.hasEvent("decision", "") || len(publishes(&sink.memSink)) != 0 {
		t.Fatal("no conclusion and no publish after the refused handoff", sink.kinds())
	}
	if !sink.hasEvent("note", "nothing was recorded") || !sink.hasEvent("note", "not a formal receipt") {
		t.Fatal("the lead can tell there is no formal receipt", sink.kinds())
	}
	if sink.hasEvent("note", "reviewer changes") || sink.hasEvent("note", "reviewer approved") {
		t.Fatal("a refused handoff never yields a conclusion note", sink.kinds())
	}
}

// TestReviewBriefBindsPostIntegrationCandidate: the Lead's brief names the
// pre-integration base; the submission syncs the advanced target and the
// reviewer's task text names the one program-bound candidate, baseline and
// issue version. The reviewer actually sits on that candidate, the checks
// run on it, and the recorded round binds it.
func TestReviewBriefBindsPostIntegrationCandidate(t *testing.T) {
	repo, bin, dir := reviewFlowFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/real-candidate"
	newCandidateBranch(t, repo, j.Branch)
	j.Head = commitFile(t, repo, j.Branch, "f.txt", "x\n", "existing candidate")
	j.Digest = "candidate-digest-1"
	j.Project.Checks = [][]string{{"sh", "-c", "test -f f.txt && test -f target.txt"}}
	// The target branch advances after the job was claimed; the default
	// sink read picks it up at submission time.
	advanced := commitFile(t, repo, "main", "target.txt", "new\n", "target advanced")
	brief := fmt.Sprintf("review %s as briefed", j.Head)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_review","arguments":{"summary":"` + brief + `"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt && test -f target.txt || exit 15
git rev-parse HEAD > "$d.sha"`, []string{
		`{"name":"cv_changes","arguments":{"summary":"the handler races"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Decision != "changes" {
		t.Fatalf("the review records its conclusion: %+v", rec)
	}
	if rec[0].Head == "" || rec[0].Head == j.Head || rec[0].Head == advanced || rec[0].Base != advanced || rec[0].Digest != j.Digest {
		t.Fatalf("the record binds the post-integration candidate on the advanced baseline: %+v", rec[0])
	}
	// The reviewer's own workspace HEAD is the bound candidate.
	sha, err := os.ReadFile(review[0] + ".lines.sha")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(sha)); got != rec[0].Head {
		t.Fatalf("the reviewer judged the bound candidate: HEAD %s, record %s", got, rec[0].Head)
	}
	in := promptOf(t, bin, "review", 1)
	if !strings.Contains(in, brief) {
		t.Fatal("the Lead's original brief stays verbatim as background")
	}
	if before, _, ok := strings.Cut(in, brief); !ok {
		t.Fatal("the brief is in the prompt")
	} else if !strings.Contains(before, "# Review candidate") {
		t.Fatalf("the program-bound candidate must precede the brief: %s", in)
	}
	for _, want := range []string{rec[0].Head, rec[0].Base, j.Digest, "program-bound", "background only"} {
		if !strings.Contains(in, want) {
			t.Errorf("the reviewer's task must name the one actual candidate, baseline and issue version (missing %q): %s", want, in)
		}
	}
	// The recorded checks ran on the actual candidate.
	if !sink.hasEvent("check", rec[0].Head) {
		t.Fatal("the project checks name the bound candidate", sink.kinds())
	}
}
