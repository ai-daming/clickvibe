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

// A plan whose digest is missing was recorded by an older server or for an
// unknown version: it is context for the Lead, never satisfies require_spec,
// and only the fresh plan is persisted and delivered.
func TestCarriedSpecWithoutDigestIsSupersededContext(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/undigested-spec"
	j.Project.RequireSpec = true
	j.Digest = "digest-current"
	j.Spec = "plan of unknown version"
	j.SpecDigest = ""
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first attempt"}}`,
		`{"name":"cv_review","arguments":{"spec":"fresh plan","summary":"review with the fresh plan"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", `
grep -q "Spec: fresh plan" "$d.in-1.md" || exit 9
grep -q "plan of unknown version" "$d.in-1.md" && exit 10`, []string{
		`{"name":"cv_approve","arguments":{"summary":"fresh plan reviewed"}}`,
	})
	sink := &memSink{repo: repo}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Spec != "fresh plan" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err == nil && strings.TrimSpace(string(n)) != "1" {
		t.Fatalf("the undigested plan must not satisfy require_spec: reviewer ran %s times", n)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-2.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in1), "plan of unknown version") || !strings.Contains(string(in1), "The Issue body above decides acceptance") {
		t.Fatalf("the lead must see the plan as context under body authority: %s", in1)
	}
	if strings.Join(sink.specs, "\n") != "fresh plan" {
		t.Fatalf("only the fresh plan may be persisted: %v", sink.specs)
	}
}

// A platform edit that lands while the Lead model runs — after the turn's
// own observation — refuses the review attempt once: the Lead reads a note
// carrying both versions, the reviewer only ever sees the current body, and
// the Lead's re-request binds the approval to the adopted current version.
func TestReviewSeesChangeLandingMidTurn(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/edited-midrun"
	j.Digest = p.Digest(j.Issue)
	edited := j.Issue
	edited.Body = "revised acceptance"
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{j.Issue, j.Issue, edited}}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first attempt"}}`,
		`{"name":"cv_review","arguments":{"summary":"review against the current body"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", `
grep -q "revised acceptance" "$d.in-1.md" || exit 9
grep -q "^do it$" "$d.in-1.md" && exit 10`, []string{
		`{"name":"cv_approve","arguments":{"summary":"current body reviewed"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	if r.Review.Digest != p.Digest(edited) {
		t.Fatalf("the approval must bind to the adopted version: %+v", r.Review)
	}
	if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err == nil && strings.TrimSpace(string(n)) != "1" {
		t.Fatalf("the refused attempt must not reach the reviewer: %s", n)
	}
	in3, err := os.ReadFile(lead[0] + ".lines.in-3.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in3), "The Issue was edited on the platform") ||
		!strings.Contains(string(in3), "Claimed body:\ndo it") ||
		!strings.Contains(string(in3), "revised acceptance") {
		t.Fatalf("the lead must see before and after versions: %s", in3)
	}
}

// Genuinely new evidence material appended to the body while the run works
// is a version change the Lead sees before acting: the run adopts it at the
// turn start, the Lead keeps the still-applicable work, and the review
// binds to the adopted version with the appended material in view. The
// harness itself never classifies the append as acceptance-equivalent.
func TestAppendedEvidenceIsAdoptedAndReviewBindsIt(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/appended-evidence"
	j.Issue.Body = "goal\n- [ ] login works"
	j.Digest = p.Digest(j.Issue)
	appended := j.Issue
	appended.Body = "goal\n- [x] login works (evidence: PR #9, full run log attached)"
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{j.Issue, appended}}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review with the appended evidence"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", `
grep -q "PR #9, full run log attached" "$d.in-1.md" || exit 9`, []string{
		`{"name":"cv_approve","arguments":{"summary":"evidence checked"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Review.Digest != p.Digest(appended) {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in2, err := os.ReadFile(lead[0] + ".lines.in-2.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in2), "The Issue was edited on the platform") ||
		!strings.Contains(string(in2), "Claimed body:\ngoal") ||
		!strings.Contains(string(in2), "PR #9, full run log attached") {
		t.Fatalf("the lead must judge the append with both versions: %s", in2)
	}
	if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err == nil && strings.TrimSpace(string(n)) != "1" {
		t.Fatalf("the review must run once over the adopted version: %s", n)
	}
}

// Real appended evidence must be verified as material, not as prompt copy:
// the worker's report file is read from the reviewer's own checkout of the
// candidate. The append only adds the new report to check — the worker is
// not rerun and the earlier conclusion carries forward — and the approval
// binds to the adopted version with the append in view.
func TestAppendedEvidenceChecksRealReportWithoutRework(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/real-evidence"
	j.Issue.Body = "goal\n- [ ] login works"
	j.Digest = p.Digest(j.Issue)
	appended := j.Issue
	appended.Body = "goal\n- [x] login works (report: full run log attached)"
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{j.Issue, appended}}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"verify login and write report.md"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"earlier conclusion stands; check the appended report"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", `printf 'round1: login verified\nmeasured: 42 req/s\n' > report.md`, []string{
		`{"name":"cv_done","arguments":{"summary":"login verified, report.md written"}}`,
	})
	reviewer := fakeModel(t, dir, "review", `grep -q "42 req/s" report.md || exit 9
grep -q "full run log attached" "$d.in-1.md" || exit 10`, []string{
		`{"name":"cv_approve","arguments":{"summary":"appended report checked on the real file; earlier conclusion stands"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Review.Digest != p.Digest(appended) {
		t.Fatalf("Run: %v %+v", err, r)
	}
	if n, err := os.ReadFile(worker[0] + ".lines.n"); err != nil || strings.TrimSpace(string(n)) != "1" {
		t.Fatalf("appended evidence must not rework the worker: %s %v", n, err)
	}
	in2, err := os.ReadFile(lead[0] + ".lines.in-2.md")
	if err != nil || !strings.Contains(string(in2), "Claimed body:\ngoal") || !strings.Contains(string(in2), "full run log attached") {
		t.Fatalf("the lead must see both versions: %s %v", in2, err)
	}
	if !strings.Contains(r.Evidence, "login verified, report.md written") || !strings.Contains(r.Evidence, "earlier conclusion stands") {
		t.Fatalf("the delivery must carry the round's verified facts: %s", r.Evidence)
	}
}

// A missing report is missing decision material: the reviewer waits naming
// the exact file, nothing is published while it is absent, and the Lead
// supplies it and re-requests review. The re-review reads the real file
// from its checkout and carries the previous wait finding, with no extra
// approval gate.
func TestMissingReportHoldsDeliveryUntilSupplied(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/missing-report"
	j.Digest = p.Digest(j.Issue)
	sink := &memSink{repo: repo}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"verify and write report.md"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first review"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"write the missing report.md"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"re-review with the report present"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", `if [ "$n" = 1 ]; then echo partial > work.txt
else printf 'measured: 42 req/s\n' > report.md
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"first round done, no report yet"}}`,
		`{"name":"cv_done","arguments":{"summary":"report.md written"}}`,
	})
	reviewer := fakeModel(t, dir, "review", `if [ "$n" = 2 ]; then
  grep -q "42 req/s" report.md || exit 9
fi`, []string{
		`{"name":"cv_wait","arguments":{"summary":"report.md with the measured throughput is missing"}}`,
		`{"name":"cv_approve","arguments":{"summary":"report verified on the real file"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" {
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
	if !strings.Contains(in2, "wait: report.md with the measured throughput is missing") {
		t.Fatalf("the re-review must carry the previous real finding: %s", in2)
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
}

// A plan recorded for the claimed version stops counting as current once
// the run adopts a platform change: the Lead sees it as superseded context,
// require_spec refuses a review until a fresh plan is recorded, and the
// fresh plan is persisted against exactly the version the Lead saw.
func TestObservedChangeSupersedesRecordedSpec(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/spec-supersede"
	j.Project.RequireSpec = true
	j.Digest = p.Digest(j.Issue)
	edited := j.Issue
	edited.Body = "revised acceptance"
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{j.Issue, j.Issue, edited}}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"spec":"plan v1","summary":"first attempt"}}`,
		`{"name":"cv_review","arguments":{"spec":"plan v2","summary":"review with the fresh plan"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", `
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
	in3, err := os.ReadFile(lead[0] + ".lines.in-3.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in3), "Superseded spec") || !strings.Contains(string(in3), "plan v1") {
		t.Fatalf("the lead must see the earlier plan as superseded: %s", in3)
	}
}

// An evidence note that arrives while the run waits for the human also ends
// the wait: the Lead is told about the change, and a following no-changes
// report proceeds against the adopted version.
func TestNeedsInputWakesOnChange(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wake-on-tick"
	j.Issue.Body = "goal\n- [ ] export works"
	j.Digest = p.Digest(j.Issue)
	sink := &editedIssueSink{memSink: memSink{repo: repo}, current: j.Issue}
	sink.onComment = func(c p.Comment) error {
		if c.NeedsInput {
			// Called under the sink lock by editedIssueSink.Comment.
			ticked := j.Issue
			ticked.Body = "goal\n- [x] export works"
			sink.current = ticked
		}
		return nil
	}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"waiting for the human"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "no_changes" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in2, err := os.ReadFile(lead[0] + ".lines.in-2.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in2), "The Issue was edited on the platform") {
		t.Fatalf("the woken lead must be told about the change: %s", in2)
	}
}

// When the current issue cannot be read, neither a review nor a no-changes
// report may proceed: the affected action stops the run with a bounded,
// redacted cause.
func TestIssueReadFailureSkipsReview(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/issue-read-fail"
	j.Digest = p.Digest(j.Issue)
	sink := &editedIssueSink{memSink: memSink{repo: repo}, current: j.Issue}
	sink.issueErr = errors.New("read lost token=tok_secret")
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first attempt"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "read current issue") || strings.Contains(err.Error(), "tok_secret") {
		t.Fatalf("the run must stop with a redacted cause: %v (%+v)", err, r)
	}
	if r.Status != "" || r.Head != "" {
		t.Fatalf("no result may be reported: %+v", r)
	}
	if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err == nil && strings.TrimSpace(string(n)) != "0" {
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

// A platform edit wakes a run waiting for human input: the Lead reads the
// change note without any comment arriving, sees the actual new body, and
// the wait record says what ended it.
func TestNeedsInputWakesOnPlatformEdit(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wake-on-edit"
	j.Digest = p.Digest(j.Issue)
	sink := &editedIssueSink{memSink: memSink{repo: repo}, current: j.Issue}
	claimed := j.Issue
	sink.onComment = func(c p.Comment) error {
		if c.NeedsInput {
			// Called under the sink lock by editedIssueSink.Comment.
			edited := claimed
			edited.Body = "edited while waiting"
			sink.current = edited
		}
		return nil
	}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"waiting for the human"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"the original target already satisfies"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "no_changes" {
		t.Fatalf("Run: %v %+v", err, r)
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
	in3, err := os.ReadFile(lead[0] + ".lines.in-3.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in3), "Claimed body:\ndo it") || !strings.Contains(string(in3), "edited while waiting") {
		t.Fatalf("the woken lead must see before and after: %s", in3)
	}
}

// A platform edit that lands while the Lead model runs suspends a
// no-changes report: the report must answer the current requirements, so
// the Lead re-answers against the current body in the next turn.
func TestNoChangesSuspendedByChange(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/nochanges-edit"
	j.Digest = p.Digest(j.Issue)
	edited := j.Issue
	edited.Body = "revised acceptance"
	sink := &stepIssueSink{memSink: memSink{repo: repo}, states: []p.Issue{j.Issue, edited}}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do against the current body"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "no_changes" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in2, err := os.ReadFile(lead[0] + ".lines.in-2.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in2), "The Issue was edited on the platform") {
		t.Fatalf("the suspended report must show the change: %s", in2)
	}
}

// An issue read that returns nothing, or a different issue than the one the
// run claimed, is a real fault: the run refuses it with a diagnosis instead
// of silently treating the read as current or adopting a foreign issue.
func TestIssueReadFaultsAreNotSilentSuccesses(t *testing.T) {
	t.Run("foreign issue", func(t *testing.T) {
		repo, dir := initRepo(t), t.TempDir()
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/foreign-issue"
		j.Digest = p.Digest(j.Issue)
		sink := &editedIssueSink{memSink: memSink{repo: repo}, current: p.Issue{ID: "other-9", Title: "someone else", Body: "not ours"}}
		lead := fakeModel(t, dir, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
			`{"name":"cv_review","arguments":{"summary":"first attempt"}}`,
			`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
		})
		worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
		reviewer := fakeModel(t, dir, "review", "", []string{
			`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
		})
		r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
		if err == nil || !strings.Contains(err.Error(), "returned issue other-9 instead of") {
			t.Fatalf("a foreign issue read must stop the run: %v (%+v)", err, r)
		}
		if r.Status != "" || r.Head != "" {
			t.Fatalf("no result may be reported: %+v", r)
		}
		if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err == nil && strings.TrimSpace(string(n)) != "0" {
			t.Fatalf("no review may start over a foreign issue: %s", n)
		}
	})
	t.Run("empty issue", func(t *testing.T) {
		repo, dir := initRepo(t), t.TempDir()
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/empty-issue"
		j.Digest = p.Digest(j.Issue)
		sink := &editedIssueSink{memSink: memSink{repo: repo}, current: p.Issue{}}
		lead := fakeModel(t, dir, "lead", "", []string{
			`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
			`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
		})
		r, err := Run(t.Context(), j, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
		if err == nil || !strings.Contains(err.Error(), "returned no issue") {
			t.Fatalf("an empty issue read must stop the report: %v (%+v)", err, r)
		}
		if r.Status != "" {
			t.Fatalf("no result may be reported: %+v", r)
		}
	})
}

// The previous round's facts serve the Lead and the Reviewer for independent
// judgment; a Worker receives only its own assignment materials — never the
// comment transcript with the round's private discussion.
func TestHandoffContextServesLeadAndReviewerNotWorkers(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-render"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
	}
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", `
grep -q "Previous round" "$d.in-1.md" && exit 8
echo change > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", `
grep -q "# Previous round" "$d.in-1.md" || exit 9
grep -q "the round was judged against this body" "$d.in-1.md" || exit 11
grep -q "this record never restores an expired approval" "$d.in-1.md" || exit 12`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, &memSink{repo: repo})
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# Previous round", "acceptance changed", "c0ffee1", "looked good then", "e2e passed then"} {
		if !strings.Contains(string(in1), want) {
			t.Fatalf("lead handover must carry %q: %s", want, in1)
		}
	}
}

// The comment transcript is decision material: the Lead and the independent
// Reviewer read it in full; a Worker receives only its own assignment
// materials and never the round's questions, replies or private discussion.
func TestWorkerPromptCarriesNoFeedbackTranscript(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/feedback-scope"
	sink := &memSink{repo: repo}
	sink.comments = []p.Comment{
		{ID: "u1", Role: "user", Text: "please focus on the export path"},
		{ID: "q1", Role: "lead", Text: "which format do you need?"},
	}
	lead := fakeModel(t, dir, "lead", `grep -q "Feedback: " "$d.in-1.md" || exit 7`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", `
grep -q "Feedback:" "$d.in-1.md" && exit 8
grep -q "export path" "$d.in-1.md" && exit 9
echo change > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", `
grep -q "Feedback: " "$d.in-1.md" || exit 10
grep -q "export path" "$d.in-1.md" || exit 11`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, r)
	}
}
