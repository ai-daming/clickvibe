package server

// Focused regression tests for the verified merge-queue defects of issue
// #569: the lane must be rebuilt from the persisted decision refs alone,
// queue positions are taken only when a candidate actually enters the
// queue and are never reused after a return, an admitted job must reach
// its Runner even when unrelated records fail, external PR changes and
// target moves during the verification window must never be published
// over, delivery-rule changes leave the queue before any publish, unread
// human feedback is never silently marked read, machine diagnostics stay
// redacted and single-line, and a composite re-synthesis of an already
// synthesized candidate merges under the original review's provenance.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// listlessHost hides every issue from List while Get still serves the
// truth — the shape a GitHub project takes once its issue list is capped
// or filtered: the lane must not depend on it at all.
type listlessHost struct {
	*fixture
}

func (l *listlessHost) List(context.Context) ([]p.Issue, error) { return nil, nil }

// failingLookupHost fails the first n PR lookups, the shape of a lost read
// while a pending delivery is being resolved.
type failingLookupHost struct {
	*fixture
	left int
}

func (f *failingLookupHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	if f.left > 0 {
		f.left--
		return p.PR{}, errors.New("lookup lost")
	}
	return f.fixture.Lookup(ctx, id, branch)
}

// parkOne parks one reviewed candidate of the fixture's first issue and
// returns its result plus the parked decision facts.
func parkOne(t *testing.T, s *Server, f *fixture, pr p.Project) (p.Job, p.Result) {
	t.Helper()
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	return j, r
}

// approveSynth gives the synthesized queue candidate the fresh human
// approval it owes: with the neither-side-gated exception removed (#667),
// a synthesized candidate without an inheritable original approval parks
// for a fresh approval even on an unprotected project — the plain
// non-synthesized auto-policy flow stays untouched. The precondition pins
// the fail-closed hold the invariant requires before the approval lands.
func approveSynth(t *testing.T, s *Server, pr p.Project, issue, syn string) {
	t.Helper()
	ctx := t.Context()
	d := readDecisionOr(t, ctx, pr, issue)
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized || d.Delivery.PR.Head != syn {
		t.Fatalf("the synthesized candidate must wait for a fresh approval: hold=%s delivery=%+v", d.Hold, d.Delivery)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: issue, Head: syn,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-synth-667"}); err != nil {
		t.Fatalf("approve the synthesized candidate: %v", err)
	}
}

// approveSynthHeld asserts only the fail-closed approval hold of a
// synthesized queue candidate (#667), without approving it: for scenarios
// whose approval-time merge is refused by design.
func approveSynthHeld(t *testing.T, s *Server, pr p.Project, issue, syn string) {
	t.Helper()
	d := readDecisionOr(t, t.Context(), pr, issue)
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized || d.Delivery.PR.Head != syn {
		t.Fatalf("the synthesized candidate must wait for a fresh approval: hold=%s delivery=%+v", d.Hold, d.Delivery)
	}
}

// The lane is rebuilt from the decision records alone: a host whose issue
// list hides the parked issue — capped, filtered or read through a stale
// view — can never hide a position or hand it to another candidate.
func TestQueueLaneScansPersistedDecisionsWithoutHostList(t *testing.T) {
	s, f, pr, root := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: &listlessHost{fixture: f}}, true)
	if err != nil {
		t.Fatal(err)
	}
	vj, err := restarted.Claim(t.Context())
	if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" || vj.Head != r.Head {
		t.Fatalf("the lane must dispatch from persisted decisions without the host list: %+v %v", vj, err)
	}
	if vj.Branch != j.Branch {
		t.Fatalf("the persisted position must name the issue's own branch: %+v", vj)
	}
}

