package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// resetFinding is the reset-severity finding the reviewer and the Lead
// state across rounds.
func resetFinding(status, basis string) p.Finding {
	return p.Finding{ID: "F1", Severity: p.SeverityReset, Title: "retry rule contradicts idempotency",
		Detail: "web, API and job runner each retry with their own backoff",
		Status: status, Basis: basis}
}

// resetOpenRound is the reviewer's formal conclusion raising the reset.
func resetOpenRound(round int, cand p.Result, j p.Job) p.Review {
	return p.Review{Round: round, Decision: "changes", Message: "same rule fails on every entry point",
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
		Findings: []p.Finding{resetFinding("", "")}}
}

// resetLeadRound is the Lead's design-reset record: it opens the reset or
// states its progress, bound to the candidate it was opened on.
func resetLeadRound(round int, cand p.Result, j p.Job, message string) p.Review {
	return p.Review{Decision: p.DecisionReset, Round: round, Message: message, Member: "lead",
		Head: cand.Head, Base: j.Base, Digest: j.Digest,
		Findings: []p.Finding{resetFinding("", "")}}
}

// settleRound is a formal delivery-kind conclusion settling the reset, with
// the given decision.
func settleRound(round int, cand p.Result, j p.Job, decision, basis string, fs ...p.Finding) p.Review {
	r := p.Review{Round: round, Decision: decision, Message: "settled on this candidate",
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
	if len(fs) > 0 {
		r.Findings = fs
		return r
	}
	r.Findings = []p.Finding{resetFinding(p.StatusResolved, basis)}
	return r
}

// TestReviewResetLifecycle: the reset opens by a reviewer's formal
// conclusion or the Lead's dedicated record, survives a restart and a new
// claim, cannot be ridden over by an approval, cannot be settled by a
// consult conclusion, holds the delivery while one invited reviewer keeps
// it open, and only an independent full-candidate review settles it on the
// exact candidate — settling and approving stay two different judgments.
func TestReviewResetLifecycle(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s)

	if w := execCall(t, s, "review", j.Claim, resetOpenRound(1, cand, j)); w.Code != 200 {
		t.Fatalf("the reviewer raises the reset: %d %s", w.Code, w.Body.String())
	}
	// An approval cannot ride over the open reset: the record refuses.
	approve := cand.Review
	approve.Round, approve.Reviewer, approve.Guidance = 2, "builtin", "aa110001"
	if w := execCall(t, s, "review", j.Claim, approve); w.Code != 422 || !strings.Contains(w.Body.String(), "unresolved findings F1") {
		t.Fatalf("an approval cannot ride over the open reset: %d %s", w.Code, w.Body.String())
	}
	// The Lead's reset record: contract violations refuse, the real record
	// lands. It binds the exact candidate and never carries a verdict.
	bad := resetLeadRound(2, cand, j, "opened")
	bad.Member = ""
	if w := execCall(t, s, "review", j.Claim, bad); w.Code != 422 || !strings.Contains(w.Body.String(), "names the Lead") {
		t.Fatalf("a reset record without the Lead is refused: %d %s", w.Code, w.Body.String())
	}
	bad = resetLeadRound(2, cand, j, "opened")
	bad.Findings = []p.Finding{resetFinding(p.StatusResolved, "the Lead says so")}
	if w := execCall(t, s, "review", j.Claim, bad); w.Code != 422 || !strings.Contains(w.Body.String(), "never settles the reset") {
		t.Fatalf("the Lead cannot settle the reset through the reset record: %d %s", w.Code, w.Body.String())
	}
	bad = resetLeadRound(2, cand, j, "opened")
	bad.Member = "rv1"
	if w := execCall(t, s, "review", j.Claim, bad); w.Code != 422 || !strings.Contains(w.Body.String(), "names the Lead") {
		t.Fatalf("a non-lead member cannot forge the reset record: %d %s", w.Code, w.Body.String())
	}
	bad = resetLeadRound(2, cand, j, "opened")
	bad.Head = ""
	if w := execCall(t, s, "review", j.Claim, bad); w.Code != 422 || !strings.Contains(w.Body.String(), "binds the exact candidate") {
		t.Fatalf("a reset record binds the exact candidate, never a fabricated one: %d %s", w.Code, w.Body.String())
	}
	if w := execCall(t, s, "review", j.Claim, resetLeadRound(2, cand, j, "opened: three entry points, one wrong retry rule")); w.Code != 200 {
		t.Fatalf("the Lead opens the reset: %d %s", w.Code, w.Body.String())
	}
	// The record survives the restart: the next claim inherits it.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatal(err, j2)
	}
	if len(j2.Rounds) != 2 || j2.Rounds[1].Decision != p.DecisionReset || j2.Rounds[1].Member != "lead" {
		t.Fatalf("the restart inherits the reset record: %+v", j2.Rounds)
	}

	// One batch: two delivery reviewers and one consult. The Lead's
	// progress record lands while the invitation is open — it organizes
	// nothing and supersedes nothing.
	invite := p.Review{Decision: p.DecisionInvite, Round: 3, Message: "rework review",
		Head: cand.Head, Base: j2.Base, Digest: j2.Digest, Assignments: []p.ReviewAssignment{
			{Member: "rv1", Reviewer: "def1", Guidance: "gv1"},
			{Member: "rv2", Reviewer: "def2", Guidance: "gv2"},
			{Member: "adv", Reviewer: "defa", Guidance: "gv3", Kind: p.KindConsult},
		}}
	if w := execCall(t, s, "review", j2.Claim, invite); w.Code != 200 {
		t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
	}
	if w := execCall(t, s, "review", j2.Claim, resetLeadRound(4, cand, j2, "progress: the runner path is still being reworked")); w.Code != 200 {
		t.Fatalf("the progress record lands while the invitation is open: %d %s", w.Code, w.Body.String())
	}
	// A consult conclusion can inform, never settle: the settlement
	// attempt refuses, and the consult's own plain conclusion is what
	// closes its invitation seat.
	consult := p.Review{Round: 5, Decision: "approve", Message: "advisory settle", Kind: p.KindConsult,
		Member: "adv", Invite: 3, Reviewer: "defa", Guidance: "gv3",
		Head: cand.Head, Base: j2.Base, Digest: j2.Digest,
		Findings: []p.Finding{resetFinding(p.StatusResolved, "advisory only")}}
	if w := execCall(t, s, "review", j2.Claim, consult); w.Code != 422 || !strings.Contains(w.Body.String(), "never settles a design reset") {
		t.Fatalf("a consult conclusion never settles the reset: %d %s", w.Code, w.Body.String())
	}
	consult.Findings = nil
	consult.Message = "advisory: the rework direction looks right"
	if w := execCall(t, s, "review", j2.Claim, consult); w.Code != 200 {
		t.Fatalf("the consult's own advisory conclusion records: %d %s", w.Code, w.Body.String())
	}
	// The first delivery reviewer settles the reset and approves.
	rv1 := p.Review{Round: 6, Decision: "approve", Message: "one retry layer now",
		Member: "rv1", Invite: 3, Reviewer: "def1", Guidance: "gv1",
		Head: cand.Head, Base: j2.Base, Digest: j2.Digest,
		Findings: []p.Finding{resetFinding(p.StatusResolved, "re-ran all three entry points on the unified layer")}}
	if w := execCall(t, s, "review", j2.Claim, rv1); w.Code != 200 {
		t.Fatalf("the first reviewer settles and approves: %d %s", w.Code, w.Body.String())
	}
	// The second keeps the reset open: the hold stands over the same unit's
	// settlement, whatever the others approved.
	rv2 := p.Review{Round: 7, Decision: "changes", Message: "the API path still retries its own way",
		Member: "rv2", Invite: 3, Reviewer: "def2", Guidance: "gv2",
		Head: cand.Head, Base: j2.Base, Digest: j2.Digest,
		Findings: []p.Finding{resetFinding(p.StatusOpen, "")}}
	if w := execCall(t, s, "review", j2.Claim, rv2); w.Code != 200 {
		t.Fatalf("the second reviewer keeps the reset open: %d %s", w.Code, w.Body.String())
	}
	// The authorized console reader sees the whole reset history, not just
	// the last verdict, and the readiness rule names the standing reset.
	h := s.Handler("private", "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	req := httptest.NewRequest("GET", "/api/logs/review?project="+pr.Name+"&issue="+j2.Issue.ID+"&decision=1", nil)
	req.SetBasicAuth("admin", "pass")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("the console reader queries the history: %d %s", rec.Code, rec.Body.String())
	}
	var agg struct {
		Ready       bool        `json:"ready"`
		Reason      []string    `json:"reasons"`
		StaleResets []p.Finding `json:"stale_resets"`
		Rounds      []p.Review  `json:"rounds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &agg); err != nil {
		t.Fatal(err)
	}
	if agg.Ready || len(agg.Rounds) != 7 {
		t.Fatalf("the reset keeps the delivery blocked in the aggregate: ready=%v rounds=%d", agg.Ready, len(agg.Rounds))
	}
	if !strings.Contains(rec.Body.String(), "unresolved findings F1") {
		t.Fatalf("the aggregate names the standing reset: %s", rec.Body.String())
	}
	// Delivery with the settling approval aboard is refused while one
	// reviewer of the same unit keeps the reset open.
	r1 := cand
	r1.Review = rv1
	if err := s.Finish(ctx, j2.Claim, r1); err == nil || !strings.Contains(err.Error(), "F1") {
		t.Fatalf("a same-unit hold keeps the delivery blocked: %v", err)
	}
	if f.merges != 0 || f.records != 0 {
		t.Fatalf("nothing published: %+v", f)
	}
	// An independent re-review outside the unit settles the reset on this
	// exact candidate — settling is still not approving, so the approval
	// round below is what publishes.
	independent := settleRound(8, cand, j2, "changes", "reworked the retry layer, re-ran every entry")
	if w := execCall(t, s, "review", j2.Claim, independent); w.Code != 200 {
		t.Fatalf("the independent re-review settles the reset: %d %s", w.Code, w.Body.String())
	}
	final := cand.Review
	final.Round, final.Reviewer, final.Guidance = 9, "builtin", "aa110001"
	final.Head, final.Base, final.Digest = cand.Head, j2.Base, j2.Digest
	if w := execCall(t, s, "review", j2.Claim, final); w.Code != 200 {
		t.Fatalf("the approval records: %d %s", w.Code, w.Body.String())
	}
	r1.Review = final
	if err := s.Finish(ctx, j2.Claim, r1); err != nil {
		t.Fatalf("the settled reset and the fresh approval deliver: %v", err)
	}
	if f.merges != 1 || f.closes != 1 || f.records != 1 {
		t.Fatalf("the delivery completes: %+v", f)
	}
}

// TestReviewResetSettlementBindsItsCandidate: a settlement applies only on
// the candidate and issue version the settling review bound. After the
// requirements move, the old settlement cannot stand behind the new
// candidate's approval, and a fresh formal settlement of the same reset is
// what unblocks the delivery.
func TestReviewResetSettlementBindsItsCandidate(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s)
	if w := execCall(t, s, "review", j.Claim, resetOpenRound(1, cand, j)); w.Code != 200 {
		t.Fatalf("the reset opens: %d %s", w.Code, w.Body.String())
	}
	if w := execCall(t, s, "review", j.Claim, settleRound(2, cand, j, "changes", "settled against the old wording")); w.Code != 200 {
		t.Fatalf("the reset settles on the old version: %d %s", w.Code, w.Body.String())
	}
	// The requirements move; the next claim adopts the new version.
	f.issues[0].Body = "reworked requirements with a unified retry contract"
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" || j2.Digest == j.Digest {
		t.Fatal(err, j2)
	}
	// The approval of the new candidate records — the settlement's binding
	// is checked where it matters, at the delivery.
	approve := cand.Review
	approve.Round, approve.Reviewer, approve.Guidance = 3, "builtin", "aa110001"
	approve.Head, approve.Base, approve.Digest = cand.Head, j2.Base, j2.Digest
	if w := execCall(t, s, "review", j2.Claim, approve); w.Code != 200 {
		t.Fatalf("the approval of the new candidate records: %d %s", w.Code, w.Body.String())
	}
	r := cand
	r.Review = approve
	if err := s.Finish(ctx, j2.Claim, r); err == nil || !strings.Contains(err.Error(), "design reset F1") || !strings.Contains(err.Error(), "a settlement applies only on the candidate the settling review bound") {
		t.Fatalf("the old settlement cannot stand behind the new candidate: %v", err)
	}
	if f.merges != 0 {
		t.Fatalf("nothing published: %+v", f)
	}
	// The authorized reader queries the expired settlements directly, by
	// their original tracker ID, for the candidate now current: this is
	// what the next reviewer re-checks, stating this round's basis on F1.
	req := httptest.NewRequest("GET", "/api/logs/review?project="+pr.Name+"&issue="+j2.Issue.ID+"&decision=1", nil)
	req.SetBasicAuth("admin", "pass")
	rec := httptest.NewRecorder()
	h := s.Handler("private", "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("the console reader queries the aggregate: %d %s", rec.Code, rec.Body.String())
	}
	var agg struct {
		StaleResets []p.Finding `json:"stale_resets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &agg); err != nil {
		t.Fatal(err)
	}
	if len(agg.StaleResets) != 1 || agg.StaleResets[0].ID != "F1" {
		t.Fatalf("the expired settlement is queried by its original id: %+v", agg.StaleResets)
	}
	// A fresh formal settlement on the current candidate and version is
	// what the new candidate's delivery stands on.
	if w := execCall(t, s, "review", j2.Claim, settleRound(4, cand, j2, "changes", "re-verified the unified layer against the new wording")); w.Code != 200 {
		t.Fatalf("the reset settles again on the current version: %d %s", w.Code, w.Body.String())
	}
	approve.Round = 5
	if w := execCall(t, s, "review", j2.Claim, approve); w.Code != 200 {
		t.Fatalf("the fresh approval records: %d %s", w.Code, w.Body.String())
	}
	r.Review = approve
	if err := s.Finish(ctx, j2.Claim, r); err != nil {
		t.Fatalf("the current settlement delivers: %v", err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the delivery completes: %+v", f)
	}
}

