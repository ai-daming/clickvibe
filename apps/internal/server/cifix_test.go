package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ciFail is the hosted-check gate error a host returns for a failed
// required check; it names the job the gate judged.
type ciFail struct{ job string }

func (e ciFail) Error() string {
	return "checks: required check " + e.job + " completed unsuccessfully"
}
func (e ciFail) CIState() string { return "failed" }
func (e ciFail) CIJob() string   { return e.job }

// diagnosing wraps the gated fixture with the read-only diagnosis
// capability a GitHub host has, so the Server's CI-fix loop is driven end
// to end without touching GitHub.
type diagnosing struct {
	*gated
	diag    p.CIDiagnosis
	diagErr error
	calls   int
}

func (d *diagnosing) Merge(ctx context.Context, pr p.PR) error {
	if d.state != "" {
		return ciFail{job: "ci/go"}
	}
	return d.fixture.Merge(ctx, pr)
}

func (d *diagnosing) CIDiag(_ context.Context, pr p.PR) (p.CIDiagnosis, error) {
	d.calls++
	return d.diag, d.diagErr
}

// fixRound claims the issue again and delivers a fresh candidate head, so
// every CI-fix round binds its own diagnosis to its own commit.
func fixRound(t *testing.T, s *Server, n int) (p.Job, p.Result) {
	t.Helper()
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim round %d: %+v %v", n, j, err)
	}
	h := gitTest(t, j.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j.Base, "-m", fmt.Sprintf("fix %d", n))
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, h)
	r := p.Result{Status: "ready", Summary: fmt.Sprintf("fix %d", n), Head: h,
		Review: p.Review{Decision: "approve", Message: "ok", Head: h, Base: j.Base, Digest: j.Digest}}
	return j, r
}

func ciDiagFor(head string) p.CIDiagnosis {
	return p.CIDiagnosis{Head: head, Failed: []p.CIFailure{{
		Job:   "ci/go",
		Cause: "completed unsuccessfully",
		Log:   "exit code 1\ncannot find package",
	}}}
}

func TestCIFailedCarriesStructuredDiagnosis(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}, diag: ciDiagFor(r.Head)}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if dg.calls != 1 || f.merges != 0 {
		t.Fatalf("the diagnosis reads once on the failed gate: calls=%d %+v", dg.calls, f)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Hold != "" || d.Delivery != nil || d.Handoff == nil {
		t.Fatalf("the round returns to the Lead: %+v", d)
	}
	ci := d.Handoff.CI
	if ci == nil || ci.Head != r.Head || len(ci.Failed) != 1 {
		t.Fatalf("the handoff keeps the bound diagnosis: %+v", d.Handoff)
	}
	if ci.Failed[0].Job != "ci/go" || !strings.Contains(ci.Failed[0].Log, "cannot find package") {
		t.Fatalf("the failed job keeps its evidence: %+v", ci.Failed)
	}
	if !strings.Contains(d.Detail, "hosted checks") || !strings.Contains(d.Detail, "ci/go") {
		t.Fatalf("the user-visible detail names the failing job: %q", d.Detail)
	}
	if d.CIFixes != 1 {
		t.Fatalf("one independent CI-fix round is charged: %+v", d)
	}
	if d.Drifts != 0 || len(d.Rounds) != 1 {
		t.Fatalf("the CI loop consumes neither queue failures nor review rounds: %+v", d)
	}
	if strings.Contains(d.Detail, "\n") {
		t.Fatalf("the user-visible detail stays one line: %q", d.Detail)
	}
	// The next claim's Lead reads the same structured diagnosis.
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatalf("reclaim: %v", err)
	}
	if j2.Handoff == nil || j2.Handoff.CI == nil || j2.Handoff.CI.Head != r.Head {
		t.Fatalf("the Lead input chain carries the diagnosis: %+v", j2.Handoff)
	}
}

func TestCIFailedDiscardsForeignDiagnosis(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	foreign := ciDiagFor(r.Head)
	foreign.Head = "another-candidate"
	foreign.Failed[0].Log = "FOREIGN ROOT CAUSE"
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}, diag: foreign}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Handoff == nil || d.Handoff.CI == nil {
		t.Fatalf("the known gate facts stay: %+v", d.Handoff)
	}
	ci := d.Handoff.CI
	if ci.Head != r.Head {
		t.Fatalf("the diagnosis must bind the round's own candidate: %+v", ci)
	}
	raw, _ := json.Marshal(ci)
	if strings.Contains(string(raw), "FOREIGN ROOT CAUSE") {
		t.Fatalf("another candidate's evidence is never presented: %s", raw)
	}
	if len(ci.Failed) != 1 || ci.Failed[0].Job != "ci/go" || ci.Failed[0].Log != "" {
		t.Fatalf("the known job survives without the foreign log: %+v", ci.Failed)
	}
	if d.CIFixes != 1 {
		t.Fatalf("the round's own failure still counts: %+v", d)
	}
}

func TestCIFailedKeepsKnownCauseWhenDiagnosisFails(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"},
		diagErr: errors.New("annotations unreadable: hop ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP lost")}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Handoff == nil || d.Handoff.CI == nil {
		t.Fatalf("the round still returns with a diagnosis: %+v", d.Handoff)
	}
	ci := d.Handoff.CI
	if ci.Head != r.Head || len(ci.Failed) != 1 || ci.Failed[0].Job != "ci/go" {
		t.Fatalf("the known job and cause survive the failed fetch: %+v", ci)
	}
	if ci.Failed[0].Log != "" {
		t.Fatalf("no log was fetched: %+v", ci.Failed[0])
	}
	if ci.Note == "" || strings.Contains(ci.Note, "ghp_") || strings.Contains(ci.Note, "\n") {
		t.Fatalf("the fetch limitation is a redacted single line: %q", ci.Note)
	}
	if d.CIFixes != 1 || d.Hold != "" {
		t.Fatalf("an unreadable log never blocks the return: %+v", d)
	}
}

