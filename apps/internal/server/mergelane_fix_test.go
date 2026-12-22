package server

// Red-line tests for the second batch of verified merge-queue defects of
// issue #569: a corrupt decision record must fail the lane closed instead
// of hiding a position, the persisted queue head must advance through Get
// alone when the host list cannot serve it, an exact published base is
// never replaced by a drifted live one, PR identity is judged against the
// PriorPR snapshot the candidate parked with, rounds whose formal support
// includes design-reset settlements or specialist scopes return to a real
// review, a delivery-rule change is refused before any dispatch or
// publish, and a published candidate whose PR died externally releases
// its position with a bounded, queryable cause.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// driftHost models a target that moved behind the server's base view: the
// PR lookups report the newer base while Base() serves its entries in
// order — the shape a real host takes between the publish's tip check and
// a later confirmation read.
type driftHost struct {
	*fixture
	lookupBase   string   // the base SHA every lookup reports
	baseSequence []string // Base() returns these in order, the last repeats
	baseCalls    int
}

func (d *driftHost) Base(context.Context) (string, error) {
	i := d.baseCalls
	if i >= len(d.baseSequence) {
		i = len(d.baseSequence) - 1
	}
	d.baseCalls++
	return d.baseSequence[i], nil
}

func (d *driftHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	pr, err := d.fixture.Lookup(ctx, id, branch)
	if err != nil {
		return pr, err
	}
	if d.lookupBase != "" {
		pr.Base = d.lookupBase
	}
	return pr, nil
}

// publishLostHost records the publish remotely, then loses both the
// response and the first confirmation read: the write's outcome is
// unknown, exactly like a lost publish receipt on the real host.
type publishLostHost struct {
	*fixture
	lostLeft int
}

func (l *publishLostHost) Publish(ctx context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	pr, _ := l.fixture.Publish(ctx, i, b, h, a, s)
	return pr, errors.New("publish lost")
}

func (l *publishLostHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	if l.lostLeft > 0 && l.fixture.pr.ID != "" {
		l.lostLeft--
		return p.PR{}, errors.New("lookup lost")
	}
	return l.fixture.Lookup(ctx, id, branch)
}

// The lane is fail-closed: a decision record that cannot be parsed may be
// a position nobody can see, so the whole scan refuses instead of letting
// any candidate silently jump the unreadable slot.
func TestQueueCorruptDecisionRecordFailsClosed(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	// The parked head dispatches first; the second candidate parks behind
	// the live verify job.
	parkOne(t, s, f, pr)
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" {
		t.Fatalf("the head dispatches: %+v %v", vj, err)
	}
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	candidateFile(t, pr, "two.txt", "two")
	j2, r2 := readyFor(t, s, "2", "two.txt")
	advance(t, f, pr, "base1", "1")
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	// An unreadable record appears in the same decision namespace — a
	// truncated or foreign blob.
	garbage := filepath.Join(t.TempDir(), "garbage")
	if err := os.WriteFile(garbage, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	blob := gitTest(t, pr.Path, "hash-object", "-w", garbage)
	gitTest(t, pr.Path, "update-ref", "refs/clickvibe/decisions/"+hash("ghost"), blob)
	if _, err := s.Claim(ctx); err == nil {
		t.Fatal("an unreadable decision record must fail the lane closed")
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("nothing may merge while a position is unreadable: %+v", f)
	}
	if slot := laneOf(t, pr, "opaque"); slot == nil || slot.Stage != laneVerify {
		t.Fatalf("the head keeps its dispatched position, it does not jump: %+v", slot)
	}
	if slot := laneOf(t, pr, "2"); slot == nil {
		t.Fatal("the parked candidate keeps its position")
	}
}

// The queue head advances from its persisted decision record through Get
// alone: a host whose issue list hides the head — capped, filtered, or
// stale — can never strand a published candidate waiting on its checks.
func TestQueueHeadPendingChecksAdvancesWithoutHostList(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f, state: "pending"}
	s.hosts[pr.Name] = gate
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatal("the head must wait for its hosted checks")
	}
	// The checks turn green while the host list serves nothing at all.
	// The pending wait's first retry backs off a positive interval like
	// every wait; the clock moves to it.
	gate.state = ""
	real := s.now
	restarted, err := New(s.root, []p.Project{pr}, map[string]p.Host{pr.Name: &listlessHost{fixture: gate.fixture}}, true)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = func() time.Time { return real().Add(waitBackoff(1, "checks") + time.Minute) }
	if _, err := restarted.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 || !f.issues[0].Closed {
		t.Fatalf("the persisted queue head must advance without the host list: %+v", f)
	}
}

