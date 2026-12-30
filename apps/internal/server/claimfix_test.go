package server

// Focused regression tests for the last two confirmed recovery blockers of
// issue #569: a parked published candidate whose PR the remote already
// merged must resolve instead of holding its lane position forever; an
// unconfirmed merge receipt must release the lane for later candidates
// while the delivery record stays behind for bounded reconciliation; the
// claim cursor must rotate the queue turns together with the team claims;
// and the persisted queue head must resolve before the claim the host list
// serves, exactly once per pass.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// unknownMergeHost loses the merge result instead of applying it: the
// Server must keep the facts to reconcile, release the lane and never
// re-issue the write, while later candidates keep merging.
type unknownMergeHost struct {
	*fifoHost
	failMerge bool
}

func (h *unknownMergeHost) Merge(ctx context.Context, pr p.PR) error {
	if h.failMerge {
		return errors.New("merge unknown")
	}
	return h.fifoHost.Merge(ctx, pr)
}

// headHiddenHost hides whole issues from List while Get and Lookup serve
// the truth — the capped or filtered view a remote host can return.
type headHiddenHost struct {
	*fifoHost
	hide    map[string]bool
	lookups int
}

func (h *headHiddenHost) List(ctx context.Context) ([]p.Issue, error) {
	all, err := h.fifoHost.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []p.Issue
	for _, i := range all {
		if !h.hide[i.ID] {
			out = append(out, i)
		}
	}
	return out, nil
}

func (h *headHiddenHost) Lookup(ctx context.Context, id, b string) (p.PR, error) {
	h.lookups++
	return h.fifoHost.Lookup(ctx, id, b)
}

// TestQueuePublishedParkedPRMergedExternallyResolves pins the recovery of a
// published candidate parked behind an older one (Pending "lane"): when the
// remote merges its exact PR while it waits, one bounded recovery step
// completes the delivery on the strictly verified remote truth — exact ID,
// branch and head — instead of looping forever and holding its lane
// position.
func TestQueuePublishedParkedPRMergedExternallyResolves(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	base := newFifoHost(t, d, "1", "2")
	pr := fifoProject("alpha", base)
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"alpha": base}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// The head waits for its hosted CI; the green second candidate parks
	// behind it with its delivery still published.
	base.ci[branch("1")] = "pending"
	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	base.ci[branch("2")] = ""
	j2, r2 := fifoClaim(t, s, "2", "b.txt", "b")
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	d2, err := readDecision(ctx, pr, "2")
	if err != nil || d2.Delivery == nil || d2.Delivery.Pending != "lane" || d2.Lane == nil {
		t.Fatalf("the second candidate must park published in the lane: %+v %v", d2, err)
	}
	// Someone merges the parked candidate's exact PR by hand.
	gitTest(t, d, "merge", "--no-ff", "-m", "external", branch("2"))
	base.base = gitTest(t, d, "rev-parse", "refs/heads/main")
	base.prs[branch("2")].Merged = true
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if len(base.mergeLog) != 0 {
		t.Fatalf("the server must not re-merge an externally merged candidate: %+v", base.mergeLog)
	}
	if !base.issues[1].Closed {
		t.Fatalf("the verified external merge must complete the delivery: %+v", base.issues[1])
	}
	d2, err = readDecision(ctx, pr, "2")
	if err != nil || d2.Hold != "closed" || d2.Lane != nil || d2.Delivery == nil ||
		!d2.Delivery.PR.Merged || d2.Delivery.PR.Head != r2.Head {
		t.Fatalf("the resolved record binds the exact merged candidate and releases the lane: %+v %v", d2, err)
	}
}

