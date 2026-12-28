package team

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// editedIssueSink serves a fixed platform issue state from the first read,
// so a run observes an edit that arrived before its next turn. Posted
// comments are recorded without cancelling later reads, so a waiting run
// can be woken by the edit itself.
type editedIssueSink struct {
	memSink
	current p.Issue
}

func (s *editedIssueSink) Issue(_ context.Context) (p.Issue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.issueErr != nil {
		return p.Issue{}, s.issueErr
	}
	return s.current, nil
}

func (s *editedIssueSink) Comment(_ context.Context, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onComment != nil {
		if err := s.onComment(c); err != nil {
			return err
		}
	}
	s.comments = append(s.comments, c)
	return nil
}

// stepIssueSink scripts the platform's issue state per read: the n-th read
// returns states[n-1] and the last state repeats. It models an edit that
// lands between two observations — for example while the Lead model runs,
// so the review gate sees it before any reviewer starts.
type stepIssueSink struct {
	memSink
	states []p.Issue
	reads  int
}

func (s *stepIssueSink) Issue(_ context.Context) (p.Issue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.reads
	if i >= len(s.states) {
		i = len(s.states) - 1
	}
	s.reads++
	return s.states[i], nil
}

// A missing report is missing decision material: the reviewer waits naming
// the exact file, nothing is published while it is absent, and the Lead
// supplies it and re-requests review. The re-review reads the real file
// from its checkout and carries the previous wait finding, with no extra
// approval gate.
func TestMissingReportHoldsDeliveryUntilSupplied(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/missing-report"
	j.Issue.Body = "goal\n- [ ] login works"
	j.Digest = p.Digest(j.Issue)
	appended := j.Issue
	appended.Body = "goal\n- [x] login works (report: full run log attached)"
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{j.Issue, j.Issue, j.Issue, j.Issue, appended}}

	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"verify and write report.md"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first review"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"write the missing report.md"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"re-review with the report present"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `if [ "$n" = 1 ]; then echo partial > work.txt