// The publish verified one exact base; a live lookup that names a newer
// base never replaces it. The synthesized candidate re-queues for a fresh
// re-verification on the moved target instead of merging on a base its
// checks never ran on.
func TestQueuePublishedBaseDriftRequeuesInsteadOfMerging(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	dispatchBase := vj.Base
	// The target moves behind the running job; the confirmation read
	// reports the moved base, while the server's first base read this turn
	// still sees the dispatch baseline.
	advance(t, f, pr, "base1", "1")
	drift := &driftHost{fixture: f, lookupBase: f.base, baseSequence: []string{dispatchBase, f.base}}
	s.hosts[pr.Name] = drift
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	// The synthesized candidate parks for a fresh approval first (#667);
	// the approval of the exact synthesis then issues the merge whose
	// authoritative base read reports the moved target and re-queues the
	// candidate with its exact provenance.
	approveSynth(t, s, pr, "opaque", syn)
	if f.merges != 0 || f.closes != 0 || f.records != 0 {
		t.Fatalf("a drifted base must not merge or record a review: %+v", f)
	}
	d, err := readDecision(ctx, pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if d.Hold != "queue" || d.Delivery != nil || d.Lane == nil {
		t.Fatalf("the candidate must re-queue on the moved target: %+v", d)
	}
	if d.Lane.Base != dispatchBase || d.Lane.Head != syn {
		t.Fatalf("the re-queued candidate keeps its exact provenance: %+v", d.Lane)
	}
	// The next turn synthesizes onto the moved tip: no record pretends the
	// stale synthesis was verified there.
	s.hosts[pr.Name] = f
	vj2, err := s.Claim(ctx)
	if err != nil || vj2.Queue == nil || vj2.Base != f.base || vj2.Base == dispatchBase {
		t.Fatalf("the moved target demands a fresh synthesis: %+v %v", vj2, err)
	}
	syn2 := synth(t, pr, vj2.Base, vj2.Head, j.Branch)
	if err := s.Finish(ctx, vj2.Claim, verifyResult(r, syn2)); err != nil {
		t.Fatal(err)
	}
	// The identical patch re-synthesized purely on the moved tip inherits
	// the carried fresh approval (#667) and merges without another click:
	// the fresh approval bound the exact synthesis on its own baseline, and
	// the pure mechanical advance keeps the whole approved change.
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the re-synthesis must inherit the carried approval and merge: %+v", f)
	}
	d2 := readDecisionOr(t, ctx, pr, "opaque")
	if d2.Hold != "closed" || d2.Delivery == nil || d2.Delivery.PR.Head != syn2 {
		t.Fatalf("the delivery closed on the exact inherited synthesis: %+v", d2)
	}
	// The inherited authorization keeps the exact approval binding: the
	// synthesized head the human approved, on the baseline it was approved
	// against, with its channel credentials — never a fabricated review.
	if a := d2.Delivery.Approval; a == nil || a.Head != syn || a.Base != dispatchBase ||
		a.Source != "web" || a.Actor != "web:basic:alice" || a.RequestID != "req-synth-667" {
		t.Fatalf("the inherited trace must keep the exact approved synthesis binding: %+v", a)
	}
	if d2.Delivery.Queue == nil || d2.Delivery.Queue.Origin != r.Head || d2.Delivery.Queue.Synth != syn2 ||
		d2.Delivery.Queue.SynthBase != f.base {
		t.Fatalf("the derivation must name the reviewed origin and the final synthesis: %+v", d2.Delivery.Queue)
	}
	// The audit keeps the full derivation: the approved synthesis, its
	// baseline, the final synthesis and the no-difference verdict.
	var inherited *p.Event
	for _, e := range deliveryAuditEvents(t, s, pr, "opaque") {
		if e.To == "queue/noted" && strings.Contains(e.Text, "沿用原人工批准") && strings.Contains(e.Text, syn2) {
			inherited = &e
		}
	}
	if inherited == nil || inherited.Candidate != syn2 || !strings.Contains(inherited.Text, syn) ||
		!strings.Contains(inherited.Text, "免二次审批") {
		t.Fatalf("the inheritance audit must record the approved synthesis and the final one: %+v", inherited)
	}
}