// TestReviewResetLegacyCannotBypass: a history holding a design reset is
// beyond the legacy review contract — an unnumbered old-format approval can
// never publish over it, whether the reset stands through a reviewer's
// reset finding or through the Lead's reset record.
func TestReviewResetLegacyCannotBypass(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s)
	legacy := p.Review{Decision: "approve", Message: "ok", Head: cand.Head, Base: j.Base, Digest: j.Digest}
	r := cand
	r.Review = legacy
	if w := execCall(t, s, "review", j.Claim, resetOpenRound(1, cand, j)); w.Code != 200 {
		t.Fatalf("the reset opens: %d %s", w.Code, w.Body.String())
	}
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatal(err, j2)
	}
	if err := s.Finish(ctx, j2.Claim, r); err == nil || !strings.Contains(err.Error(), "legacy review cannot answer") {
		t.Fatalf("a legacy approval never publishes over a reset finding: %v", err)
	}
	if f.merges != 0 || f.records != 0 {
		t.Fatalf("nothing published: %+v", f)
	}
	// The Lead's reset record bars the legacy path the same way.
	if w := execCall(t, s, "review", j2.Claim, resetLeadRound(2, cand, j2, "rework underway")); w.Code != 200 {
		t.Fatalf("the Lead's reset record lands: %d %s", w.Code, w.Body.String())
	}
	s.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	j3, err := s.Claim(ctx)
	if err != nil || j3.Claim == "" {
		t.Fatal(err, j3)
	}
	if err := s.Finish(ctx, j3.Claim, r); err == nil || !strings.Contains(err.Error(), "legacy review cannot answer") {
		t.Fatalf("the reset record also bars the legacy path: %v", err)
	}
	if f.merges != 0 || f.records != 0 {
		t.Fatalf("nothing published: %+v", f)
	}
}