func TestCIFixLimitPausesThenRecoversPrecisely(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	j, r := ready(t, s)
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}, diag: ciDiagFor(r.Head)}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// Rounds one and two return to the Lead; round three hits the cap.
	for n := 2; n <= 3; n++ {
		jj, rr := fixRound(t, s, n)
		if n == 3 {
			dg.diag = ciDiagFor(rr.Head)
		}
		if err := s.Finish(ctx, jj.Claim, rr); err != nil {
			t.Fatal(err)
		}
		d, _ := readDecision(ctx, pr, "opaque")
		if d.CIFixes != n {
			t.Fatalf("round %d must charge one independent fix: %+v", n, d)
		}
		if n < 3 && d.Hold != "" {
			t.Fatalf("round %d still returns to the Lead: %+v", n, d)
		}
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Hold != "paused" || d.Delivery != nil || d.Handoff == nil {
		t.Fatalf("the cap pauses the issue for a human: %+v", d)
	}
	if d.Handoff.CI == nil || d.Handoff.CI.Head == "" || len(d.Handoff.CI.Failed) == 0 {
		t.Fatalf("the pause keeps the structured diagnosis: %+v", d.Handoff)
	}
	if !strings.Contains(d.Detail, "上限") || !strings.Contains(d.Detail, "人工") {
		t.Fatalf("the pause names the limit and the human handoff: %q", d.Detail)
	}
	if d.Drifts != 0 || f.merges != 0 {
		t.Fatalf("the CI cap adds no queue failures and no merge happened: %+v", d)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the paused issue holds no lane position: %+v", slot)
	}
	// A restart must not lose the task, the counter or the diagnosis.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: dg}, true)
	if err != nil {
		t.Fatal(err)
	}
	d2, _ := readDecision(ctx, pr, "opaque")
	if d2.Hold != "paused" || d2.CIFixes != 3 || d2.Handoff.CI == nil {
		t.Fatalf("the pause survives a restart: %+v", d2)
	}
	if err := s2.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", RequestID: "resume-1"}); err != nil {
		t.Fatal(err)
	}
	d2, _ = readDecision(ctx, pr, "opaque")
	if d2.Hold != "" || d2.CIFixes != 0 {
		t.Fatalf("the human decision releases the pause with a fresh budget: %+v", d2)
	}
	if d2.Handoff == nil || d2.Handoff.CI == nil {
		t.Fatalf("the diagnosis stays for the recovering Lead: %+v", d2.Handoff)
	}
	j4, err := s2.Claim(ctx)
	if err != nil || j4.Claim == "" {
		t.Fatalf("the recovered issue is claimable: %v", err)
	}
	if j4.Handoff == nil || j4.Handoff.CI == nil || j4.Handoff.CI.Head == "" {
		t.Fatalf("the recovery hands the diagnosis to the Lead: %+v", j4.Handoff)
	}
	// With the checks green the recovered round merges and clears the count.
	dg.state = ""
	h := gitTest(t, j4.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j4.Base, "-m", "fix 4")
	gitTest(t, j4.Project.Path, "update-ref", "refs/heads/"+j4.Branch, h)
	r4 := p.Result{Status: "ready", Summary: "fix 4", Head: h,
		Review: p.Review{Decision: "approve", Message: "ok", Head: h, Base: j4.Base, Digest: j4.Digest}}
	if err := s2.Finish(ctx, j4.Claim, r4); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the recovered round delivers: %+v", f)
	}
	d2, _ = readDecision(ctx, pr, "opaque")
	if d2.CIFixes != 0 {
		t.Fatalf("a confirmed merge clears the count: %+v", d2)
	}
}

func TestCIFixCounterResetsOnHumanPause(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}, diag: ciDiagFor(r.Head)}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.CIFixes != 1 {
		t.Fatalf("the failed round is charged: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "pause", Text: "human takes over", RequestID: "pause-1"}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, "opaque")
	if d.CIFixes != 0 {
		t.Fatalf("a human decision ends the automatic loop: %+v", d)
	}
}

func TestQueueCIFailureChargesItsOwnCounter(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f, state: ""}
	s.hosts[pr.Name] = gate
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	gate.state = "failed"
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	// The synthesized candidate parks for a fresh approval first (#667);
	// the approval of the exact synthesis then issues the same failed merge
	// that charges the independent CI-fix counter (the refusal surfaces as
	// the approval's error).
	approveSynthHeld(t, s, pr, "opaque", syn)
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err == nil {
		t.Fatal("the failed hosted merge must refuse the approval")
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Hold != "" || d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Detail, "hosted checks") {
		t.Fatalf("the queue round returns to the Lead: %+v", d)
	}
	if d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("hosted CI does not charge the queue failure counter: %+v", d)
	}
	if d.CIFixes != 1 {
		t.Fatalf("the hosted-CI failure charges its own independent counter: %+v", d)
	}
	if d.Handoff.CI == nil || d.Handoff.CI.Head != syn {
		t.Fatalf("the diagnosis binds the synthesized candidate the checks ran on: %+v", d.Handoff.CI)
	}
	if d.Handoff.Head != r.Head {
		t.Fatalf("the handoff still names the reviewed candidate: %+v", d.Handoff)
	}
}