// A withdrawn candidate re-enters the queue behind the candidates that
// entered meanwhile: an expired position is never reused, so the returned
// issue cannot jump over the head that took its turn.
func TestQueueWithdrawnCandidateRequeuesBehindNewerPositions(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	r1, vj, _, _ := parkTwo(t, f, pr, s)
	ctx := t.Context()
	// The head's re-verification conflicts: the position is released.
	failed := p.Result{Status: "failed", Summary: "queue verify: conflict between " + short2(r1.Review.Base) + " and " + short2(r1.Head) + ": one.txt"}
	if err := s.Finish(ctx, vj.Claim, failed); err != nil {
		t.Fatal(err)
	}
	// The second candidate now holds the older position and dispatches.
	vj2, err := s.Claim(ctx)
	if err != nil || vj2.Queue == nil || vj2.Issue.ID != "2" {
		t.Fatalf("the surviving candidate takes the turn: %+v %v", vj2, err)
	}
	// The returned issue re-integrates through a real team round.
	team, err := s.Claim(ctx)
	if err != nil || team.Claim == "" || team.Issue.ID != "opaque" || team.Queue != nil {
		t.Fatalf("the returned issue goes through a fresh team round: %+v %v", team, err)
	}
	// The same reviewed candidate stands again against the moved target.
	r3 := p.Result{Status: "ready", Summary: "done again", Head: team.Head,
		Review: p.Review{Decision: "approve", Message: "ok again", Head: team.Head, Base: r1.Review.Base, Digest: team.Digest}}
	if err := s.Finish(ctx, team.Claim, r3); err != nil {
		t.Fatal(err)
	}
	d2, err := readDecision(ctx, pr, "2")
	if err != nil || d2.Seq <= 0 {
		t.Fatalf("the surviving candidate keeps its recorded position: %+v %v", d2.Seq, err)
	}
	dO, err := readDecision(ctx, pr, "opaque")
	if err != nil || dO.Lane == nil {
		t.Fatalf("the returned candidate re-parks: %+v %v", dO.Lane, err)
	}
	if dO.Seq <= d2.Seq {
		t.Fatalf("a re-parked candidate must take a fresh position behind %d, got %d", d2.Seq, dO.Seq)
	}
	// While the second candidate's verification is still live, the returned
	// candidate must not start a second concurrent job: the head is the
	// second candidate until it resolves.
	next, err := s.Claim(ctx)
	if err != nil || next.Claim != "" {
		t.Fatalf("the live head stays ahead of the re-parked candidate: %+v %v", next, err)
	}
}

