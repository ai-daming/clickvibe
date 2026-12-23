package server

// #769 regression tests: one issue's slow delivery step no longer holds
// the project. Finish carries only its issue's keyed authority across the
// slow publish; the merge guard is scoped to the lane transitions (the
// sequence assignment on parking, the FIFO judgment, the one merge write
// and its read-back) and excludes the close and notification. The tests
// gate on the host's own Publish and Merge calls, so every interleaving
// assertion below is deterministic in outcome.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// waitForEnter bounds every gate wait, so a regression fails with a clear
// cause instead of hanging the suite.
func waitForEnter(t *testing.T, ch chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("the gated step never entered within 10s")
	}
}

// TestFinishSlowPublishLeavesSameProjectIndependent is the release gate:
// while issue 1 sits blocked inside its Publish, issue 2 must complete its
// heartbeat, baseline refresh, recorded plan, comment read, review record
// and its own PR publication, and issue 3 must receive an ordinary claim —
// all before issue 1 is released. On the pre-#769 baseline Finish held the
// project merge guard across the whole delivery, so everything after the
// first gate wait hung and the test failed on its timeouts.
func TestFinishSlowPublishLeavesSameProjectIndependent(t *testing.T) {
	d := t.TempDir()
	h := newFifoHost(t, d, "1", "2", "3")
	// b.txt is protected: issue 2's delivery stops at its human approval
	// without merging, so the target stays where issue 1 reviewed it.
	pr := fifoProject("alpha", h, "b.txt")
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"alpha": h}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	base0 := h.base

	h.publishBlockBranch = branch("1")
	h.publishEntered = make(chan struct{})
	h.publishRelease = make(chan struct{})
	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	done := make(chan error, 1)
	go func() { done <- s.Finish(ctx, j1.Claim, r1) }()
	waitForEnter(t, h.publishEntered)

	// Issue 2 runs its whole independent round while issue 1 is parked
	// inside the publish write.
	j2, r2 := fifoClaim(t, s, "2", "b.txt", "b")
	// The delivered result must carry the plan recorded while issue 1 was
	// still publishing, or the submission refuses it.
	r2.Spec = "plan for issue 2"
	if _, e := s.current(j2.Claim, true); e != nil {
		t.Fatalf("heartbeat must work while issue 1 publishes: %v", e)
	}
	if _, e := s.base(ctx, j2.Claim); e != nil {
		t.Fatalf("baseline refresh must work while issue 1 publishes: %v", e)
	}
	if e := s.recordSpec(ctx, j2.Claim, j2.Digest, "plan for issue 2"); e != nil {
		t.Fatalf("recorded plan must be accepted while issue 1 publishes: %v", e)
	}
	if _, _, e := s.Discussion(ctx, "alpha", "2"); e != nil {
		t.Fatalf("comment read must work while issue 1 publishes: %v", e)
	}
	if e := s.Finish(ctx, j2.Claim, r2); e != nil {
		t.Fatalf("issue 2 must deliver while issue 1 publishes: %v", e)
	}
	if h.records == 0 {
		t.Fatal("issue 2's review record must be written while issue 1 publishes")
	}
	pr2 := h.prs[branch("2")]
	if pr2 == nil || pr2.Head != r2.Head || pr2.Branch != branch("2") || pr2.Base != base0 {
		t.Fatalf("issue 2 must publish its exact PR while issue 1 publishes: %+v", pr2)
	}
	it2, err := s.Item(ctx, "alpha", "2")
	if err != nil || it2.Status != "approval" {
		t.Fatalf("the protected candidate must rest at its approval: %+v %v", it2, err)
	}

	// Issue 3 receives an ordinary claim while issue 1 is still parked.
	j3, err := s.Claim(ctx)
	if err != nil || j3.Claim == "" || j3.Issue.ID != "3" {
		t.Fatalf("issue 3 must claim while issue 1 publishes: %+v %v", j3, err)
	}

	// Release issue 1: its publish completes, the review is recorded and
	// the candidate merges on the unchanged baseline.
	close(h.publishRelease)
	select {
	case e := <-done:
		if e != nil {
			t.Fatalf("issue 1's Finish failed after release: %v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("issue 1's Finish never returned after release")
	}
	pr1 := h.prs[branch("1")]
	if pr1 == nil || pr1.Head != r1.Head {
		t.Fatalf("issue 1 must publish its exact PR: %+v", pr1)
	}
	if len(h.mergeLog) != 1 || h.mergeLog[0].Head != r1.Head || h.mergeLog[0].Base != base0 {
		t.Fatalf("issue 1 must be the one merge, on its reviewed baseline: %+v", h.mergeLog)
	}
	if h.mergeOverlap != 0 {
		t.Fatalf("merges overlapped: %d observations", h.mergeOverlap)
	}
	if !h.issues[0].Closed {
		t.Fatal("issue 1 must close after its merge")
	}
	d2 := readDecisionOr(t, ctx, pr, "2")
	if d2.Hold != "approval" || d2.Spec != "plan for issue 2" {
		t.Fatalf("issue 2 must keep its approval hold and its recorded plan: %+v", d2)
	}
}

// TestConcurrentLaneEntryDistinctSequencesOrderedMerge pins the FIFO
// contract under truly concurrent lane entry: two candidates parking at
// once must leave with distinct sequences, nothing may merge while both
// wait, the merges then run one at a time in sequence order, and no two
// merges ever overlap.
func TestConcurrentLaneEntryDistinctSequencesOrderedMerge(t *testing.T) {
	d := t.TempDir()
	h := newFifoHost(t, d, "1", "2")
	pr := fifoProject("alpha", h)
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"alpha": h}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	j2, r2 := fifoClaim(t, s, "2", "b.txt", "b")
	// The target moves after both reviews: both candidates park at once.
	advance := gitTest(t, d, "commit-tree", gitTest(t, d, "rev-parse", "HEAD^{tree}"), "-p", h.base, "-m", "advance")
	gitTest(t, d, "update-ref", "refs/heads/"+h.baseRef, advance)
	h.base = advance

	errs := make(chan error, 2)
	go func() { errs <- s.Finish(ctx, j1.Claim, r1) }()
	go func() { errs <- s.Finish(ctx, j2.Claim, r2) }()
	for i := 0; i < 2; i++ {
		if e := <-errs; e != nil {
			t.Fatalf("concurrent park failed: %v", e)
		}
	}
	if len(h.mergeLog) != 0 {
		t.Fatalf("nothing may merge while both candidates park: %+v", h.mergeLog)
	}
	if h.mergeOverlap != 0 {
		t.Fatalf("merges overlapped during parking: %d observations", h.mergeOverlap)
	}
	lane, err := s.laneScan(ctx, pr)
	if err != nil || len(lane) != 2 {
		t.Fatalf("both candidates must hold lane positions: %+v %v", lane, err)
	}
	seq := map[string]int64{}
	for _, e := range lane {
		if e.seq <= 0 {
			t.Fatalf("every parked candidate needs a positive sequence: %+v", e)
		}
		if _, dup := seq[e.id]; dup {
			t.Fatalf("candidate %s took a lane position twice", e.id)
		}
		seq[e.id] = e.seq
	}
	if seq["1"] == seq["2"] {
		t.Fatalf("concurrent parking assigned the same sequence twice: %+v", seq)
	}
	// The lower sequence is the lane head and must merge first.
	headID, otherID := "1", "2"
	if seq["2"] < seq["1"] {
		headID, otherID = "2", "1"
	}
	headResult, otherResult := r1, r2
	headBranch := branch("1")
	if headID == "2" {
		headResult, otherResult = r2, r1
		headBranch = branch("2")
	}

	bump := func(d time.Duration) {
		real := s.now
		s.now = func() time.Time { return real().Add(d) }
	}
	// The head candidate re-verifies mechanically. With the neither-side
	// auto-merge exception removed (#667), the unapproved synthesis fails
	// closed to a fresh human approval instead of merging.
	bump(2 * time.Minute)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != headID {
		t.Fatalf("the lower sequence must be the dispatch head: %+v %v", j, err)
	}
	syn := fifoSynth(t, pr.Path, j.Base, j.Head, j.Branch)
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "ready", Head: syn,
		Review: headResult.Review, Summary: "re-verified", Evidence: "checks passed"}); err != nil {
		t.Fatalf("the head candidate must re-verify: %v", err)
	}
	headHeld(t, s, ctx, pr, headID, syn)
	// The other candidate follows in order, through the same fresh human
	// approval gate on its own synthesized head.
	bump(2 * time.Minute)
	j, err = s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != otherID {
		t.Fatalf("the other candidate must re-verify next: %+v %v", j, err)
	}
	synA := fifoSynth(t, pr.Path, j.Base, j.Head, j.Branch)
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "ready", Head: synA,
		Review: otherResult.Review, Summary: "re-verified", Evidence: "checks passed"}); err != nil {
		t.Fatalf("the second candidate must re-verify: %v", err)
	}
	headHeld(t, s, ctx, pr, otherID, synA)
	if len(h.mergeLog) != 0 {
		t.Fatalf("nothing may merge before the human approves: %+v", h.mergeLog)
	}
	if h.mergeOverlap != 0 {
		t.Fatalf("merges overlapped: %d observations", h.mergeOverlap)
	}
	// Both rests released their positions, so the lane is empty: the
	// approvals land through the real Act entry and the synthesized heads
	// merge one at a time in sequence order.
	approveSynth(t, s, pr, headID, syn)
	if len(h.mergeLog) != 1 || h.mergeLog[0].Head != syn || h.mergeLog[0].Branch != headBranch {
		t.Fatalf("the lower sequence must merge first: %+v", h.mergeLog)
	}
	if h.mergeOverlap != 0 {
		t.Fatalf("merges overlapped: %d observations", h.mergeOverlap)
	}
	approveSynth(t, s, pr, otherID, synA)
	// The first merge advanced the baseline, so this approval re-parks the
	// higher sequence for one more mechanical synthesis on the new
	// baseline; the recorded approval is then inherited (#667) and the
	// re-synthesized head merges second without another human click.
	bump(2 * time.Minute)
	j, err = s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != otherID {
		t.Fatalf("the other candidate must re-synthesize on the moved baseline: %+v %v", j, err)
	}
	syn2 := fifoSynth(t, pr.Path, j.Base, j.Head, j.Branch)
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "ready", Head: syn2,
		Review: otherResult.Review, Summary: "re-verified", Evidence: "checks passed"}); err != nil {
		t.Fatalf("the second candidate must re-verify on the new baseline: %v", err)
	}
	if len(h.mergeLog) != 2 || h.mergeLog[1].Head != syn2 {
		t.Fatalf("the higher sequence must merge second: %+v", h.mergeLog)
	}
	if h.mergeOverlap != 0 {
		t.Fatalf("merges overlapped: %d observations", h.mergeOverlap)
	}
	if !h.issues[0].Closed || !h.issues[1].Closed {
		t.Fatal("both delivered issues must close")
	}
}