func TestQueueRecoverStalePRBaseAfterLostPublish(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	s.hosts[pr.Name] = &publishLostHost{fixture: f, lostLeft: 1}
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err == nil {
		t.Fatal("expected unconfirmed publish")
	}
	// Lookup still reports the original PR base. The first authoritative
	// read fails, so recovery must wait without replaying the write.
	f.pr.Base = r.Review.Base
	s.hosts[pr.Name] = &flakyBase{fixture: f, failNext: 1}
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Rewrite || d.Delivery == nil || d.Delivery.Pending != "publish" || d.Delivery.PR.Base != vj.Base || f.merges != 0 {
		t.Fatalf("lost target read must retain the exact pending publish: %+v", d)
	}
	advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
	if next, err := s.Claim(ctx); err != nil || next.Claim != "" {
		t.Fatalf("recovery dispatched another job: %+v %v", next, err)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.PR.Head != syn || f.merges != 0 {
		t.Fatalf("the recovered publish parks for its fresh approval: %+v", d)
	}
	approveSynth(t, s, pr, j.Issue.ID, syn)
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || f.merges != 1 || f.records != 0 || f.pr.Head != syn || f.pr.Base != r.Review.Base {
		t.Fatalf("expected the original synthesis to merge without republishing: %+v %+v", d, f.pr)
	}
}

func TestQueueDoesNotResynthesizeOnUnchangedTarget(t *testing.T) {
	for _, phase := range []string{"publish", "merge"} {
		t.Run(phase, func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			j, r := parkOne(t, s, f, pr)
			ctx := t.Context()
			vj, err := s.Claim(ctx)
			if err != nil || vj.Queue == nil {
				t.Fatal(vj, err)
			}
			syn := synth(t, pr, vj.Base, r.Head, j.Branch)
			// ErrBaseChanged re-parks the synthesis, but the tip never moved.
			s.hosts[pr.Name] = advancingHost{f, phase == "publish", vj.Base}
			if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
				t.Fatal(err)
			}
			// The synthesized candidate parks for its fresh approval before the
			// merge (#667); approving the exact synthesis re-drives the merge
			// whose ErrBaseChanged re-park this scenario exercises. The publish
			// phase re-parks during the publish write itself, before any
			// approval hold.
			if phase == "merge" {
				approveSynth(t, s, pr, j.Issue.ID, syn)
			}
			restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
			if err != nil {
				t.Fatal(err)
			}
			next, err := restarted.Claim(ctx)
			if err != nil || next.Queue != nil || next.Head != syn || next.Handoff == nil || next.Handoff.Queue == nil ||
				next.Handoff.Queue.Synth != syn || next.Handoff.Queue.SynthBase != vj.Base {
				t.Fatalf("expected a handoff with the existing synthesis: %+v %v", next, err)
			}
			if laneOf(t, pr, j.Issue.ID) != nil || f.merges != 0 || f.closes != 0 {
				t.Fatal("the unchanged target must release the lane without delivery")
			}
		})
	}
}

// The same refusal on the recovery path: a publish whose receipt was lost
// stays pending, and a restart whose confirmation read names a drifted
// base re-queues the candidate instead of resuming the merge chain.
func TestQueueRestartRecoveryRequeuesDriftedBase(t *testing.T) {
	s, f, pr, root := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	dispatchBase := vj.Base
	lost := &publishLostHost{fixture: f, lostLeft: 1}
	s.hosts[pr.Name] = lost
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err == nil {
		t.Fatal("the lost publish must surface as uncertain")
	}
	d, err := readDecision(ctx, pr, "opaque")
	if err != nil || d.Delivery == nil || d.Delivery.Pending != "publish" {
		t.Fatalf("the unknown publish stays pending for recovery: %+v %+v", d.Delivery, err)
	}
	// Restart: the target moved while the receipt was lost, and the
	// confirmation read reports the drifted base.
	advance(t, f, pr, "base1", "1")
	drift := &driftHost{fixture: f, lookupBase: f.base, baseSequence: []string{f.base}}
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: drift}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.records != 0 {
		t.Fatalf("recovery must not resume the chain over a drifted base: %+v", f)
	}
	if d.Hold != "queue" || d.Delivery != nil || d.Lane == nil || d.Lane.Base != dispatchBase {
		t.Fatalf("recovery must re-queue the candidate on the moved target: %+v", d)
	}
}