// A PR that claims a merge of the exact candidate but into another target
// is not a delivery: the round returns to the Lead, nothing closes.
func TestQueueExternalMergeIntoOtherTargetReturnsToLead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	// A foreign branch takes the candidate: the PR record says merged, but
	// the project's target never received the commit.
	foreign := t.TempDir()
	gitTest(t, foreign, "clone", "--shared", "--no-checkout", pr.Path, ".")
	gitTest(t, foreign, "checkout", "--detach", r.Review.Base)
	gitTest(t, foreign, "merge", "--no-ff", "--no-edit", r.Head)
	stip := gitTest(t, foreign, "rev-parse", "HEAD")
	gitTest(t, pr.Path, "fetch", foreign, "HEAD")
	gitTest(t, pr.Path, "update-ref", "refs/heads/staging", stip)
	f.pr = p.PR{ID: "pr", Branch: j.Branch, Head: r.Head, Base: stip, Merged: true}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim != "" {
		t.Fatalf("a foreign-target merge resolves nothing claimable: %+v %v", next, err)
	}
	if f.closes != 0 || f.issues[0].Closed {
		t.Fatalf("the candidate must not close over another target's merge: %+v", f)
	}
	// The unverifiable merge record keeps the issue for human
	// reconciliation: a returned round never re-enters the queue over a
	// PR truth the target cannot confirm.
	again, err := s.Claim(ctx)
	if err != nil || again.Claim != "" {
		t.Fatalf("the unverifiable merge holds the issue for its human: %+v %v", again, err)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "needs_input" {
		t.Fatalf("the issue waits for human reconciliation: %+v %v", it, err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Handoff == nil || d.Lane != nil {
		t.Fatalf("the round returned with its facts and no position: %+v", d)
	}
}

// The PR the dispatch saw is the write's precondition: a PR established,
// replaced or closed externally while the checks ran is never published
// over — the verified synthesis returns to the Lead instead.
func TestQueueFinishRefusesExternallyChangedPR(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.PriorPR.ID != "" {
		t.Fatalf("the dispatch records the PR truth it saw: %+v %v", vj.PriorPR, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	// The task branch holds the exact reviewed candidate; only the PR
	// record moved underneath the running job.
	f.pr = p.PR{ID: "external", Branch: j.Branch, Head: r.Head, Base: f.base, Closed: true}
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if tip := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+j.Branch); tip != r.Head {
		t.Fatalf("nothing may publish over an externally changed PR: %s", tip)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Delivery != nil || d.Lane != nil || d.Handoff == nil {
		t.Fatalf("the round returns to the Lead with its facts: %+v", d)
	}
}

// The same refusal for a PR established out of nowhere while the candidate
// — never published — sat parked.
func TestQueueFinishRefusesPRCreatedDuringVerify(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	f.pr = p.PR{ID: "surprise", Branch: j.Branch, Head: r.Head, Base: f.base}
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("an external PR must not be extended into a delivery: %+v", f)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Delivery != nil || d.Handoff == nil {
		t.Fatalf("the round returns to the Lead: %+v", d)
	}
}

// A delivery-rule change that the mechanical job cannot re-judge — here
// the project's required checks — leaves the queue before any dispatch or
// publish: the candidate returns to a real team round under the new rules.
func TestQueueRuleChangeWhileParkedLeavesQueue(t *testing.T) {
	s, f, pr, root := setup(t, false)
	parkOne(t, s, f, pr)
	ruled := pr
	ruled.Checks = [][]string{{"sh", "-c", "test -f one.txt"}}
	changed := ruled
	changed.Checks = append(append([][]string{}, ruled.Checks...), []string{"sh", "-c", "true"})
	restarted, err := New(root, []p.Project{changed}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	next, err := restarted.Claim(t.Context())
	if err != nil || next.Queue != nil || next.Handoff == nil {
		t.Fatalf("a changed check set must return to a team round, never a verify job: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "交付规则") {
		t.Fatalf("the return must name the rule change: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the queue position is released: %+v", slot)
	}
}

// A human comment that arrives while the candidate is parked is unread:
// the queue dispatch must not swallow it into the job's read state, and
// the round returns to the Lead to judge it.
func TestQueueUnreadCommentWhileParkedReturnsToLead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	parkOne(t, s, f, pr)
	f.comments = map[string][]p.Comment{"opaque": {{Role: "user", Text: "验收标准已变更，请先读这条留言。"}}}
	next, err := s.Claim(t.Context())
	if err != nil || next.Queue != nil || next.Handoff == nil {
		t.Fatalf("unread human feedback returns the round to the Lead: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "留言") {
		t.Fatalf("the return must name the unread feedback: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the queue position is released: %+v", slot)
	}
}

// The platform's own notices are not human feedback: a system-role entry
// on the host must not block the dispatch.
func TestQueueSystemNoticeWhileParkedDoesNotBlock(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	parkOne(t, s, f, pr)
	f.comments = map[string][]p.Comment{"opaque": {{Role: "system", Text: "queue notice"}}}
	next, err := s.Claim(t.Context())
	if err != nil || next.Queue == nil || next.Issue.ID != "opaque" {
		t.Fatalf("a system notice must not hold the lane: %+v %v", next, err)
	}
}

// Project eligibility is re-judged before the verified synthesis publishes:
// a candidate that stopped being admitted during the verification returns
// to the Lead instead of merging.
func TestQueueEligibilityChangeDuringVerifyRefusesPublish(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	f.issues[0].Labels = []string{"clickvibe:ignore"}
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("an ineligible candidate must not merge: %+v", f)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Delivery != nil || d.Handoff == nil {
		t.Fatalf("the round returns to the Lead: %+v", d)
	}
}

// A failed re-verification's cause is machine output: it travels redacted,
// single-line and bounded into the decision record.
func TestQueueVerifyFailureDiagnosticIsRedactedAndSingleLine(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	leak := "check failed\nAuthorization: Bearer ghp_AAAABBBBCCCCDDDDEEEEFFFF1234\n" + strings.Repeat("detail ", 120)
	failed := p.Result{Status: "failed", Summary: leak}
	if err := s.Finish(ctx, vj.Claim, failed); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Handoff == nil {
		t.Fatalf("the failed round keeps its facts: %+v", d)
	}
	reason := d.Handoff.Reason
	if strings.Contains(reason, "\n") {
		t.Fatalf("the diagnostic must be single-line: %q", reason)
	}
	if strings.Contains(reason, "ghp_") {
		t.Fatalf("the diagnostic must be redacted: %q", reason)
	}
	if len([]rune(reason)) > 600 {
		t.Fatalf("the diagnostic must stay bounded: %d runes", len([]rune(reason)))
	}
}

// A machine re-verification that returned to the Lead keeps its derivation
// distinct: the handoff names the reviewed candidate the round stands on
// and the synthesized candidate the checks actually ran on.
func TestQueueDerivedReturnCarriesDerivationInHandoff(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f, state: ""}
	s.hosts[pr.Name] = gate
	j, r := parkOne(t, s, f, pr)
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
	// whose handoff carries the derivation (the refusal surfaces as the
	// approval's error).
	approveSynthHeld(t, s, pr, "opaque", syn)
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err == nil {
		t.Fatal("the failed hosted merge must refuse the approval")
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Handoff == nil {
		t.Fatalf("the failed round keeps its facts: %+v", d)
	}
	if d.Handoff.Head != r.Head || d.Handoff.Base != r.Review.Base {
		t.Fatalf("the handoff keeps the original review binding: %+v", d.Handoff)
	}
	if d.Handoff.Queue == nil || d.Handoff.Queue.Origin != r.Head ||
		d.Handoff.Queue.Synth != syn || d.Handoff.Queue.SynthBase != vj.Base {
		t.Fatalf("the handoff must name the exact machine derivation: %+v", d.Handoff.Queue)
	}
}

// A delivery-policy refusal while a candidate waits on its hosted checks
// releases the queue position: the refused round goes to the human, and
// the lane is not deadlocked behind a position nobody will ever resolve —
// the candidates behind it are processed again.
func TestQueuePolicyRefusalReleasesQueuePosition(t *testing.T) {
	d := t.TempDir()
	h := newFifoHost(t, d, "1", "2")
	pr := fifoProject("alpha", h)
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{pr.Name: h}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	h.ci[branch("1")] = "pending"
	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	// The second candidate parks behind the CI-pending head.
	j2, r2 := fifoClaim(t, s, "2", "b.txt", "b")
	h.base = gitTest(t, d, "commit-tree", gitTest(t, d, "rev-parse", "refs/heads/main^{tree}"), "-p", h.base, "-m", "advance")
	gitTest(t, d, "update-ref", "refs/heads/main", h.base)
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	d1, _ := readDecision(ctx, pr, "1")
	d2, _ := readDecision(ctx, pr, "2")
	if d1.Lane == nil || d2.Lane == nil || d2.Seq <= d1.Seq {
		t.Fatalf("the pending checks head holds position 1, the second parks behind: %+v %+v", d1.Lane, d2.Lane)
	}
	// The delivery rules change while both wait.
	changedPr := pr
	changedPr.Checks = [][]string{{"sh", "-c", "true"}}
	changed, err := New(s.root, []p.Project{changedPr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The CI-pending wait armed its next automatic retry; the simulated
	// clock moves to it so the claim re-drives the head into the refusal.
	real := s.now
	changed.now = func() time.Time { return real().Add(time.Minute) }
	if _, err := changed.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d1, _ = readDecision(ctx, pr, "1")
	if d1.Hold != "needs_input" || !strings.Contains(d1.Detail, "交付规则") {
		t.Fatalf("the policy refusal reaches the human: %+v", d1)
	}
	if d1.Lane != nil {
		t.Fatalf("the refused round must release its queue position: %+v", d1.Lane)
	}
	// The freed lane processes the candidate behind: it leaves the queue
	// for a real team round under the changed rules instead of stalling
	// forever behind the refused head.
	if len(h.mergeLog) != 0 {
		t.Fatalf("a refused policy merges nothing: %+v", h.mergeLog)
	}
	next, err := changed.Claim(ctx)
	if err != nil || next.Claim == "" || next.Issue.ID != "2" || next.Queue != nil || next.Handoff == nil {
		t.Fatalf("the candidate behind the refused head must be processed again: %+v %v", next, err)
	}
	if slot := laneOf(t, pr, "2"); slot != nil {
		t.Fatalf("the candidate left the queue: %+v", slot)
	}
	if h.issues[0].Closed || h.issues[1].Closed {
		t.Fatalf("a policy refusal closes nothing: %+v", h)
	}
}

// An admitted job reaches its Runner even when an unrelated record's
// recovery failed in the same claim: the lease is never silently dropped
// into an empty occupation.
func TestQueueClaimAdmittedJobSurvivesUnrelatedRecordFailure(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	ctx := t.Context()
	j1, r1 := ready(t, s)
	f.failMerge = true
	if err := s.Finish(ctx, j1.Claim, r1); err == nil {
		t.Fatal("the broken merge write must surface")
	}
	host := &failingLookupHost{fixture: f, left: 1}
	s.hosts[pr.Name] = host
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "2" {
		t.Fatalf("the admitted job must survive the unrelated failure: %+v %v", j, err)
	}
	again, err := s.Claim(ctx)
	if err != nil || again.Claim != "" {
		t.Fatalf("one claim admits one job: %+v %v", again, err)
	}
}

// A composite re-synthesis — the carried candidate is itself an accepted
// synthesis of the recorded review — dispatches with both baselines,
// merges under the original review's provenance, and documents the full
// derivation chain.
func TestQueueCompositeResynthesisMergesOnServer(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn1 := synth(t, pr, vj.Base, r.Head, j.Branch)
	// The target moves again while the record lands: the synthesized
	// candidate re-parks with its own baseline as the carried one.
	tree := gitTest(t, pr.Path, "rev-parse", "refs/heads/main^{tree}")
	parent := gitTest(t, pr.Path, "rev-parse", "refs/heads/main")
	next := gitTest(t, pr.Path, "commit-tree", tree, "-p", parent, "-m", "advance during publish")
	gitTest(t, pr.Path, "update-ref", "refs/heads/main", next)
	s.hosts[pr.Name] = advancingHost{fixture: f, atPublish: true, next: next}
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn1)); err != nil {
		t.Fatal(err)
	}
	vj2, err := s.Claim(ctx)
	if err != nil || vj2.Queue == nil || vj2.Issue.ID != "opaque" {
		t.Fatalf("the carried synthesis re-dispatches on the newer tip: %+v %v", vj2, err)
	}
	if vj2.Head != syn1 || vj2.Queue.CandidateBase != vj.Base || vj2.Queue.Review.Base != r.Review.Base {
		t.Fatalf("the composite dispatch carries the carried baseline and the reviewed baseline: %+v", vj2.Queue)
	}
	s.hosts[pr.Name] = f
	syn2 := synth(t, pr, vj2.Base, syn1, j.Branch)
	if err := s.Finish(ctx, vj2.Claim, verifyResult(r, syn2)); err != nil {
		t.Fatal(err)
	}
	approveSynth(t, s, pr, "opaque", syn2)
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the composite synthesis merges after full re-verification: %+v", f)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Delivery == nil || !d.Delivery.PR.Merged || d.Delivery.PR.Head != syn2 {
		t.Fatalf("the merged record binds the exact composite synthesis: %+v", d.Delivery)
	}
	if d.Delivery.Review.Head != r.Head || d.Delivery.Review.Base != r.Review.Base {
		t.Fatalf("the recorded review keeps its original binding: %+v", d.Delivery.Review)
	}
	if d.Delivery.Queue == nil || d.Delivery.Queue.Origin != r.Head || d.Delivery.Queue.Synth != syn2 {
		t.Fatalf("the derivation names the origin and the final synthesis: %+v", d.Delivery.Queue)
	}
}