// TestReviewResetSpecialistSettlesInBatch: the formally delegated
// specialist settles the design reset inside the delivery reviewer's batch
// — the deadlock the specialist cannot approve around is gone. Settling is
// not approving: the delivery still needs its own reviewer's approval of
// the complete candidate, the delivery approval cannot stand on the open
// reset, and a settlement without the stated recheck scope refuses.
func TestReviewResetSpecialistSettlesInBatch(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s)
	if w := execCall(t, s, "review", j.Claim, resetOpenRound(1, cand, j)); w.Code != 200 {
		t.Fatalf("the reset opens: %d %s", w.Code, w.Body.String())
	}
	invite := p.Review{Decision: p.DecisionInvite, Round: 2, Message: "rework review",
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Assignments: []p.ReviewAssignment{
			{Member: "rv1", Reviewer: "def1", Guidance: "gv1"},
			{Member: "sp", Reviewer: "defsp", Guidance: "gv2", Kind: p.KindSpecialist, Scope: "concurrency"},
		}}
	if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
		t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
	}
	// The delegated specialist settles the reset — without the stated
	// recheck scope the settlement refuses, with it the conclusion records.
	sp := func(withScope bool) p.Review {
		r := p.Review{Round: 3, Decision: "approve", Message: "rechecked within my assigned scope",
			Kind: p.KindSpecialist, Member: "sp", Invite: 2, Assigned: "concurrency",
			Reviewer: "defsp", Guidance: "gv2", Head: cand.Head, Base: j.Base, Digest: j.Digest,
			Findings: []p.Finding{resetFinding(p.StatusResolved, "one retry layer, re-run on every entry point")}}
		if withScope {
			r.Scope = "concurrency recheck of the retry layer"
		}
		return r
	}
	if w := execCall(t, s, "review", j.Claim, sp(false)); w.Code != 422 || !strings.Contains(w.Body.String(), "stating the scope this recheck actually covered") {
		t.Fatalf("a settlement without the recheck scope refuses: %d %s", w.Code, w.Body.String())
	}
	if w := execCall(t, s, "review", j.Claim, sp(true)); w.Code != 200 {
		t.Fatalf("the delegated specialist settles the reset independently: %d %s", w.Code, w.Body.String())
	}
	// The delivery reviewer's approval cannot ride the open reset — the
	// delivery answers every open blocker, gap and reset itself.
	rv1 := p.Review{Round: 4, Decision: "approve", Message: "the reworked candidate holds",
		Member: "rv1", Invite: 2, Reviewer: "def1", Guidance: "gv1",
		Head: cand.Head, Base: j.Base, Digest: j.Digest}
	if w := execCall(t, s, "review", j.Claim, rv1); w.Code != 422 || !strings.Contains(w.Body.String(), "unresolved findings F1") {
		t.Fatalf("the delivery approval cannot stand on the open reset: %d %s", w.Code, w.Body.String())
	}
	rv1.Findings = []p.Finding{resetFinding(p.StatusResolved, "confirmed the unified layer on this candidate")}
	if w := execCall(t, s, "review", j.Claim, rv1); w.Code != 200 {
		t.Fatalf("the delivery approval records over the settled reset: %d %s", w.Code, w.Body.String())
	}
	// The specialist's settlement plus the delivery approval deliver.
	r := cand
	r.Review = rv1
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("the settled reset and the delivery approval publish: %v", err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the delivery completes: %+v", f)
	}
}