// TestQueueUnconfirmedMergeReleasesLaneAndReconciles pins the fate of an
// unconfirmed merge receipt: one bounded recovery step releases the lane
// position, keeps the delivery record waiting outside the queue under a
// clear diagnostic, never re-issues the write, and a later confirmed merge
// still completes the delivery.
func TestQueueUnconfirmedMergeReleasesLaneAndReconciles(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	base := newFifoHost(t, d, "1", "2")
	h := &unknownMergeHost{fifoHost: base}
	pr := fifoProject("alpha", base)
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"alpha": h}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// The head's merge write loses its result while it holds the lane.
	base.ci[branch("1")] = "pending"
	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	base.ci[branch("2")] = ""
	j2, r2 := fifoClaim(t, s, "2", "b.txt", "b")
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	if d2, _ := readDecision(ctx, pr, "2"); d2.Delivery == nil || d2.Delivery.Pending != "lane" {
		t.Fatalf("the second candidate must park published in the lane: %+v", d2)
	}
	base.ci[branch("1")] = ""
	h.failMerge = true
	// The CI-pending wait armed its next automatic retry; the simulated
	// clock moves to it so this claim re-drives the head into the lost
	// merge write.
	real := s.now
	s.now = func() time.Time { return real().Add(time.Minute) }
	// The lost result surfaces through this claim; the record stays
	// pending reconciliation.
	_, _ = s.Claim(ctx)
	d1, err := readDecision(ctx, pr, "1")
	if err != nil || d1.Hold != "needs_input" || d1.Delivery == nil || d1.Delivery.Pending != "merge" || d1.Lane == nil {
		t.Fatalf("the unresolved merge must keep the facts with its position: %+v %v", d1, err)
	}
	h.failMerge = false
	// One bounded step releases the position; the green second candidate
	// then merges in the same pass.
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if len(base.mergeLog) != 1 || !base.issues[1].Closed {
		t.Fatalf("the released lane must let the next candidate merge: %+v", base.mergeLog)
	}
	d1, err = readDecision(ctx, pr, "1")
	if err != nil || d1.Lane != nil || d1.Hold != "needs_input" || d1.Delivery == nil || d1.Delivery.Pending != "merge" ||
		!strings.Contains(d1.Detail, "merge not confirmed") || strings.Contains(d1.Detail, "merge receipt unconfirmed") {
		t.Fatalf("the candidate must keep its displayed reason outside the queue: %+v %v", d1, err)
	}
	for range 2 {
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(base.mergeLog) != 1 {
		t.Fatalf("an unconfirmed receipt must never be re-written: %+v", base.mergeLog)
	}
	// The receipt confirms later: the bounded read completes the delivery.
	gitTest(t, d, "merge", "--no-ff", "-m", "external", branch("1"))
	base.base = gitTest(t, d, "rev-parse", "refs/heads/main")
	base.prs[branch("1")].Merged = true
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if !base.issues[0].Closed || len(base.mergeLog) != 1 {
		t.Fatalf("the confirmed receipt must complete the delivery without a second merge: %+v", base.mergeLog)
	}
}