// PR identity is judged against the PriorPR snapshot the candidate parked
// with: a normal rework's remote PR head legitimately predates the local
// candidate, and a candidate standing on such a PR must still dispatch.
func TestQueueTurnChecksPRIdentityAgainstPriorSnapshot(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	// An earlier pushed rework commit exists as the remote PR's head; the
	// candidate is the local commit on top of it, not yet published.
	oldHead := gitTest(t, pr.Path, "rev-parse", "refs/heads/main")
	f.pr = p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: oldHead, Base: oldHead}
	j, r := readyFor(t, s, "opaque", "one.txt")
	if j.PriorPR.ID != "pr" || j.PriorPR.Head != oldHead {
		t.Fatalf("the claim must carry the standing PR snapshot: %+v", j.PriorPR)
	}
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" {
		t.Fatalf("a standing PR whose head predates the candidate must still dispatch: %+v %v", vj, err)
	}
}

// A branch moved externally is refused even when the PR record's head
// matches the moved tip: the tolerance for a head equal to the moved tip
// must not let an external move pose as the queued candidate.
func TestQueueExternalBranchMoveWithMatchingPRHeadReturns(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	// The branch is force-moved to an unrelated tip; the PR record names
	// exactly that moved tip.
	moved := gitTest(t, pr.Path, "commit-tree", gitTest(t, pr.Path, "rev-parse", "refs/heads/main^{tree}"), "-p", r.Review.Base, "-m", "external move")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, moved)
	f.pr = p.PR{ID: "pr", Branch: j.Branch, Head: moved, Base: r.Review.Base}
	next, err := s.Claim(ctx)
	if err != nil || next.Queue != nil || next.Issue.ID != "opaque" || next.Handoff == nil {
		t.Fatalf("an externally moved branch must return to a team round: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "外部") {
		t.Fatalf("the return must name the external move: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the lane position is released: %+v", slot)
	}
}

// The same refusal when the moved tip was merged: a merged PR whose head
// is the externally moved tip is never the queued candidate, and the
// issue holds for its human instead of closing over foreign work.
func TestQueueMergedMovedTipHoldsForHuman(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	moved := gitTest(t, pr.Path, "commit-tree", gitTest(t, pr.Path, "rev-parse", "refs/heads/main^{tree}"), "-p", r.Review.Base, "-m", "external move")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, moved)
	f.pr = p.PR{ID: "pr", Branch: j.Branch, Head: moved, Base: r.Review.Base, Merged: true}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim != "" {
		t.Fatalf("a merged moved tip resolves nothing claimable: %+v %v", next, err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a foreign merged tip must not close the issue: %+v", f)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "needs_input" {
		t.Fatalf("the issue holds for human reconciliation: %+v %v", it, err)
	}
	if d, _ := readDecision(ctx, pr, "opaque"); d.Lane != nil {
		t.Fatalf("the foreign merge releases the position: %+v", d.Lane)
	}
}

// settleSpecialistRound is a formally delegated specialist recheck that
// settles a design reset on the exact candidate it judged.
func settleSpecialistRound(round int, r p.Result) p.Review {
	return p.Review{Round: round, Decision: "approve", Kind: p.KindSpecialist,
		Assigned: "retry semantics", Scope: "retry semantics", Invite: round,
		Message: "recheck done", Head: r.Review.Head, Base: r.Review.Base, Digest: r.Review.Digest,
		Reviewer: "builtin", Guidance: "aa110001",
		Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Status: p.StatusResolved, Basis: "rechecked"}}}
}

