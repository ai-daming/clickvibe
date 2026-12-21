package server

// The hosted-CI audit records (#638): a passing gate has its own history,
// a failed gate keeps every round's structured evidence — run identity,
// pinned link, bounded log — bound to its own candidate in the event log,
// where a later round's handoff snapshot can never overwrite it, and a
// host without a diagnosis capability names that limitation instead of an
// absent evidence.

import (
	"context"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// bareGated fails the hosted gate like a GitHub host but carries no
// diagnosis capability: the audit may only keep what the gate itself
// judged, and must say so.
type bareGated struct {
	*gated
}

func (b *bareGated) Merge(ctx context.Context, pr p.PR) error {
	if b.state != "" {
		return ciFail{job: "ci/go"}
	}
	return b.fixture.Merge(ctx, pr)
}

func ciAuditDiag(head string) p.CIDiagnosis {
	return p.CIDiagnosis{Head: head, Failed: []p.CIFailure{{
		Job:   "ci/go",
		Cause: "check conclusion failure",
		Log:   "exit code 1\ncannot find package",
		URL:   "https://github.com/acme/repo/actions/runs/42/job/7",
	}}}
}

// Two successive CI-fix rounds each keep their own structured failure
// evidence in the event history: both records stay queryable with their
// own candidate, log tail and pinned run link, while the handoff snapshot
// carries only the latest round.
func TestDeliveryAuditCIEvidencePersistsPerRound(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}, diag: ciAuditDiag(r.Head)}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// The next round delivers a fresh candidate that fails the gate again,
	// with its own diagnosis.
	dg.diag = ciAuditDiag("")
	j2, res2 := fixRound(t, s, 1)
	dg.diag = ciAuditDiag(res2.Head)
	if err := s.Finish(ctx, j2.Claim, res2); err != nil {
		t.Fatal(err)
	}
	es := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	if n := countAudit(es, "checks/failed"); n != 2 {
		t.Fatalf("both CI rounds keep their own failed record: %d (%+v)", n, es)
	}
	second := es[len(es)-1]
	failed := 0
	for _, e := range es {
		if e.To != "checks/failed" {
			continue
		}
		failed++
		if e.Candidate == "" {
			t.Fatalf("the failed record names no candidate: %+v", e)
		}
		ci := e.Audit.CI
		if ci == nil || ci.Head != e.Candidate || len(ci.Failed) != 1 {
			t.Fatalf("the failed record carries its own bound diagnosis: %+v", e.Audit)
		}
		fail := ci.Failed[0]
		if !strings.Contains(fail.Log, "cannot find package") || fail.URL == "" {
			t.Fatalf("the failed record keeps the evidence and the pinned run link: %+v", fail)
		}
		if failed == 1 && e.Candidate != r.Head {
			t.Fatalf("the first round's evidence stays bound to its own candidate: %+v", e)
		}
		second = e
	}
	if second.Candidate != res2.Head {
		t.Fatalf("the second round keeps its own record: %+v", second)
	}
	// The handoff carries only the latest diagnosis; the history keeps both.
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Handoff == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != res2.Head {
		t.Fatalf("the handoff carries the latest diagnosis: %+v", d.Handoff)
	}
}

// A passing hosted gate leaves its own record, bound to the candidate it
// cleared, exactly once — and a project with no required CI records no
// gate verdict at all.
func TestDeliveryAuditGatePassRecordedOnce(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	project := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main",
		RequiredCI: []string{"ci/go"}}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	s, err := New(t.TempDir(), []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	es := deliveryAuditEvents(t, s, project, j.Issue.ID)
	passed := findAudit(es, "checks/passed")
	if passed == nil {
		t.Fatalf("the passing gate has its own record: %+v", es)
	}
	if passed.Candidate != r.Head || countAudit(es, "checks/passed") != 1 {
		t.Fatalf("the pass is recorded once for its candidate: %+v", passed)
	}
	if !strings.Contains(passed.Text, "门禁") {
		t.Fatalf("the pass record names the gate: %q", passed.Text)
	}
	// A delivery replayed end to end re-derives the same record: the pass
	// keeps exactly one entry.
	if err := s.Finish(ctx, j.Claim, r); err == nil {
		t.Fatalf("the delivered claim cannot be finished again")
	}
	es = deliveryAuditEvents(t, s, project, j.Issue.ID)
	if countAudit(es, "checks/passed") != 1 {
		t.Fatalf("the reconciliation must not re-record the pass: %+v", es)
	}

	// Without a required CI the project has no gate to judge: no verdict
	// record appears for the same successful delivery.
	s2, f2, pr2, _ := setup(t, false)
	j3, r3 := ready(t, s2)
	if err := s2.Finish(ctx, j3.Claim, r3); err != nil {
		t.Fatal(err)
	}
	if es := deliveryAuditEvents(t, s2, pr2, j3.Issue.ID); findAudit(es, "checks/passed") != nil {
		t.Fatalf("no gate, no verdict record: %+v", es)
	}
	_ = f2
}

// A host whose gate fails but which offers no diagnosis capability keeps
// only the jobs the gate judged, and the record names the platform's
// missing capability instead of an absent evidence.
func TestDeliveryAuditNamesMissingDiagnosisCapability(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	s.hosts[pr.Name] = &bareGated{gated: &gated{fixture: f, state: "failed"}}
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	es := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	e := findAudit(es, "checks/failed")
	if e == nil {
		t.Fatalf("the failed gate is recorded: %+v", es)
	}
	ci := e.Audit.CI
	if ci == nil || ci.Head != r.Head {
		t.Fatalf("the record stays bound to the candidate: %+v", e.Audit)
	}
	if !strings.Contains(ci.Note, "平台未提供") {
		t.Fatalf("the record names the missing capability: %+v", ci)
	}
	found := false
	for _, fail := range ci.Failed {
		if fail.Job == "ci/go" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the judged job stays listed: %+v", ci)
	}
	if len(e.Audit.CI.Failed[0].Log) != 0 {
		t.Fatalf("no borrowed evidence appears: %+v", ci.Failed[0])
	}
}
