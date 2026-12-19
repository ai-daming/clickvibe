package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A new process taking over must find the plan recorded for the exact issue
// version it was claimed with: the Lead sees it, the require_spec gate
// accepts it without a fresh spec, the independent Reviewer reads the same
// text, and the finished result carries it.
func TestCarriedSpecServesLeadAndReviewerOnHandover(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handover"
	j.Project.RequireSpec = true
	j.Digest = "digest-current"
	j.Spec = "plan for the recorded design"
	j.SpecDigest = "digest-current"
	lead := fakeModel(t, dir, "lead", `grep -q "plan for the recorded design" "$d.in-1.md" || exit 8`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review without a fresh spec"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", `grep -q "Spec: plan for the recorded design" "$d.in-1.md" || exit 9`, []string{
		`{"name":"cv_approve","arguments":{"summary":"plan matches"}}`,
	})
	sink := &memSink{repo: repo}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Spec != "plan for the recorded design" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	// The carried plan is already durable on the server side; the run must
	// not rewrite it when the Lead supplies no new spec.
	if len(sink.specs) != 0 {
		t.Fatalf("carried spec must not be rewritten: %v", sink.specs)
	}
}

// A plan recorded for an older issue version stays visible as superseded
// context for the Lead and the Reviewer, but it never satisfies require_spec:
// the review is refused until a fresh plan is recorded, and only that fresh
// plan is persisted and delivered.
func TestSupersededSpecKeepsContextButRequiresFreshSpec(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/superseded"
	j.Project.RequireSpec = true
	j.Digest = "digest-new"
	j.Spec = "plan recorded before the issue edit"
	j.SpecDigest = "digest-old"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first attempt"}}`,
		`{"name":"cv_review","arguments":{"spec":"revised plan","summary":"review with the fresh plan"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", `
grep -q "Spec: revised plan" "$d.in-1.md" || exit 9
grep -q "Superseded spec" "$d.in-1.md" && exit 10
grep -q "plan recorded before the issue edit" "$d.in-1.md" && exit 11`, []string{
		`{"name":"cv_approve","arguments":{"summary":"fresh plan reviewed"}}`,
	})
	sink := &memSink{repo: repo}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" || r.Spec != "revised plan" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	// The refused first review never reached the reviewer.
	if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err == nil && strings.TrimSpace(string(n)) != "1" {
		t.Fatalf("reviewer ran more than once: %s", n)
	}
	// The lead still sees the superseded plan as context while re-deriving
	// the fresh one (turn 2 is the refused review attempt; turn 3's input is
	// rendered before its cv_review records the fresh plan).
	in1, err := os.ReadFile(lead[0] + ".lines.in-2.md")
	if err != nil {
		t.Fatalf("second lead turn missing: %v", err)
	}
	if !strings.Contains(string(in1), "plan recorded before the issue edit") {
		t.Fatalf("lead must still see the superseded plan as context: %s", in1)
	}
	if want := []string{"revised plan"}; strings.Join(sink.specs, "\n") != strings.Join(want, "\n") {
		t.Fatalf("exactly the fresh plan must be persisted: %v", sink.specs)
	}
}

// Workers keep the applicable spec but do not receive superseded plans:
// their assignments carry the relevant materials, not the decision history.
func TestWorkerSeesApplicableSpecOnly(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/worker-spec"
	j.Digest = "digest-current"
	j.Spec = "applicable plan"
	j.SpecDigest = "digest-current"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"send it"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", `
grep -q "Spec: applicable plan" "$d.in-1.md" || exit 8
grep -q "Superseded spec" "$d.in-1.md" && exit 9
echo change > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModel(t, dir, "review", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, &memSink{repo: repo})
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	// The worker greps above enforce absence; a successful ready run with
	// this fixture documents that lead, worker and reviewer prompts all
	// render from the same shared-context path.
}

// A failed spec write must stop the run before more work happens on an
// unpersisted plan: the diagnostic names the phase and the bounded cause,
// and nothing is published.
func TestSpecRecordFailureStopsTheRun(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/spec-fail"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}],"spec":"the plan"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModel(t, dir, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	sink := &memSink{repo: repo, specErr: true}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "record spec") || !strings.Contains(err.Error(), "team lead phase") {
		t.Fatalf("expected a bounded record-spec failure, got %v (%+v)", err, r)
	}
	if r.Status != "" || r.Head != "" {
		t.Fatalf("no result may be reported: %+v", r)
	}
	if out, e := os.ReadFile(lead[0] + ".lines.n"); e == nil && strings.TrimSpace(string(out)) != "1" {
		t.Fatalf("run must stop right after the failed write: %s", out)
	}
}