// A round whose formal support includes a design-reset settlement can be
// carried by no mechanical synthesis: the settlement binds the exact
// candidate it judged, and the queue returns the round to a real review
// instead of inheriting it.
func TestQueueResetSettledRoundReturnsToReview(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	_, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	d, err := readDecision(ctx, pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	// The Lead opens a design reset on the parked candidate and a formally
	// delegated specialist recheck settles it on this exact candidate: the
	// settlement lifts the reset here — and on no other commit.
	d.Rounds = append(d.Rounds,
		p.Review{Decision: p.DecisionReset, Round: len(d.Rounds) + 1, Message: "opened", Member: "lead",
			Head: r.Review.Head, Base: r.Review.Base, Digest: r.Review.Digest,
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Status: p.StatusOpen}}},
		settleSpecialistRound(len(d.Rounds)+2, r))
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.Queue != nil {
		t.Fatalf("a reset-settled round must return to a real review, never a verify job: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "重置") {
		t.Fatalf("the return must name the settled reset: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the queue position is released: %+v", slot)
	}
	if f.merges != 0 {
		t.Fatalf("nothing may merge on a settled-reset basis: %+v", f)
	}
}

// The same red line for same-round formal specialist scopes: their
// approvals bind the exact candidate they judged, and a mechanical
// synthesis can neither re-run them nor inherit them.
func TestQueueSpecialistScopeRoundReturnsToReview(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	_, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	d, err := readDecision(ctx, pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	unit := len(d.Rounds) + 1
	d.Rounds = append(d.Rounds,
		p.Review{Decision: p.DecisionInvite, Round: unit, Message: "invite specialist",
			Assignments: []p.ReviewAssignment{{Member: "sp1", Kind: p.KindSpecialist, Scope: "auth"}}},
		p.Review{Round: unit + 1, Decision: "approve", Kind: p.KindSpecialist, Invite: unit,
			Assigned: "auth", Message: "scope approved", Member: "sp1",
			Head: r.Review.Head, Base: r.Review.Base, Digest: r.Review.Digest})
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.Queue != nil {
		t.Fatalf("a specialist-scoped round must return to a real review: %+v %v", next, err)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the queue position is released: %+v", slot)
	}
	if f.merges != 0 {
		t.Fatalf("nothing may merge on a specialist-scope basis: %+v", f)
	}
}

// A plain structured delivery round — no settlements, no scopes — still
// re-verifies mechanically: the red lines above never widen into a ban on
// the queue itself.
func TestQueuePlainStructuredRoundStillReverifies(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	ctx := t.Context()
	structured := r.Review
	structured.Round, structured.Reviewer, structured.Guidance = 1, "builtin", "aa110001"
	structured.Acceptance, structured.Evidence, structured.Architecture = "meets", "checked", "sound"
	if w := execCall(t, s, "review", j.Claim, structured); w.Code != 200 {
		t.Fatalf("record the structured round: %d %s", w.Code, w.Body.String())
	}
	// The target moves before the round delivers: the candidate parks with
	// its structured round as the carried approval basis.
	advance(t, f, pr, "base0", "0")
	r.Review = structured
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" {
		t.Fatalf("a plain structured round still re-verifies: %+v %v", vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	approveSynth(t, s, pr, "opaque", syn)
	if f.merges != 1 {
		t.Fatalf("the structured round's candidate merges after re-verification: %+v", f)
	}
}

// A delivery-rule change is refused before anything is written: the
// candidate parked under one policy never dispatches a verify job, never
// publishes a synthesis and never reaches an approval hold under a
// changed rule — the round leaves the queue and re-runs as a real team
// round, whose own delivery still needs the fresh exact approval.
func TestQueuePolicyAndManualRejudgedAfterRestart(t *testing.T) {
	s, f, pr, root := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	manual := pr
	manual.Manual = true
	restarted, err := New(root, []p.Project{manual}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	next, err := restarted.Claim(t.Context())
	if err != nil || next.Claim == "" || next.Queue != nil || next.Issue.ID != "opaque" {
		t.Fatalf("the rule change must leave the queue before any dispatch: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "交付规则") {
		t.Fatalf("the return must name the rule change: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the queue position is released: %+v", slot)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("nothing may publish or merge on the parked round: %+v", f)
	}
	// The re-run is a real team round under the new rules; the old
	// candidate's approval is dead and cannot merge anything.
	if next.Head != r.Head {
		t.Fatalf("the team round must stand on the parked candidate: %+v", next)
	}
	tree := gitTest(t, pr.Path, "rev-parse", "refs/heads/main^{tree}")
	newHead := gitTest(t, pr.Path, "commit-tree", tree, "-p", f.base, "-m", "reworked under new rules")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, newHead)
	r2 := p.Result{Status: "ready", Summary: "reworked", Head: newHead,
		Review: p.Review{Decision: "approve", Message: "ok new", Head: newHead, Base: f.base, Digest: next.Digest}}
	if err := restarted.Finish(t.Context(), next.Claim, r2); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(t.Context(), pr, "opaque")
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized || d.Delivery.PR.Head != newHead {
		t.Fatalf("the reworked delivery waits for a fresh approval under the manual rule: %+v", d.Delivery)
	}
	if err := restarted.Act(t.Context(), p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head}); err == nil {
		t.Fatal("the old candidate's approval must not merge the reworked candidate")
	}
	if err := restarted.Act(t.Context(), p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: newHead}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the exact fresh approval merges: %+v", f)
	}
}

// The same refusal without a restart: a verify job still in flight when
// the delivery rules change is judged against the project the server
// holds right now — the stale lease's snapshot never publishes.
func TestQueuePolicyChangeDuringVerifyRefusesPublish(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	_, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, vj.Branch)
	changed := pr
	changed.Checks = [][]string{{"sh", "-c", "true"}}
	s.projects[pr.Name] = changed
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a changed rule must not publish or merge: %+v", f)
	}
	if tip := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+vj.Branch); tip != r.Head {
		t.Fatalf("the task branch must keep the reviewed candidate: %s", tip)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Delivery != nil || d.Lane != nil || d.Handoff == nil || !strings.Contains(d.Handoff.Reason, "交付规则") {
		t.Fatalf("the round returns to the Lead before any write: %+v", d)
	}
}