// TestClaimCursorRotatesQueueWorkWithTeamClaims pins the rotation of the
// queue polling: the lane sweep starts at and advances the shared claim
// cursor, so when two projects both hold a dispatchable lane head, the
// project whose turn it is dispatches — a project whose lane continuously
// holds work cannot re-dispatch ahead of the others round after round.
func TestClaimCursorRotatesQueueWorkWithTeamClaims(t *testing.T) {
	t.Parallel()
	da := t.TempDir()
	gitTest(t, da, "init", "-b", "main")
	gitTest(t, da, "commit", "--allow-empty", "-m", "base")
	fa := &fixture{issues: []p.Issue{{ID: "a1", Title: "a", Body: "goal"}}, base: gitTest(t, da, "rev-parse", "HEAD")}
	pa := p.Project{Name: "alpha", Kind: "local", Path: da, Base: "main"}
	db := t.TempDir()
	gitTest(t, db, "init", "-b", "main")
	gitTest(t, db, "commit", "--allow-empty", "-m", "base")
	fb := &fixture{issues: []p.Issue{{ID: "b1", Title: "b", Body: "goal"}}, base: gitTest(t, db, "rev-parse", "HEAD")}
	pb := p.Project{Name: "beta", Kind: "local", Path: db, Base: "main"}
	s, err := New(t.TempDir(), []p.Project{pa, pb}, map[string]p.Host{"alpha": fa, "beta": fb}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// Both projects claim one round, then both park their candidate on a
	// moved baseline: both lanes hold a dispatchable head.
	ja, ra := readyFor(t, s, "a1", "one.txt")
	jb, rb := readyFor(t, s, "b1", "two.txt")
	advance(t, fa, pa, "base0", "0")
	if err := s.Finish(ctx, ja.Claim, ra); err != nil {
		t.Fatal(err)
	}
	advance(t, fb, pb, "base0", "0")
	if err := s.Finish(ctx, jb.Claim, rb); err != nil {
		t.Fatal(err)
	}
	// Alpha's turn: its lane dispatches and the cursor moves past it.
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Project.Name != "alpha" {
		t.Fatalf("alpha's lane dispatches its verify job: %+v %v", vj, err)
	}
	// Alpha's verify job re-parks while it runs: its lane holds a fresh
	// dispatchable head again, but the turn has moved to beta.
	advance(t, fa, pa, "base1", "1")
	syn := synth(t, pa, vj.Base, ra.Head, ja.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(ra, syn)); err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx)
	if err != nil || j.Queue == nil || j.Project.Name != "beta" || j.Issue.ID != "b1" {
		t.Fatalf("the rotated queue polling must dispatch beta's lane next: %+v %v", j, err)
	}
	// The stricter regression the rotation must also cover, in a fresh
	// two-project world: an ordinary claim keeps the queue's dispatch
	// priority, but once a queue job was served, the very next claim gives
	// the projects after the cursor their own queue and ordinary round
	// before the just-parked lane re-preempts — a busy queue must never
	// starve the ordinary work it only outranks until its next turn.
	da2 := t.TempDir()
	gitTest(t, da2, "init", "-b", "main")
	gitTest(t, da2, "commit", "--allow-empty", "-m", "base")
	fa2 := &fixture{issues: []p.Issue{{ID: "a1", Title: "a", Body: "goal"}}, base: gitTest(t, da2, "rev-parse", "HEAD")}
	pa2 := p.Project{Name: "alpha", Kind: "local", Path: da2, Base: "main"}
	db2 := t.TempDir()
	gitTest(t, db2, "init", "-b", "main")
	gitTest(t, db2, "commit", "--allow-empty", "-m", "base")
	fb2 := &fixture{base: gitTest(t, db2, "rev-parse", "HEAD")}
	pb2 := p.Project{Name: "beta", Kind: "local", Path: db2, Base: "main"}
	s2, err := New(t.TempDir(), []p.Project{pa2, pb2}, map[string]p.Host{"alpha": fa2, "beta": fb2}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx2 := t.Context()
	// Alpha claims and submits the only ordinary issue; beta holds none yet.
	ja2, ra2 := readyFor(t, s2, "a1", "one.txt")
	advance(t, fa2, pa2, "base0", "0")
	if err := s2.Finish(ctx2, ja2.Claim, ra2); err != nil {
		t.Fatal(err)
	}
	// The queue gets its one re-verification: alpha's lane dispatches.
	vj3, err := s2.Claim(ctx2)
	if err != nil || vj3.Queue == nil || vj3.Project.Name != "alpha" {
		t.Fatalf("alpha's lane dispatches its verify job: %+v %v", vj3, err)
	}
	// While it runs, the target advances again — alpha needs re-queueing
	// immediately — and beta's ordinary issue becomes claimable.
	advance(t, fa2, pa2, "base1", "1")
	fb2.issues = append(fb2.issues, p.Issue{ID: "b1", Title: "b", Body: "goal"})
	syn3 := synth(t, pa2, vj3.Base, ra2.Head, ja2.Branch)
	if err := s2.Finish(ctx2, vj3.Claim, verifyResult(ra2, syn3)); err != nil {
		t.Fatal(err)
	}
	// The next claim must serve beta's ordinary round: only alpha holds
	// queue work now, and the queue that just re-parked must not preempt.
	jb3, err := s2.Claim(ctx2)
	if err != nil || jb3.Queue != nil || jb3.Project.Name != "beta" || jb3.Issue.ID != "b1" {
		t.Fatalf("beta's claimable ordinary round must come before alpha's re-parked queue head: %+v %v", jb3, err)
	}
	// Beta served, alpha's queue work is not lost: the next claim
	// dispatches its re-verification again.
	j4, err := s2.Claim(ctx2)
	if err != nil || j4.Queue == nil || j4.Project.Name != "alpha" {
		t.Fatalf("alpha's re-parked head still dispatches after beta's ordinary round: %+v %v", j4, err)
	}
}

// TestClaimResolvesQueueHeadBeforeServingListedClaim pins the head-first
// rule of one scheduling pass: the persisted queue head resolves before the
// claim the host list serves, so a claimable round can never starve a
// pending head the list hides — and the head is not recovered twice.
func TestClaimResolvesQueueHeadBeforeServingListedClaim(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	base := newFifoHost(t, d, "1", "2")
	pr := fifoProject("alpha", base)
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"alpha": base}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// The head waits for its hosted CI.
	base.ci[branch("1")] = "pending"
	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	if len(base.mergeLog) != 0 {
		t.Fatalf("the head must wait for its hosted CI: %+v", base.mergeLog)
	}
	h := &headHiddenHost{fifoHost: base, hide: map[string]bool{"1": true}}
	s.hosts[pr.Name] = h
	// The list hides the head; issue 2 is claimable. The head's first CI
	// backoff is positive like every wait, so the clock moves to it: the
	// same claim must first resolve the head and still serve the listed
	// round.
	advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "2" || j.Queue != nil {
		t.Fatalf("the claimable issue must still be served: %+v %v", j, err)
	}
	if h.lookups < 2 {
		t.Fatalf("the queue head must be resolved before the claim, got %d lookups", h.lookups)
	}
	if len(base.mergeLog) != 0 {
		t.Fatalf("a CI-pending head must not merge: %+v", base.mergeLog)
	}
}
