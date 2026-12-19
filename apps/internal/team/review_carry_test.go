package team

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// countEvents counts sink events of one kind whose text contains substr.
func countEvents(s *memSink, kind, substr string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.events {
		if e.Kind == kind && strings.Contains(e.Text, substr) {
			n++
		}
	}
	return n
}

// modelTurns counts how many formal sessions an agent ran.
func modelTurns(s *memSink, agent string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.events {
		if e.Agent == agent && e.Kind == "model_in" {
			n++
		}
	}
	return n
}

// TestCarryApprovalAvoidsRework: a pure progress inquiry lands while the
// reviewer approves. The candidate is not published over unread input, but
// the round is not redone either: the Lead reads the inquiry, confirms it
// asked only about progress, and cv_review carry=true repeats the standing
// approval of the unchanged candidate. The configured checks run once, the
// reviewer judges once, and no worker is re-dispatched.
func TestCarryApprovalAvoidsRework(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-progress"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModel(t, dir, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		if n == 3 { // the approve gate (after the turn-start reads): a pure progress inquiry lands
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
		}
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, e := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" || r.Head == "" {
		t.Fatal(e, r)
	}
	if len(publishes(sink)) != 1 {
		t.Fatal("expected exactly one publish", sink.kinds())
	}
	if !sink.hasEvent("note", "New human comments arrived during review") {
		t.Fatal("the inquiry must still stop the publish and reach the lead", sink.kinds())
	}
	if !sink.hasEvent("note", "Carried the standing approval") {
		t.Fatal("the carried approval must be visible to the lead", sink.kinds())
	}
	if n := countEvents(sink, "check", "passed"); n != 1 {
		t.Fatalf("a progress inquiry must not re-run passed checks: %d check rounds", n)
	}
	if n := modelTurns(sink, "review"); n != 1 {
		t.Fatalf("a progress inquiry must not restart the independent review: %d reviewer sessions", n)
	}
	if n := modelTurns(sink, "w"); n != 1 {
		t.Fatalf("a progress inquiry must not re-dispatch the worker: %d worker sessions", n)
	}
	if !strings.Contains(r.Evidence, "reviewer: ok") || !strings.Contains(r.Evidence, "check 0 passed") {
		t.Fatalf("the carried round keeps its real evidence: %s", r.Evidence)
	}
}

// TestOutstandingApprovalCannotCarry: the reviewer approves while another
// worker's finished work is unintegrated, so the approval covered a partial
// round and is not a standing approval. After the Lead withdraws that other
// work and a pure progress inquiry lands, carry=true finds nothing to carry:
// the whole round gets a fresh independent review, while the checks already
// passed on the unchanged candidate are not re-run.
func TestOutstandingApprovalCannotCarry(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-outstanding"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"feature"},{"id":"w2","task":"other"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_review","arguments":{"integrate":["w1"]}}`,
		`{"name":"cv_stop","arguments":{"to":"w2","summary":"withdrawn"}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	// Both workers share one hand-written script: fakeModel's pre cannot
	// read the payload (its cat consumes stdin first), so the id is derived
	// from the payload's first line here instead.
	bin := filepath.Join(os.Getenv("GOCACHE"), "fakebin")
	os.MkdirAll(bin, 0o755)
	script := filepath.Join(bin, "worker")
	sh := `#!/bin/sh
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || exit 1
echo "$id work" > "$id.txt"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"done"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	worker := []string{script}
	review := fakeModel(t, dir, "review", `test -f w1.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"partial round ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"whole round ok"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		if n == 4 { // the lead's next turn-start read: a pure progress inquiry lands
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
		}
	}}
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	if !sink.hasEvent("note", "Nothing to carry") {
		t.Fatal("an approval of a partial round must not be a carry source", sink.kinds())
	}
	if sink.hasEvent("note", "Carried the standing approval") {
		t.Fatal("the partial-round approval must not be carried after the withdrawal", sink.kinds())
	}
	if n := modelTurns(sink, "review"); n != 2 {
		t.Fatalf("the whole round needs its own independent approval: %d reviewer sessions", n)
	}
	if n := countEvents(sink, "check", "passed"); n != 1 {
		t.Fatalf("the unchanged candidate must not re-run its passed checks: %d check rounds", n)
	}
	if len(publishes(sink)) != 1 || !strings.Contains(r.Evidence, "whole round ok") {
		t.Fatal("expected one publish from the fresh whole-round review", sink.kinds(), r.Evidence)
	}
}