// TestReviewResetCannotBeSelfSettledByLeadIdentity: a reviewer conclusion
// naming the built-in lead member refuses at the record endpoint — the lead
// identity records design resets only, so no crafted conclusion can settle
// a reset or stand as an approval under it, whatever its findings claim.
func TestReviewResetCannotBeSelfSettledByLeadIdentity(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, cand := ready(t, s)
	if w := execCall(t, s, "review", j.Claim, resetOpenRound(1, cand, j)); w.Code != 200 {
		t.Fatalf("the reset opens: %d %s", w.Code, w.Body.String())
	}
	settle := settleRound(2, cand, j, "changes", "settled under the lead's name")
	settle.Member = "lead"
	if w := execCall(t, s, "review", j.Claim, settle); w.Code != 422 || !strings.Contains(w.Body.String(), "lead") {
		t.Fatalf("a conclusion naming the lead member is refused: %d %s", w.Code, w.Body.String())
	}
	plain := settle
	plain.Decision, plain.Findings, plain.Message = "approve", nil, "approved under the lead's name"
	if w := execCall(t, s, "review", j.Claim, plain); w.Code != 422 || !strings.Contains(w.Body.String(), "lead") {
		t.Fatalf("any conclusion naming the lead member is refused: %d %s", w.Code, w.Body.String())
	}
	if f.merges != 0 || f.records != 0 {
		t.Fatalf("nothing published: %+v", f)
	}
}