else printf 'measured: 42 req/s\n' > report.md
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"first round done, no report yet"}}`,
		`{"name":"cv_done","arguments":{"summary":"report.md written"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `if [ "$n" = 2 ]; then
  grep -q "full run log attached" "$d.in-2.md" || exit 10
  grep -q "42 req/s" report.md || exit 9
fi`, []string{
		`{"name":"cv_wait","arguments":{"summary":"report.md with the measured throughput is missing"}}`,
		`{"name":"cv_approve","arguments":{"summary":"report verified on the real file; earlier conclusion stands"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Review.Digest != p.Digest(appended) {
		t.Fatalf("Run: %v %+v", err, r)
	}
	if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err != nil || strings.TrimSpace(string(n)) != "2" {
		t.Fatalf("the reviewer must wait once and review once: %s %v", n, err)
	}
	in1 := reviewerInput(t, reviewer[0], 1)
	if strings.Contains(in1, "Previous review") {
		t.Fatalf("the first review has no previous finding: %s", in1)
	}
	in2 := reviewerInput(t, reviewer[0], 2)
	if strings.Contains(in2, "Previous review") || strings.Count(in2, "report.md with the measured throughput is missing") != 1 {
		t.Fatalf("the re-review must carry the previous real finding once, from the history, not a duplicated previous-review section: %s", in2)
	}
	if !strings.Contains(in2, "Round 1 — wait") || !strings.Contains(in2, "Conclusion: report.md with the measured throughput is missing") {
		t.Fatalf("the prior wait's decision and conclusion must stay visible in the history: %s", in2)
	}
	in3, err := os.ReadFile(lead[0] + ".lines.in-3.md")
	if err != nil || !strings.Contains(string(in3), "reviewer wait: report.md") {
		t.Fatalf("the lead must see the missing material before re-supplying: %s %v", in3, err)
	}
	publishes := 0
	for _, e := range sink.events {
		if e.Kind == "publish" {
			publishes++
		}
	}
	if publishes != 1 {
		t.Fatalf("nothing may publish before the report exists: %d publishes", publishes)
	}
	if !strings.Contains(r.Evidence, "report.md written") || !strings.Contains(r.Evidence, "report verified on the real file") {
		t.Fatalf("delivery must carry the supplied evidence: %s", r.Evidence)
	}
	in4 := reviewerInput(t, lead[0], 4)
	if !strings.Contains(in4, "The Issue was edited on the platform") || !strings.Contains(in4, "Claimed body:\ngoal") || !strings.Contains(in4, "full run log attached") || !strings.Contains(r.Evidence, "earlier conclusion stands") || modelTurns(&sink.memSink, "dev") != 2 {
		t.Fatal("appended evidence lost or caused extra work", in4, r.Evidence)
	}
}

// A plan recorded for the claimed version stops counting as current once
// the run adopts a platform change: the Lead sees it as superseded context,
// require_spec refuses a review until a fresh plan is recorded, and the
// fresh plan is persisted against exactly the version the Lead saw.
func TestObservedChangeSupersedesRecordedSpec(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/spec-supersede"
	j.Project.RequireSpec = true
	j.Digest = p.Digest(j.Issue)
	edited := j.Issue
	edited.Body = "revised acceptance"
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{j.Issue, j.Issue, edited}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"spec":"plan v1","summary":"first attempt"}}`,
		`{"name":"cv_review","arguments":{"spec":"plan v2","summary":"review with the fresh plan"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModelIn(t, bin, "review", `
grep -q "revised acceptance" "$d.in-1.md" || exit 8
grep -q "^do it$" "$d.in-1.md" && exit 10
grep -q "Spec: plan v2" "$d.in-1.md" || exit 9
grep -q "plan v1" "$d.in-1.md" && exit 11`, []string{
		`{"name":"cv_approve","arguments":{"summary":"fresh plan reviewed"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Spec != "plan v2" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	if strings.Join(sink.specs, "\n") != "plan v1\nplan v2" {
		t.Fatalf("each plan must be persisted once: %v", sink.specs)
	}
	if want := j.Digest + "\n" + p.Digest(edited); strings.Join(sink.specVersions, "\n") != want {
		t.Fatalf("plans must bind to the version the Lead actually saw: %v", sink.specVersions)
	}
	if r.Review.Digest != p.Digest(edited) {
		t.Fatalf("the approval must bind to the adopted version: %+v", r.Review)
	}
	if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err != nil || strings.TrimSpace(string(n)) != "1" {
		t.Fatalf("the refused attempt must not reach the reviewer: %s", n)
	}
	in3, err := os.ReadFile(lead[0] + ".lines.in-3.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in3), "Superseded spec") || !strings.Contains(string(in3), "plan v1") {
		t.Fatalf("the lead must see the earlier plan as superseded: %s", in3)
	}
	if !strings.Contains(string(in3), "The Issue was edited on the platform") ||
		!strings.Contains(string(in3), "Claimed body:\ndo it") ||
		!strings.Contains(string(in3), "revised acceptance") {
		t.Fatalf("the lead must see before and after versions: %s", in3)
	}
}

// A platform edit wakes a run waiting for human input: the Lead reads the
// change note without any comment arriving, sees the actual new body, and
// closes the pending question with the distinct platform-change reason (not
// a human reply) so old reply cards cannot answer the continued run.
func TestNeedsInputWakesOnPlatformEdit(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wake-on-edit"
	j.Issue.Body = "goal\n- [ ] export works"
	j.Digest = p.Digest(j.Issue)
	sink := &editedIssueSink{memSink: memSink{repo: repo}, current: j.Issue}
	claimed := j.Issue
	sink.onComment = func(c p.Comment) error {
		if c.NeedsInput {
			// Called under the sink lock by editedIssueSink.Comment.
			edited := claimed
			edited.Body = "goal\n- [x] export works"
			sink.current = edited
		}
		return nil
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"waiting for the human"}}`,
		`{"name":"cv_stop","arguments":{"to":"dev","summary":"withdraw pending work"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"the original target already satisfies"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "no_changes" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	if !sink.hasEvent("note", "The Issue was edited on the platform") {
		t.Fatalf("the wait must record the platform edit as a change note: %v", sink.kinds())
	}
	var answered string
	for _, e := range sink.events {
		if e.Kind == "answered" {
			answered = e.Text
		}
	}
	if !strings.Contains(answered, "The Issue changed on the platform") {
		t.Fatalf("the wait record must name the platform edit: %q", answered)
	}
	if strings.Contains(answered, "Human reply received") {
		t.Fatalf("a platform edit must not be recorded as a human reply: %q", answered)
	}
	in3, err := os.ReadFile(lead[0] + ".lines.in-3.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in3), "Claimed body:\n"+j.Issue.Body) || !strings.Contains(string(in3), sink.current.Body) {
		t.Fatalf("the woken lead must see before and after: %s", in3)
	}
}

// A platform edit that lands while the Lead model runs suspends a
// no-changes report: the report must answer the current requirements, so
// the Lead re-answers against the current body in the next turn.
func TestNoChangesSuspendedByChange(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/nochanges-edit"
	j.Digest = p.Digest(j.Issue)
	edited := j.Issue
	edited.Body = "revised acceptance"
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{j.Issue, j.Issue, edited}}
	sink.onRead = func(n int) {
		if n == 2 {
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "please also fix the typo"})
		}
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"handled the comment"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do against the current body"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "no_changes" || r.Summary != "nothing to do against the current body" || r.IssueTitle != edited.Title || r.IssueBody != edited.Body {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in3, err := os.ReadFile(lead[0] + ".lines.in-3.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in3), "The Issue was edited on the platform") {
		t.Fatalf("the suspended report must show the change: %s", in3)
	}
	if !sink.hasEvent("note", "handle them before reporting no changes") {
		t.Fatal("fresh comment did not return control to the lead", sink.kinds())
	}
	if len(sink.comments) != 1 {
		t.Fatal("expected the single user comment", sink.comments)
	}
}

// An issue read that returns nothing, or a different issue than the one the
// run claimed, is a real fault: the run refuses it with a diagnosis instead
// of silently treating the read as current or adopting a foreign issue.
func TestIssueReadFaultsAreNotSilentSuccesses(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/issue-read-fail"
	j.Digest = p.Digest(j.Issue)
	for _, tc := range []struct {
		issue p.Issue
		want  string
	}{
		{p.Issue{ID: "other-9", Body: "not ours"}, "returned issue other-9 instead of"},
		{p.Issue{}, "returned no issue"},
	} {
		tm := &team{job: j, inbox: map[string][]msg{}, sink: &editedIssueSink{current: tc.issue}}
		changed, err := tm.observeIssue(t.Context())
		if err == nil || !strings.Contains(err.Error(), tc.want) || changed || tm.job.Digest != j.Digest || tm.job.Issue.ID != j.Issue.ID {
			t.Errorf("invalid read %+v adopted or misdiagnosed: %+v %v", tc.issue, tm.job, err)
		}
	}
	// Unavailable platform reads must stop a real review and a subsequent no-changes attempt.
	sink := &editedIssueSink{memSink: memSink{repo: repo}, current: j.Issue}
	sink.issueErr = errors.New("read lost token=tok_secret")
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first attempt"}}`,
		`{"name":"cv_stop","arguments":{"to":"dev","summary":"withdraw pending work"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModelIn(t, bin, "review", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "read current issue") || strings.Contains(err.Error(), "tok_secret") {
		t.Fatalf("the run must stop with a redacted cause: %v (%+v)", err, r)
	}
	if r.Status != "" || r.Head != "" {
		t.Fatalf("no result may be reported: %+v", r)
	}
	if n, err := os.ReadFile(reviewer[0] + ".lines.n"); !os.IsNotExist(err) {
		t.Fatalf("no review may start over an unreadable version: %s", n)
	}
	in3, err := os.ReadFile(lead[0] + ".lines.in-3.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in3), "read current issue") || strings.Contains(string(in3), "tok_secret") {
		t.Fatalf("the cause must be visible and redacted: %s", in3)
	}
}

// The previous round's facts serve the Lead and the Reviewer for independent
// judgment; a Worker receives only its own assignment materials — never the
// comment transcript with the round's private discussion.
func TestHandoffContextServesLeadAndReviewerNotWorkers(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-render"
	j.Project.RequireSpec = true
	j.Digest = "digest-current"
	j.Spec = "plan for the recorded design"
	j.SpecDigest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `
grep -q "Previous round" "$d.in-1.md" && exit 8
echo change > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModelIn(t, bin, "review", `
grep -q "# Previous round" "$d.in-1.md" || exit 9
grep -q "the round was judged against this body" "$d.in-1.md" || exit 11
grep -q "this record never restores an expired approval" "$d.in-1.md" || exit 12`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}

	sink.comments = []p.Comment{
		{ID: "u1", Role: "user", Text: "please focus on the export path"},
		{ID: "q1", Role: "lead", Text: "which format do you need?"},
	}

	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Spec != j.Spec {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{j.Spec, "# Previous round", "acceptance changed", "c0ffee1", "looked good then", "e2e passed then"} {
		if !strings.Contains(string(in1), want) {
			t.Fatalf("lead handover must carry %q: %s", want, in1)
		}
	}
	workerInput := readMemberInput(t, worker[0]+".lines.in-1.md")
	reviewInput := readMemberInput(t, reviewer[0]+".lines.in-1.md")
	if strings.Contains(workerInput, "Feedback:") || strings.Contains(workerInput, "export path") || !strings.Contains(string(in1), "Feedback: ") || !strings.Contains(reviewInput, "Feedback: ") || !strings.Contains(reviewInput, "export path") {
		t.Fatal("incorrect feedback visibility")
	}
	if rec := rounds(sink); len(rec) != 1 || rec[0].Round != 1 || r.Review.Round != 1 || strings.Contains(string(in1)+reviewInput, "# Review history") {
		t.Fatalf("legacy handoff became a review: %+v", rec)
	}
	if len(sink.specs) != 0 || !strings.Contains(workerInput, "Spec: "+j.Spec) || strings.Contains(workerInput, "Superseded spec") || !strings.Contains(reviewInput, "Spec: "+j.Spec) {
		t.Fatalf("wrong carried plan or redundant write: %v %s %s", sink.specs, workerInput, reviewInput)
	}
}