// TestCarryDoesNotReviveAfterVersionRestore: a platform edit is adopted and
// then the very same original text is restored. The standing approval was
// invalidated the moment the edit was adopted; restoring the old text must
// not revive it. The restored version gets a fresh independent review, and
// the checks of the byte-identical version are reused.
func TestCarryDoesNotReviveAfterVersionRestore(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-restore"
	j.Digest = p.Digest(j.Issue)
	edited := j.Issue
	edited.Body = "do it, and keep the docs in sync"
	// Issue reads: four observations of the original (two lead turns, the
	// first review gate, the next lead turn), the edit lands at the carry's
	// review gate, and the platform restores the original from then on.
	orig, orig2, orig3, orig4 := j.Issue, j.Issue, j.Issue, j.Issue
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{orig, orig2, orig3, orig4, edited, j.Issue}}
	sink.onRead = func(n int) {
		if n == 3 { // the approve gate: a pure progress inquiry lands
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
		}
	}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`, // refused: the edit just landed
		`{"name":"cv_review","arguments":{"carry":true}}`, // the restored text must not revive the approval
	})
	worker := fakeModel(t, dir, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"restored version re-reviewed"}}`,
	})
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	if n := countEvents(&sink.memSink, "note", "Nothing to carry"); n != 1 {
		t.Fatalf("the restored version must not revive the invalidated approval: %d refusals", n)
	}
	if n := modelTurns(&sink.memSink, "review"); n != 2 {
		t.Fatalf("the restored version needs a fresh independent review: %d reviewer sessions", n)
	}
	if n := countEvents(&sink.memSink, "check", "passed"); n != 1 {
		t.Fatalf("the byte-identical version must reuse its passed checks: %d check rounds", n)
	}
	if r.Review.Digest != p.Digest(j.Issue) || r.IssueBody != j.Issue.Body {
		t.Fatalf("the delivery must bind the restored version: %+v", r.Review)
	}
	if len(publishes(&sink.memSink)) != 1 || !strings.Contains(r.Evidence, "restored version re-reviewed") {
		t.Fatal("expected one publish from the fresh review", sink.kinds(), r.Evidence)
	}
}

// TestCarryDoesNotReviveAfterSpecRestore: the Lead records plan v2 after the
// approval, then records plan v1 again. The approval was invalidated the
// moment the recorded plan changed; restoring the old plan text must not
// revive it — the round gets a fresh independent review instead. Only
// cv_assign and cv_review carry a spec, so the plan rides on re-assignments
// whose reworked commits are withdrawn again before the carry.
func TestCarryDoesNotReviveAfterSpecRestore(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-spec-restore"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"spec":"plan v1"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"same feature"}],"spec":"plan v2"}}`,
		`{"name":"cv_stop","arguments":{"to":"w","summary":"withdraw the reworked round"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"same feature"}],"spec":"plan v1"}}`,
		`{"name":"cv_stop","arguments":{"to":"w","summary":"withdraw again"}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModel(t, dir, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"re-reviewed with the restored plan"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		if n == 3 { // the approve gate: a pure progress inquiry lands
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
		}
	}}
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	if n := countEvents(sink, "note", "Nothing to carry"); n != 1 {
		t.Fatalf("the restored plan must not revive the invalidated approval: %d refusals", n)
	}
	if sink.hasEvent("note", "Carried the standing approval") {
		t.Fatal("the invalidated approval must not be carried after the plan changed back", sink.kinds())
	}
	if n := modelTurns(sink, "review"); n != 2 {
		t.Fatalf("the round with the restored plan needs a fresh review: %d reviewer sessions", n)
	}
	if n := countEvents(sink, "check", "passed"); n != 1 {
		t.Fatalf("the unchanged candidate must not re-run its passed checks: %d check rounds", n)
	}
	if strings.Join(sink.specs, "|") != "plan v1|plan v2|plan v1" {
		t.Fatalf("every plan recording must be persisted: %v", sink.specs)
	}
	if len(publishes(sink)) != 1 || !strings.Contains(r.Evidence, "re-reviewed with the restored plan") {
		t.Fatal("expected one publish from the fresh review", sink.kinds(), r.Evidence)
	}
}

// TestCheckSetDistinguishesCheckGrouping: the fingerprint of the configured
// checks must not concatenate commands into one byte stream, or [["a","b"]]
// and [["a"],["b"]] would count as the same check set.
func TestCheckSetDistinguishesCheckGrouping(t *testing.T) {
	grouped := checkSet([][]string{{"a", "b"}})
	split := checkSet([][]string{{"a"}, {"b"}})
	if grouped == split {
		t.Fatal("different check groupings must not share a fingerprint")
	}
	if grouped != checkSet([][]string{{"a", "b"}}) {
		t.Fatal("the same check list must keep one fingerprint")
	}
	if checkSet([][]string{{"a"}, {"b"}}) == checkSet([][]string{{"b"}, {"a"}}) {
		t.Fatal("a different check order is a different list")
	}
	if checkSet(nil) != checkSet([][]string{}) {
		t.Fatal("no checks and an empty list are the same set")
	}
}

// TestAdoptedEvidenceReusesPassedChecks: in a dynamically assembled team a
// worker hands in pure evidence — no commits — after the first review. The
// Lead adopts it into the round: the candidate is unchanged, so the checks
// that already passed on it are not re-run, while the Reviewer re-judges
// with the adopted evidence and the earlier wait finding.
func TestAdoptedEvidenceReusesPassedChecks(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/adopted-evidence"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first review"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"qa","task":"verify on real hardware"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["qa"],"summary":"re-review with the adopted hardware log"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	// dev and qa share one model script and run strictly in sequence: dev is
	// waited for before the first review, qa is assigned only afterwards.
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 1 ]; then echo code > dev.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"feature done"}}`,
		`{"name":"cv_done","arguments":{"summary":"hardware log: bench 10x, all green"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f dev.txt || exit 21`, []string{
		`{"name":"cv_wait","arguments":{"summary":"need the runtime log"}}`,
		`{"name":"cv_approve","arguments":{"summary":"log confirms"}}`,
	})
	sink := &memSink{repo: repo}
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	if !sink.hasEvent("adopt", "worker qa (self-reported summary, commits none") {
		t.Fatal("the evidence-only result must be adopted with its provenance", sink.kinds())
	}
	if n := countEvents(sink, "check", "passed"); n != 1 {
		t.Fatalf("adopted pure evidence must not re-run the passed checks: %d check rounds", n)
	}
	if n := modelTurns(sink, "review"); n != 2 {
		t.Fatalf("the Reviewer must re-judge with the new evidence: %d reviewer sessions", n)
	}
	in2 := reviewerInput(t, review[0], 2)
	if !strings.Contains(in2, "hardware log: bench 10x, all green") || !strings.Contains(in2, "wait: need the runtime log") {
		t.Fatalf("the re-review must carry the adopted evidence and the earlier finding: %s", in2)
	}
	if len(publishes(sink)) != 1 || !strings.Contains(r.Evidence, "log confirms") {
		t.Fatal("expected one publish after the evidence was adopted", sink.kinds(), r.Evidence)
	}
}