// A runner lease claimed under one delivery policy never delivers under
// another: the server judges the finished round against the project it
// holds now, and a changed rule returns the round to the Lead instead of
// publishing evidence produced under the old rules.
func TestFinishRuleChangeMidRoundReturnsToLead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	changed := pr
	changed.Checks = [][]string{{"sh", "-c", "true"}}
	s.projects[pr.Name] = changed
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 || f.records != 0 {
		t.Fatalf("a changed rule must not deliver the stale round: %+v", f)
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Handoff.Reason, "交付规则") {
		t.Fatalf("the round returns to the Lead with its facts: %+v", d)
	}
}

// A published candidate whose PR was externally closed never holds its
// lane position forever: the recovery reads the truth, releases the
// position and keeps a bounded, queryable cause for the human.
func TestQueueExternallyClosedPublishedPRReleasesPosition(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f, state: "pending"}
	s.hosts[pr.Name] = gate
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(t.Context(), pr, "opaque")
	if err != nil || d.Lane == nil {
		t.Fatalf("the pending checks hold the position: %+v %+v", d.Lane, err)
	}
	// The PR is closed externally while the checks are pending. The
	// pending wait's positive backoff passes under the simulated clock.
	f.pr.Closed = true
	advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
	if _, err := s.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(t.Context(), pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if d.Lane != nil {
		t.Fatalf("an externally closed PR must release the queue position: %+v", d.Lane)
	}
	if d.Detail == "" || len([]rune(d.Detail)) > 600 {
		t.Fatalf("the cause stays queryable and bounded: %+v", d)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("the dead delivery writes nothing: %+v", f)
	}
	// The standing closed PR holds the issue for human verification.
	if _, err := s.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(t.Context(), pr.Name, "opaque")
	if err != nil || it.Status != "needs_input" {
		t.Fatalf("the human sees the closed PR: %+v %v", it, err)
	}
}

// The pending candidates of one claim are each advanced at most once: the
// lane step that resolves the head is not repeated by the scheduling scan
// in the same round. Three PR reads are the resolution's own: one to
// resolve the pending state, one inside the land that completes it, and
// one to confirm the merge it performed.
func TestNoRepeatLaneRecoveryWithinOneClaim(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f, state: "pending"}
	s.hosts[pr.Name] = gate
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	gate.state = ""
	counting := &countingLookupHost{gated: gate}
	s.hosts[pr.Name] = counting
	advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
	if _, err := s.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the head resolves in one bounded step: %+v", f)
	}
	if counting.lookups != 3 {
		t.Fatalf("the pending head must be resolved by one recovery step, got %d lookups", counting.lookups)
	}
}

type countingLookupHost struct {
	*gated
	lookups int
}

func (c *countingLookupHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	c.lookups++
	return c.gated.Lookup(ctx, id, branch)
}