// headHeld pins the fail-closed hold of one unapproved synthesized queue
// candidate (#667): the decision rests at a fresh approval bound to the
// exact synthesized head, the lane position is released, and the refusal
// to inherit any approval is audited.
func headHeld(t *testing.T, s *Server, ctx context.Context, pr p.Project, issue, syn string) {
	t.Helper()
	d := readDecisionOr(t, ctx, pr, issue)
	if d.Hold != "approval" || d.Delivery == nil || d.Delivery.Authorized || d.Delivery.PR.Head != syn {
		t.Fatalf("the unapproved synthesis of %s must hold at approval: hold=%s delivery=%+v", issue, d.Hold, d.Delivery)
	}
	lane, err := s.laneScan(ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range lane {
		if e.id == issue {
			t.Fatalf("the approval hold of %s must release its lane position: %+v", issue, lane)
		}
	}
	es := deliveryAuditEvents(t, s, pr, issue)
	ref := findAudit(es, "queue/noted")
	if ref == nil || ref.Audit == nil || ref.Audit.Outcome != "noted" ||
		!(strings.Contains(ref.Text, "不沿用原批准") || strings.Contains(ref.Audit.Reason, "不沿用原批准")) {
		t.Fatalf("the unapproved synthesis of %s must audit why no approval is inherited: %+v", issue, ref)
	}
}

// TestDirectMergeConcurrentParkNoSameSequence pins the window between a
// direct empty-queue merge and a concurrent position entry: whatever the
// interleaving, the parked candidate leaves with its own positive
// sequence, the one merge that happens is the direct one, and the merges
// never overlap. The sequence assignment and the direct merge's lane
// judgment share one merge-guard hold, so no same-sequence window opens.
func TestDirectMergeConcurrentParkNoSameSequence(t *testing.T) {
	d := t.TempDir()
	h := newFifoHost(t, d, "1", "2")
	pr := fifoProject("alpha", h)
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"alpha": h}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// Candidate 1 reviews on the current baseline, then the target moves
	// and candidate 2 reviews on the moved baseline: candidate 1's
	// reviewed baseline is behind (it must park), while candidate 2 can
	// merge directly on an empty lane. Claims follow the host's issue
	// order, so the baseline moves between the two claims.
	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	advance := gitTest(t, d, "commit-tree", gitTest(t, d, "rev-parse", "HEAD^{tree}"), "-p", h.base, "-m", "advance")
	gitTest(t, d, "update-ref", "refs/heads/"+h.baseRef, advance)
	h.base = advance
	fifoReset(t, d, advance)
	j2, r2 := fifoClaim(t, s, "2", "b.txt", "b")

	errs := make(chan error, 2)
	go func() { errs <- s.Finish(ctx, j1.Claim, r1) }()
	go func() { errs <- s.Finish(ctx, j2.Claim, r2) }()
	for i := 0; i < 2; i++ {
		if e := <-errs; e != nil {
			t.Fatalf("concurrent delivery failed: %v", e)
		}
	}
	if h.mergeOverlap != 0 {
		t.Fatalf("merges overlapped: %d observations", h.mergeOverlap)
	}
	lane, err := s.laneScan(ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]string{}
	for _, e := range lane {
		if e.seq <= 0 {
			t.Fatalf("every parked candidate needs a positive sequence: %+v", e)
		}
		if other, dup := seen[e.seq]; dup {
			t.Fatalf("candidates %s and %s took sequence %d together", other, e.id, e.seq)
		}
		seen[e.seq] = e.id
	}
	switch len(h.mergeLog) {
	case 0:
		// Candidate 1 parked first: candidate 2 saw it ahead and parked
		// behind it — both wait in sequence order.
		if len(lane) != 2 {
			t.Fatalf("both candidates must hold positions when nothing merged: %+v", lane)
		}
	case 1:
		// Candidate 2 judged an empty lane and merged directly.
		if h.mergeLog[0].Head != r2.Head {
			t.Fatalf("only candidate 2's direct merge may appear: %+v", h.mergeLog)
		}
		if len(lane) != 1 || lane[0].id != "1" {
			t.Fatalf("candidate 1 must hold the only remaining position: %+v", lane)
		}
	default:
		t.Fatalf("at most one merge can happen in this scenario: %+v", h.mergeLog)
	}
}