// TestCarryRefusedForChangedWork: the fresh comment is a real change
// request. After the rework the candidate differs, so carry=true finds no
// matching approval and the full review runs: checks again on the new
// candidate and a fresh independent judgment.
func TestCarryRefusedForChangedWork(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-refused"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"also update the docs"}]}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModel(t, dir, "w", `if [ "$n" = 1 ]; then echo x > f.txt
else echo docs >> f.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"docs added"}}`,
	})
	review := fakeModel(t, dir, "review", `if [ "$n" = 2 ]; then
  grep -q docs f.txt || exit 15
fi`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"docs verified"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		if n == 3 { // the approve gate (after the turn-start reads): a real modification request lands
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "please also update the docs"})
		}
	}}
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	if !sink.hasEvent("note", "Nothing to carry") {
		t.Fatal("a changed candidate must not carry the old approval", sink.kinds())
	}
	if n := countEvents(sink, "check", "passed"); n != 2 {
		t.Fatalf("changed work must run the checks on the new candidate: %d check rounds", n)
	}
	if n := modelTurns(sink, "review"); n != 2 {
		t.Fatalf("changed work needs a fresh independent review: %d reviewer sessions", n)
	}
	if len(publishes(sink)) != 1 || !strings.Contains(r.Evidence, "docs verified") {
		t.Fatal("expected one publish of the reworked candidate", sink.kinds(), r.Evidence)
	}
}

// TestSupplementEvidenceReusesPassedChecks: the reviewer waits for missing
// evidence; the human supplies it as a comment and the Lead re-requests
// review of the same candidate. The re-review reads the new evidence and
// re-judges, but the checks that already passed on the same candidate at
// the same baseline and issue version are not mechanically re-run.
func TestSupplementEvidenceReusesPassedChecks(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/supplement-evidence"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first review"}}`,
		`{"name":"cv_review","arguments":{"summary":"the human supplied the bench log: bench: 10x"}}`,
	})
	worker := fakeModel(t, dir, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModel(t, dir, "review", `if [ "$n" = 2 ]; then
  grep -q "bench: 10x" "$d.in-2.md" || exit 15
fi`, []string{
		`{"name":"cv_wait","arguments":{"summary":"need the benchmark log"}}`,
		`{"name":"cv_approve","arguments":{"summary":"log confirms"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		if n == 3 { // the lead's next turn-start read: the human supplies the evidence
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "bench: 10x"})
		}
	}}
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	if n := countEvents(sink, "check", "passed"); n != 1 {
		t.Fatalf("the same candidate must not re-run its passed checks: %d check rounds", n)
	}
	if n := modelTurns(sink, "review"); n != 2 {
		t.Fatalf("supplementary evidence still needs an independent judgment: %d reviewer sessions", n)
	}
	in2 := reviewerInput(t, review[0], 2)
	if !strings.Contains(in2, "bench: 10x") || !strings.Contains(in2, "wait: need the benchmark log") {
		t.Fatalf("the re-review must read the new evidence and the earlier finding: %s", in2)
	}
	if len(publishes(sink)) != 1 || !strings.Contains(r.Evidence, "log confirms") {
		t.Fatal("expected one publish after the supplement", sink.kinds(), r.Evidence)
	}
}

// TestCarryCannotBypassIssueChange: the platform's issue is edited while
// the inquiry waits. The first carry attempt is stopped by the version
// gate, and once the change is adopted the standing approval no longer
// matches the new version: the full review binds the delivered result to
// the current requirements.
func TestCarryCannotBypassIssueChange(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-issue-change"
	j.Digest = p.Digest(j.Issue)
	edited := j.Issue
	edited.Body = "do it, and keep the docs in sync"
	var sink *memSink
	sink = &memSink{repo: repo, issue: &j.Issue}
	sink.onRead = func(n int) {
		if n == 3 { // the approve gate (after the turn-start reads): an inquiry lands, then the body is edited
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
			sink.issue = &edited
		}
	}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModel(t, dir, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"re-reviewed against the edited issue"}}`,
	})
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	if !sink.hasEvent("note", "The Issue was edited on the platform") {
		t.Fatal("the adopted change must reach the lead with both versions", sink.kinds())
	}
	if !sink.hasEvent("note", "Nothing to carry") {
		t.Fatal("the adopted version must void the standing approval", sink.kinds())
	}
	if n := modelTurns(sink, "review"); n != 2 {
		t.Fatalf("the adopted version needs a fresh independent review: %d reviewer sessions", n)
	}
	if r.Review.Digest != p.Digest(edited) || r.IssueBody != edited.Body {
		t.Fatalf("the delivery must bind the current version: %+v", r.Review)
	}
	if len(publishes(sink)) != 1 {
		t.Fatal("expected exactly one publish", sink.kinds())
	}
}

