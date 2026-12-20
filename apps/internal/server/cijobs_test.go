package server

// The hosted-CI failure classification at the gate: a draft or conflicting
// merge state is the repository's own explicit refusal and returns plainly
// — it is not a CI failure and never spends the fix budget — while a real
// failed check carries every failed job the gate judged, filled from the
// gate's own job list when the diagnosis fetch fails or comes back
// incomplete, deduplicated, redacted and bound to the exact candidate.

import (
	"context"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gateJobs is the gate error of a host that reports all the failed jobs it
// judged, with the single-job naming kept for compatibility.
type gateJobs struct {
	job  string
	jobs []string
	what string
}

func (e gateJobs) Error() string   { return "checks: required check " + e.job + " " + e.what }
func (e gateJobs) CIState() string { return "failed" }
func (e gateJobs) CIJob() string   { return e.job }
func (e gateJobs) CIJobs() []string {
	if len(e.jobs) == 0 {
		return []string{e.job}
	}
	return e.jobs
}

// partialDiagnoser returns a diagnosis that only names one of the jobs, or
// fails outright — the fetch is a best effort, never authoritative.
type partialDiagnoser struct {
	*gated
	diag    p.CIDiagnosis
	diagErr error
	calls   int
}

func (d *partialDiagnoser) Merge(ctx context.Context, pr p.PR) error {
	if d.state != "" {
		return gateJobs{job: "ci/go", jobs: []string{"ci/go", "ci/docs"}, what: "completed unsuccessfully"}
	}
	return d.fixture.Merge(ctx, pr)
}

func (d *partialDiagnoser) CIDiag(_ context.Context, pr p.PR) (p.CIDiagnosis, error) {
	d.calls++
	return d.diag, d.diagErr
}

func TestMergeStateRefusalIsPlainReturnNotCIFix(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	dg := &partialDiagnoser{gated: &gated{fixture: f}}
	dg.state = "failed" // the merge-state refusal, not a check
	s.hosts[pr.Name] = &mergeStateGate{partialDiagnoser: dg}
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if dg.calls != 0 {
		t.Fatalf("a merge-state refusal is not a CI failure and reads no diagnosis: %d", dg.calls)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "" || d.Delivery != nil {
		t.Fatalf("the round returns plainly to the Lead: %+v", d)
	}
	if !strings.Contains(d.Detail, "draft") {
		t.Fatalf("the explicit refusal names its cause: %q", d.Detail)
	}
	if d.CIFixes != 0 || d.Drifts != 0 {
		t.Fatalf("a draft or conflict is neither a CI fix nor a drift: %+v", d)
	}
	if d.Handoff != nil && d.Handoff.CI != nil {
		t.Fatalf("no CI diagnosis is attached to a plain refusal: %+v", d.Handoff.CI)
	}
}

// mergeStateGate refuses the merge with the repository's own merge-state
// verdict: a draft PR, not a failed check.
type mergeStateGate struct {
	*partialDiagnoser
}

func (m *mergeStateGate) Merge(ctx context.Context, pr p.PR) error {
	if m.state != "" {
		return gateJobs{job: "merge state", what: "PR is a draft"}
	}
	return m.fixture.Merge(ctx, pr)
}

func TestCIJobsFillDiagnosisWhenFetchFails(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	// The diagnosis fetch fails outright: both judged jobs still travel.
	dg := &partialDiagnoser{gated: &gated{fixture: f, state: "failed"},
		diagErr: errDiagLostErr}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Handoff == nil || d.Handoff.CI == nil {
		t.Fatal("the round carries a diagnosis")
	}
	ci := d.Handoff.CI
	if ci.Head != r.Head {
		t.Fatalf("the diagnosis binds the exact candidate: %+v", ci)
	}
	if len(ci.Failed) != 2 || ci.Failed[0].Job != "ci/go" || ci.Failed[1].Job != "ci/docs" {
		t.Fatalf("every judged failed job travels: %+v", ci.Failed)
	}
	if !strings.Contains(d.Detail, "ci/go") || !strings.Contains(d.Detail, "ci/docs") {
		t.Fatalf("the user-visible line names every failed job: %q", d.Detail)
	}
	if d.CIFixes != 1 {
		t.Fatalf("one CI-fix round is charged: %+v", d)
	}
}

// errDiagLost is the diagnostic fetch failure.
type errDiagLost struct{}

func (errDiagLost) Error() string { return "annotations unreadable" }

var errDiagLostErr error = errDiagLost{}

func TestCIJobsDeduplicatePartialDiagnosis(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	// The diagnosis names ci/go only; the gate judged ci/docs as well.
	dg := &partialDiagnoser{gated: &gated{fixture: f, state: "failed"},
		diag: p.CIDiagnosis{Head: r.Head, Failed: []p.CIFailure{{
			Job: "ci/go", Cause: "completed unsuccessfully", Log: "exit 1"}}}}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	ci := d.Handoff.CI
	if ci == nil {
		t.Fatal("the diagnosis travels")
	}
	if len(ci.Failed) != 2 || ci.Failed[0].Job != "ci/go" || ci.Failed[1].Job != "ci/docs" {
		t.Fatalf("the missing job is filled without duplication: %+v", ci.Failed)
	}
	if ci.Failed[0].Log == "" {
		t.Fatalf("the fetched evidence stays: %+v", ci.Failed[0])
	}
	if ci.Failed[1].Log != "" {
		t.Fatalf("the filled job carries the gate's cause, not a fabricated log: %+v", ci.Failed[1])
	}
}