// TestCarryCannotOverrideLaterChanges: after an approve, the Lead orders a
// thorough re-review and the reviewer now says changes on the same
// candidate. The later judgment voids the standing approval: carry=true
// finds nothing to carry and a fresh review decides.
func TestCarryCannotOverrideLaterChanges(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-vs-changes"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModel(t, dir, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_changes","arguments":{"summary":"handle the race"}}`,
		`{"name":"cv_approve","arguments":{"summary":"race addressed"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		if n == 3 { // the approve gate: a pure progress inquiry lands
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
		}
	}}
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	if !sink.hasEvent("note", "Nothing to carry") {
		t.Fatal("a later changes decision must void the standing approval", sink.kinds())
	}
	if n := modelTurns(sink, "review"); n != 3 {
		t.Fatalf("the fresh review must decide, not the carried approval: %d reviewer sessions", n)
	}
	if n := countEvents(sink, "check", "passed"); n != 1 {
		t.Fatalf("the unchanged candidate must not re-run its passed checks: %d check rounds", n)
	}
	if len(publishes(sink)) != 1 || !strings.Contains(r.Evidence, "race addressed") {
		t.Fatal("expected one publish from the fresh review", sink.kinds(), r.Evidence)
	}
}

// TestCarryBlockedByUnreadComment: another comment lands during the carry
// itself. The publish gate still refuses to publish over unseen input, and
// the next carry — after the Lead digested it — publishes once.
func TestCarryBlockedByUnreadComment(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-blocked"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModel(t, dir, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	var sink *memSink
	sink = &memSink{repo: repo, onRead: func(n int) {
		switch n {
		case 3: // the approve gate (after the turn-start reads): a pure progress inquiry lands
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
		case 5: // the carried approval's own gate: one more comment just landed
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-2", Role: "user", Author: "pm", Text: "any failing checks left?"})
		}
	}}
	r, e := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" || r.Head == "" {
		t.Fatal(e, r)
	}
	if n := countEvents(sink, "note", "not published"); n != 2 {
		t.Fatalf("both unread arrivals must stop the publish: %d gate notes", n)
	}
	if len(publishes(sink)) != 1 {
		t.Fatal("expected exactly one publish", sink.kinds())
	}
	if n := countEvents(sink, "check", "passed"); n != 1 {
		t.Fatalf("carrying must not re-run checks: %d check rounds", n)
	}
	if n := modelTurns(sink, "review"); n != 1 {
		t.Fatalf("carrying must not restart the review: %d reviewer sessions", n)
	}
}
