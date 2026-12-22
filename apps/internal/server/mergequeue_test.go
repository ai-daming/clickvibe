package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The merge lane (#569): candidates that pass independent review hold a
// per-project FIFO position persisted inside their decision record. A
// candidate whose target branch advanced is mechanically re-verified on the
// latest baseline by a no-model Runner job and re-enters the normal
// publish, CI, approval and merge chain on the synthesized commit.

// writeWorkFile writes a file into the project worktree.
func writeWorkFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readyFor claims one issue and builds its approved candidate on the
// baseline the claim carried, changing one real file so path scopes exist.
func readyFor(t *testing.T, s *Server, id, file string) (p.Job, p.Result) {
	t.Helper()
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" || j.Issue.ID != id {
		t.Fatalf("claim %s: %+v %v", id, j, err)
	}
	gitTest(t, j.Project.Path, "add", "-A")
	tree := gitTest(t, j.Project.Path, "write-tree")
	h := gitTest(t, j.Project.Path, "commit-tree", tree, "-p", j.Base, "-m", "candidate "+id)
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, h)
	resetIndex(t, j.Project.Path)
	r := p.Result{Status: "ready", Summary: "done " + id, Head: h,
		Review: p.Review{Decision: "approve", Message: "ok " + id, Head: h, Base: j.Base, Digest: j.Digest}}
	if file != "" {
		r.Evidence = "changed files: " + file
	}
	return j, r
}

// advance moves the target branch forward with one real unrelated commit
// and republishes it through the fixture host.
func advance(t *testing.T, f *fixture, pr p.Project, file, content string) string {
	t.Helper()
	writeWorkFile(t, pr.Path, file, content)
	gitTest(t, pr.Path, "add", file)
	tree := gitTest(t, pr.Path, "write-tree")
	parent := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	tip := gitTest(t, pr.Path, "commit-tree", tree, "-p", parent, "-m", "advance "+file)
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+pr.Base, tip)
	resetIndex(t, pr.Path)
	f.base = tip
	return tip
}

// resetIndex returns the shared worktree to a clean checked-out state, so
// synthetic commits never leak staged files into each other's trees.
func resetIndex(t *testing.T, dir string) {
	t.Helper()
	c := exec.Command("git", "-C", dir, "reset", "--hard", "-q", "refs/heads/main")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
}

// candidateFile stages one file change in the project worktree so the next
// write-tree carries it.
func candidateFile(t *testing.T, pr p.Project, name, content string) {
	t.Helper()
	writeWorkFile(t, pr.Path, name, content)
	gitTest(t, pr.Path, "add", name)
}

// synth merges one candidate onto a baseline exactly like the Runner's
// mechanical job: in a private clone, then imported into the repository as
// objects only. It fails the test on a conflict. The branch is moved by the
// Server alone, with a compare-and-swap after it verified the evidence.
func synth(t *testing.T, pr p.Project, base, head, branch string) string {
	t.Helper()
	clone := t.TempDir()
	gitTest(t, clone, "clone", "--shared", "--no-checkout", pr.Path, ".")
	gitTest(t, clone, "checkout", "--detach", base)
	gitTest(t, clone, "merge", "--no-ff", "--no-edit", head)
	got := gitTest(t, clone, "rev-parse", "HEAD")
	gitTest(t, pr.Path, "fetch", clone, "HEAD")
	return got
}

// verifyResult builds the ready result of a mechanical re-verification: the
// recorded review is echoed untouched, and the synthesized head is bound by
// the Server's own provenance proof, not by rewriting the review.
func verifyResult(r p.Result, synth string) p.Result {
	return p.Result{Status: "ready", Head: synth, Review: r.Review,
		Summary: "合并队列重验通过", Evidence: "merge queue re-verification\nchecks passed"}
}

// laneOf reads one issue's lane position from its decision record.
func laneOf(t *testing.T, pr p.Project, id string) *laneSlot {
	t.Helper()
	d, err := readDecision(t.Context(), pr, id)
	if err != nil {
		t.Fatal(err)
	}
	return d.Lane
}

// seedQueueFailures restores a persisted streak just before the transition under test.
func seedQueueFailures(t *testing.T, pr p.Project, count int, base string) {
	t.Helper()
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	d.Drifts, d.DriftBase = count, base
	if err := d.save(t.Context(), pr, "opaque"); err != nil {
		t.Fatal(err)
	}
}

// laneIDs lists the lane order the decisions record right now.
func laneIDs(t *testing.T, pr p.Project) []string {
	t.Helper()
	var ids []string
	for _, i := range []string{"opaque", "2"} {
		if slot := laneOf(t, pr, i); slot != nil {
			ids = append(ids, i)
		}
	}
	return ids
}

// parkTwo parks two candidates: the fixture's first issue reaches the lane
// first and its verification dispatches; the appended issue parks behind it
// while that job is still running — the contention the lane serializes.
func parkTwo(t *testing.T, f *fixture, pr p.Project, s *Server) (p.Result, p.Job, p.Job, p.Result) {
	t.Helper()
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	candidateFile(t, pr, "one.txt", "one")
	j1, r1 := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	vj1, err := s.Claim(t.Context())
	if err != nil || vj1.Queue == nil || vj1.Issue.ID != "opaque" {
		t.Fatalf("lane head dispatch: %+v %v", vj1, err)
	}
	candidateFile(t, pr, "two.txt", "two")
	j2, r2 := readyFor(t, s, "2", "two.txt")
	advance(t, f, pr, "base1", "1")
	if err := s.Finish(t.Context(), j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	return r1, vj1, j2, r2
}

func TestQueueSerialLanesSynthesizeAndMergeInOrder(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	r1, vj, _, r2 := parkTwo(t, f, pr, s)
	ctx := t.Context()

	// The head of the lane is handed a mechanical re-verification job, not
	// a team round: no model runs and the recorded review travels with it.
	if vj.Claim == "" || vj.Issue.ID != "opaque" || vj.Queue == nil {
		t.Fatalf("lane head must dispatch a verify job: %+v", vj)
	}
	if vj.Head != r1.Head || vj.Queue.Review.Head != r1.Head || vj.Queue.Review.Digest != r1.Review.Digest {
		t.Fatalf("verify job must carry the exact candidate and review: %+v", vj.Queue)
	}
	// While the job ran, the second candidate's park moved the target: the
	// result built on its dispatch tip is stale and never judged — the
	// candidate re-queues for a fresh synthesis without any model round.
	if err := s.Finish(ctx, vj.Claim, verifyResult(r1, r1.Head)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a stale synthesis must not merge: %+v", f)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" || vj.Base != f.base {
		t.Fatalf("stale results re-dispatch on the current tip: %+v %v", vj, err)
	}
	syn := synth(t, pr, vj.Base, r1.Head, vj.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r1, syn)); err != nil {
		t.Fatal(err)
	}
	// The synthesized candidate parks for its fresh approval (#667), and
	// the approval hold releases its lane position: the second candidate
	// re-verifies while the first waits for its human. The host records
	// each issue's own PR, so issue 2's publish never shadows issue 1's.
	tip2, err := s.Claim(ctx)
	if err != nil || tip2.Issue.ID != "2" || tip2.Queue == nil || tip2.Base != f.base {
		t.Fatalf("second candidate must follow in the same lane: %+v %v", tip2, err)
	}
	syn2 := synth(t, pr, tip2.Base, r2.Head, tip2.Branch)
	if err := s.Finish(ctx, tip2.Claim, verifyResult(r2, syn2)); err != nil {
		t.Fatal(err)
	}
	// With both candidates resting on their fresh approvals and the lane
	// empty, the first approval merges the head in order.
	approveSynth(t, s, pr, "opaque", syn)
	if f.merges != 1 || f.closes != 1 || !f.issues[0].Closed {
		t.Fatalf("first candidate must merge and close on the synthesized commit: %+v", f)
	}
	// The recorded history keeps the original review binding: the round
	// still points at the reviewed candidate, the delivery names the exact
	// synthesis, and no review of the synthesis was fabricated on its PR.
	if d, err := readDecision(ctx, pr, "opaque"); err != nil || d.Delivery == nil ||
		d.Delivery.Review.Head != r1.Head || d.Delivery.Review.Base != r1.Review.Base ||
		d.Delivery.PR.Head != syn || d.Delivery.Queue == nil || d.Delivery.Queue.Origin != r1.Head {
		t.Fatalf("the original review must stay untouched next to the synthesis: %+v %v", d.Delivery, err)
	}
	if f.records != 0 {
		t.Fatalf("no review of the synthesized head may be fabricated on its PR: %+v", f)
	}
	d, err := readDecision(ctx, pr, "opaque")
	if err != nil || d.Delivery == nil || !d.Delivery.PR.Merged || d.Delivery.PR.Head != syn || d.Delivery.Queue == nil ||
		d.Delivery.Queue.Origin != r1.Head || d.Delivery.Queue.Synth != syn {
		t.Fatalf("the merged record must name the derivation: %+v %v", d.Delivery, err)
	}
	if laneOf(t, pr, "opaque") != nil {
		t.Fatalf("the merged candidate must have left the lane: %+v", laneOf(t, pr, "opaque"))
	}

	// The second candidate's synthesis predates the first merge: the target
	// moves again before the human approves it, so its approval-time merge
	// sees the advanced tip and re-parks for one more mechanical
	// re-verification, carrying its fresh approval trace.
	advance(t, f, pr, "three.txt", "3")
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "2", Head: syn2,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-synth-667-2"}); err != nil {
		t.Fatal(err)
	}
	vj3, err := s.Claim(ctx)
	if err != nil || vj3.Queue == nil || vj3.Issue.ID != "2" || vj3.Head != syn2 || vj3.Base == tip2.Base {
		t.Fatalf("the drifted approval re-verifies on the moved tip: %+v %v", vj3, err)
	}
	syn3 := synth(t, pr, vj3.Base, vj3.Head, vj3.Branch)
	if err := s.Finish(ctx, vj3.Claim, verifyResult(r2, syn3)); err != nil {
		t.Fatal(err)
	}
	// The identical patch re-synthesized purely on the new baseline
	// inherits the fresh approval (#667) and merges without another click.
	if f.merges != 2 || f.closes != 2 || !f.issues[1].Closed {
		t.Fatalf("second candidate must merge after the first: %+v", f)
	}
	if ids := laneIDs(t, pr); len(ids) != 0 {
		t.Fatalf("the lane must drain: %+v", ids)
	}
}

func TestQueueParkKeepsIssueOutOfScheduling(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(t.Context(), pr.Name, "opaque")
	if err != nil || it.Status != "queue" {
		t.Fatalf("a parked candidate shows the queue status: %+v %v", it, err)
	}
	// A parked candidate never receives a team round while it waits; the
	// only claimable work is its own mechanical re-verification.
	next, err := s.Claim(t.Context())
	if err != nil || next.Queue == nil || next.Issue.ID != "opaque" {
		t.Fatalf("a parked candidate must only yield its verify job: %+v %v", next, err)
	}
}

func TestQueueConflictReturnsToLeadAndKeepsLaneMoving(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	r1, vj, _, _ := parkTwo(t, f, pr, s)
	ctx := t.Context()
	// The Runner could not synthesize the candidate: a conflict travels
	// back as a failed result with its cause.
	failed := p.Result{Status: "failed", Summary: "queue verify: conflict between " + short2(r1.Review.Base) + " and " + short2(r1.Head) + ": one.txt"}
	if err := s.Finish(ctx, vj.Claim, failed); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Drifts != 1 || d.DriftBase != vj.Base {
		t.Fatalf("a conflict counts once on the dispatch baseline: %+v", d)
	}
	if d.Hold != "" || d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Handoff.Reason, "one.txt") || d.Lane != nil {
		t.Fatalf("a conflicted candidate returns to the Lead with its facts: %+v", d)
	}
	if ids := laneIDs(t, pr); len(ids) != 1 || ids[0] != "2" {
		t.Fatalf("the lane must keep moving to the next candidate: %+v", ids)
	}
	// The lane's next candidate dispatches its own verification while the
	// returned issue waits for its fresh team round.
	next, err := s.Claim(ctx)
	if err != nil || next.Queue == nil || next.Issue.ID != "2" {
		t.Fatalf("the lane moves to the next candidate: %+v %v", next, err)
	}
	// The returned issue re-integrates through a real team round carrying
	// the handoff, never a revived approval.
	team, err := s.Claim(ctx)
	if err != nil || team.Claim == "" || team.Issue.ID != "opaque" || team.Queue != nil || team.Handoff == nil {
		t.Fatalf("returned issue goes through a fresh team round: %+v %v", team, err)
	}
}

func TestQueueAffectedScopeReturnsToLeadWithoutDispatch(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	candidateFile(t, pr, "one.txt", "one")
	j, r := readyFor(t, s, "opaque", "one.txt")
	seedQueueFailures(t, pr, 2, j.Base)
	// The base's new commits touch the candidate's own path: #557 puts this
	// inside the affected scope a mechanical pass must not judge.
	candidateFile(t, pr, "one.txt", "changed by parallel work")
	advance(t, f, pr, "one.txt", "")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if d := readDecisionOr(t, t.Context(), pr, "opaque"); d.Hold != "queue" || d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("parking on a new baseline must clear previous failures: %+v", d)
	}
	seedQueueFailures(t, pr, 2, j.Base)
	next, err := s.Claim(t.Context())
	if err != nil || next.Claim == "" || next.Queue != nil || next.Issue.ID != "opaque" || next.Handoff == nil {
		t.Fatalf("an affected candidate must return to a team round, never a verify job: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "受影响范围") || !strings.Contains(next.Handoff.Reason, "one.txt") {
		t.Fatalf("the return must name the affected scope: %+v", next.Handoff.Reason)
	}
	if d := readDecisionOr(t, t.Context(), pr, "opaque"); d.Lane != nil || d.Hold != "" || d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("scope review releases the position and clears previous failures: %+v", d)
	}
}

func TestQueueIssueEditWhileParkedReturnsToLead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	f.issues[0].Body = "revised acceptance"
	next, err := s.Claim(t.Context())
	if err != nil || next.Queue != nil || next.Handoff == nil || !strings.Contains(next.Handoff.Reason, "Issue 已更新") {
		t.Fatalf("an edited issue returns its parked candidate to the Lead: %+v %v", next, err)
	}
}

func TestQueueAdvancesKeepPositionWithoutFailures(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	r, vj, _, _ := parkTwo(t, f, pr, s)
	ctx := t.Context()
	head := readDecisionOr(t, ctx, pr, "opaque")
	if head.Drifts != 0 || head.DriftBase != "" || head.Seq == 0 {
		t.Fatalf("initial queue entry: %+v", head)
	}
	seedQueueFailures(t, pr, 2, vj.Base)
	for n := 0; n <= maxQueueDrifts; n++ {
		advance(t, f, pr, "churn", strings.Repeat("x", n+1))
		if err := s.Finish(ctx, vj.Claim, verifyResult(r, r.Head)); err != nil {
			t.Fatal(err)
		}
		d := readDecisionOr(t, ctx, pr, "opaque")
		if d.Hold != "queue" || d.Seq != head.Seq || d.Drifts != 0 || d.DriftBase != "" || f.merges != 0 {
			t.Fatalf("advance %d must preserve FIFO and clear failures: %+v", n+1, d)
		}
		var err error
		vj, err = s.Claim(ctx)
		if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" || vj.Base != f.base {
			t.Fatalf("re-dispatch: %+v %v", vj, err)
		}
	}
}

func TestQueueVerifyFailureCapPausesHeadAndReleasesLane(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	r, vj, _, _ := parkTwo(t, f, pr, s)
	ctx := t.Context()
	// Re-dispatch on the current tip so the failure and the two prior
	// failures all name the same baseline.
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, r.Head)); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" {
		t.Fatalf("re-dispatch: %+v %v", vj, err)
	}
	seedQueueFailures(t, pr, 2, vj.Base)
	if err := s.Finish(ctx, vj.Claim, p.Result{Status: "failed", Summary: "check failed\ntoken=private"}); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" || !strings.Contains(d.Detail, "合并队列连续失败已达上限（3）") ||
		!strings.Contains(d.Detail, "人工") || !strings.Contains(d.Detail, "check failed") || strings.ContainsAny(d.Detail, "\r\n") || strings.Contains(d.Detail, "private") {
		t.Fatalf("the cap must pause with a safe diagnostic: %+v", d)
	}
	if d.Drifts != 3 || d.DriftBase != vj.Base || len(d.Rounds) != 1 || d.Handoff == nil || d.Handoff.Head != r.Head || d.Seq != 0 {
		t.Fatalf("the pause preserves the original round and releases the position: %+v", d)
	}
	if ids := laneIDs(t, pr); len(ids) != 1 || ids[0] != "2" {
		t.Fatalf("the paused issue must release its lane position: %+v", ids)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Issue.ID != "2" || next.Queue == nil {
		t.Fatalf("the next candidate continues without the paused head: %+v %v", next, err)
	}
}

func TestQueueChargePreservesKnownBaseAcrossInterruption(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	var d decision
	for n, base := range []string{f.base, "", f.base} {
		paused, err := s.queueCharge(t.Context(), pr, f.issues[0], &d, "verification failed", base)
		if err != nil || paused != (n == 2) || d.Drifts != n+1 || d.DriftBase != f.base {
			t.Fatalf("failure %d: paused=%v, drifts=%d, base=%q, err=%v", n+1, paused, d.Drifts, d.DriftBase, err)
		}
	}
}

func TestQueueFailureOnNewBaseStartsFreshStreak(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, _ := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Base == j.Base {
		t.Fatal(vj, err)
	}
	seedQueueFailures(t, pr, 2, j.Base)
	if err := s.Finish(ctx, vj.Claim, p.Result{Status: "failed", Summary: "conflict"}); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Drifts != 1 || d.DriftBase != vj.Base || d.Hold != "" || d.Handoff == nil {
		t.Fatalf("the new baseline has only one failure: %+v", d)
	}
}

func TestQueueManualApprovalBindsExactSynthesizedHead(t *testing.T) {
	s, f, pr, _ := setup(t, true) // manual approval: the delivery may not auto-merge
	candidateFile(t, pr, "one.txt", "one")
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
	seedQueueFailures(t, pr, 2, vj.Base)
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	// The synthesized candidate waits for approval of its exact head —
	// outside the lane, so it never holds the position hostage; the
	// approval of the old candidate is not silently reused.
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("accepting the synthesis resets failures before approval or merge: %+v", d)
	}
	if d.Hold != "approval" || d.Delivery.Authorized || d.Delivery.PR.Head != syn {
		t.Fatalf("the synthesized head must wait for fresh approval: %+v", d.Delivery)
	}
	if laneOf(t, pr, "opaque") != nil {
		t.Fatalf("an approval hold must not keep a lane position: %+v", d.Lane)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head}); err == nil {
		t.Fatal("the old candidate's approval must not merge the synthesized head")
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("approving the exact synthesized head merges: %+v", f)
	}
}

// The human approves the exact published head while it parks for a
// mechanical re-verification (#664). Since #667, a clean synthesis with an
// unchanged patch on a globally manual project inherits that original
// approval: the synthesized head merges with no second approval click, and
// the recorded review, the approval trace and the audit derivation all stay
// bound to the immutable true human origin.
func TestQueueApprovalInheritedOnCleanResynthesis(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	seedQueueFailures(t, pr, 2, j.Base)
	// The target advances after publication, while the old candidate waits
	// for its approval. The human approves that exact head — legitimately —
	// and the lane parks it for a mechanical re-verification. Since #664
	// that queue entry is a normal outcome, not an error.
	advance(t, f, pr, "base0", "0")
	ctx := t.Context()
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-queue-667"}); err != nil {
		t.Fatalf("the approval of the exact published head must enter the merge queue: %v", err)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Hold != "queue" || d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("a published candidate re-parks with no failures: %+v", d)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Handoff != nil {
		t.Fatalf("the refused approval parks a mechanical re-verification: %+v %v", vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the inherited approval must merge the synthesized head without a second click: %+v", f)
	}
	if !d.Delivery.Authorized || d.Delivery.PR.Head != syn {
		t.Fatalf("the synthesized head must carry the inherited authorization: %+v", d.Delivery)
	}
	// The approval trace keeps the immutable true human origin: the exact
	// head the human approved and its baseline, never the synthesis.
	if d.Delivery.Approval == nil || d.Delivery.Approval.Head != r.Head ||
		d.Delivery.Approval.Base != r.Review.Base || d.Delivery.Approval.RequestID != "req-queue-667" {
		t.Fatalf("the inherited delivery must keep the original approval trace: %+v", d.Delivery.Approval)
	}
	// The derivation names the approved origin and the synthesis.
	if d.Delivery.Queue == nil || d.Delivery.Queue.Origin != r.Head || d.Delivery.Queue.Synth != syn ||
		d.Delivery.Queue.SynthBase != vj.Base {
		t.Fatalf("the derivation must name the approved origin and the synthesis: %+v", d.Delivery.Queue)
	}
	// The delivery review keeps its original binding while the PR names the
	// synthesized head: the approval the human gave was for that exact old
	// candidate, and it is never re-presented as a review of the synthesis.
	if d.Delivery.Review.Head != r.Head || d.Delivery.Review.Base != r.Review.Base || f.records != 1 {
		t.Fatalf("the recorded review must stay on the original candidate: %+v records=%d", d.Delivery, f.records)
	}
	found := false
	for _, e := range deliveryAuditEvents(t, s, pr, "opaque") {
		if strings.Contains(e.Text, "沿用原人工批准") && strings.Contains(e.Text, r.Head) && strings.Contains(e.Text, syn) {
			found = true
		}
	}
	if !found {
		t.Fatal("the inheritance must record the origin approval, credentials and synthesis in the audit")
	}
	// A second approval after the inherited merge is refused.
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err == nil {
		t.Fatal("an approval after the inherited merge must be refused")
	}
}

func TestQueueExternallyMergedCandidateResolvesFromRemote(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	seedQueueFailures(t, pr, 2, f.base)
	// Someone merges the candidate by hand while it waits in the lane; the
	// fixture records the merged PR truth the resolution must verify.
	gitTest(t, pr.Path, "merge", "--no-ff", "-m", "external", j.Branch)
	f.base = gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	f.pr = p.PR{ID: "pr", Branch: j.Branch, Head: r.Head, Base: r.Review.Base, Merged: true}
	ctx := t.Context()
	next, err := s.Claim(ctx)
	if err != nil || next.Claim != "" {
		t.Fatalf("a delivered candidate must not claim anything: %+v %v", next, err)
	}
	if f.merges != 0 || f.closes != 1 || !f.issues[0].Closed {
		t.Fatalf("the remote truth resolves the issue without a second merge: %+v", f)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Hold != "closed" || d.Drifts != 0 || d.DriftBase != "" || d.Lane != nil {
		t.Fatalf("the resolution clears queue failures and the lane: %+v", d)
	}
}

// A candidate the target already contains must never be resolved from the
// local branch tip alone: without a merged PR record matching the exact
// candidate, the round returns to the Lead for human reconciliation.
func TestQueueContainedTipWithoutMergedPRReturnsToLead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// The branch content reached the target by hand, but no merged PR
	// exists that names this candidate: the local tip alone proves nothing.
	gitTest(t, pr.Path, "merge", "--no-ff", "-m", "external", j.Branch)
	f.base = gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	f.pr = p.PR{}
	ctx := t.Context()
	next, err := s.Claim(ctx)
	if err != nil || next.Queue != nil || next.Handoff == nil {
		t.Fatalf("an unverifiable containment must return to the Lead: %+v %v", next, err)
	}
	if f.closes != 0 {
		t.Fatalf("nothing may close without a verified PR: %+v", f)
	}
}

func TestQueueSurvivesServerRestartMidVerify(t *testing.T) {
	s, f, pr, root := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	// The Server restarts while the Runner is still verifying: the claim
	// and the lane reload from the decision records and the result is
	// still accepted.
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := restarted.Finish(t.Context(), vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	approveSynth(t, restarted, pr, "opaque", syn)
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("a restarted Server completes the queued delivery: %+v", f)
	}
}

// The lane order and its head are rebuilt from the decision records alone:
// a restarted Server keeps the head ahead and dispatches nothing behind it
// while the head's verification is still live.
func TestQueueSurvivesRestartWithOrderIntact(t *testing.T) {
	s, f, pr, root := setup(t, false)
	_, vj, _, _ := parkTwo(t, f, pr, s)
	if vj.Queue == nil {
		t.Fatalf("verify dispatch: %+v", vj)
	}
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	j, err := restarted.Claim(t.Context())
	if err != nil || j.Claim != "" {
		t.Fatalf("the live head must stay ahead after a restart: %+v %v", j, err)
	}
	head := laneOf(t, pr, "opaque")
	if head == nil || head.Stage != laneVerify {
		t.Fatalf("the head's dispatched position survives: %+v", head)
	}
}

func TestQueueVerifyResultMustMatchDispatchedReview(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	tampered := verifyResult(r, syn)
	tampered.Review.Message = "rewritten conclusion"
	if err := s.Finish(t.Context(), vj.Claim, tampered); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.records != 0 {
		t.Fatalf("a rewritten review must not publish: %+v", f)
	}
	d, _ := readDecision(t.Context(), pr, "opaque")
	if d.Hold != "" || d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Handoff.Reason, "不一致") {
		t.Fatalf("the tampered result returns the round to the Lead: %+v", d)
	}
}

func TestQueuesOfDifferentProjectsNeverBlock(t *testing.T) {
	d := t.TempDir()
	gitTest(t, d, "init", "-b", "main")
	gitTest(t, d, "commit", "--allow-empty", "-m", "base")
	d2 := t.TempDir()
	gitTest(t, d2, "init", "-b", "main")
	gitTest(t, d2, "commit", "--allow-empty", "-m", "base")
	pa := p.Project{Name: "alpha", Kind: "local", Path: d, Base: "main"}
	pb := p.Project{Name: "beta", Kind: "local", Path: d2, Base: "main"}
	fa := &fixture{issues: []p.Issue{{ID: "1", Title: "a", Body: "goal"}}, base: gitTest(t, d, "rev-parse", "HEAD")}
	fb := &fixture{issues: []p.Issue{{ID: "9", Title: "b", Body: "goal"}}, base: gitTest(t, d2, "rev-parse", "HEAD")}
	s, err := New(t.TempDir(), []p.Project{pa, pb}, map[string]p.Host{"alpha": fa, "beta": fb}, true)
	if err != nil {
		t.Fatal(err)
	}
	candidateFile(t, pa, "one.txt", "one")
	ja, ra := readyFor(t, s, "1", "one.txt")
	advance(t, fa, pa, "base0", "0")
	if err := s.Finish(t.Context(), ja.Claim, ra); err != nil {
		t.Fatal(err)
	}
	// Alpha's lane dispatches its own verification; Beta's independent
	// issue still receives its ordinary team round right after, and Alpha's
	// parked wait never blocks it.
	ja, err = s.Claim(t.Context())
	if err != nil || ja.Queue == nil || ja.Project.Name != "alpha" {
		t.Fatalf("alpha's lane dispatches its verify job: %+v %v", ja, err)
	}
	jb, err := s.Claim(t.Context())
	if err != nil || jb.Claim == "" || jb.Project.Name != "beta" || jb.Queue != nil || jb.Issue.ID != "9" {
		t.Fatalf("another project's lane must not block scheduling: %+v %v", jb, err)
	}
}

func TestQueueCancelReleasesLanePosition(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(t.Context(), p.Action{Action: "cancel", Project: pr.Name, Issue: "opaque", Text: "不再需要"}); err != nil {
		t.Fatal(err)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("cancel must release the lane: %+v", slot)
	}
	d, _ := readDecision(t.Context(), pr, "opaque")
	if d.Hold != "cancelled" {
		t.Fatalf("cancel keeps its own state: %+v", d)
	}
	_ = r
}

func TestQueueInterruptedVerificationsPauseUntilResume(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	_, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Head != r.Head {
		t.Fatalf("first dispatch: %+v %v", vj, err)
	}
	for n := 1; n <= 3; n++ {
		advanceClock(t, s, 2*ttl)
		next, err := s.Claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		d := readDecisionOr(t, ctx, pr, "opaque")
		if d.Drifts != n || d.DriftBase != "" || len(d.Rounds) != 1 {
			t.Fatalf("interruption %d: %+v", n, d)
		}
		if n < 3 {
			if next.Queue == nil || next.Head != r.Head || next.Claim == vj.Claim ||
				d.Hold != "queue" || d.Lane == nil || d.Lane.Stage != laneVerify || d.Lane.Claim != next.Claim {
				t.Fatalf("the interrupted candidate must dispatch immediately: %+v, %+v", next, d)
			}
			vj = next
		} else if next.Claim != "" || d.Hold != "paused" || d.Lane != nil || d.Handoff == nil || d.Handoff.Head != r.Head || !strings.Contains(d.Detail, "Runner") {
			t.Fatalf("third interruption must pause with a handoff: %+v, %+v", next, d)
		}
	}
	if err := s.Act(ctx, p.Action{Action: "resume", Project: pr.Name, Issue: "opaque"}); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "" || d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("resume must clear the streak: %+v", d)
	}
}

func TestQueueMergeRefusalCountsAfterAcceptance(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	_, r := parkOne(t, s, f, pr)
	ctx := t.Context()
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, vj.Branch)
	s.hosts[pr.Name] = &gated{fixture: f, state: "pending"}
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	seedQueueFailures(t, pr, 2, vj.Base)
	s.hosts[pr.Name] = &mergeStateGate{&partialDiagnoser{gated: &gated{fixture: f, state: "failed"}}}
	// The synthesized candidate parks for a fresh approval first (#667);
	// the approval of the exact synthesis then issues the same merge whose
	// repository refusal charges the queue failure counter and pauses on
	// the third failure.
	approveSynthHeld(t, s, pr, "opaque", syn)
	// The pause is the visible queue outcome the approval surfaces: the
	// action reports the recorded diagnostic instead of returning cleanly.
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err == nil || !strings.Contains(err.Error(), "draft") {
		t.Fatalf("a repository merge refusal is a visible queue outcome, not a clean return: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" || d.Drifts != 3 || d.DriftBase != vj.Base || d.CIFixes != 0 || d.Wait != nil ||
		d.Lane != nil || d.Handoff == nil || d.Handoff.Queue == nil || !strings.Contains(d.Detail, "draft") {
		t.Fatalf("a queue merge refusal must pause on the third failure: %+v", d)
	}
}

func short2(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func TestQueueExternalBranchMoveReturnsToLead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// Someone force-moves the task branch while the candidate waits: the
	// lane refuses to synthesize over an unknown tip and returns the round.
	foreign := gitTest(t, pr.Path, "commit-tree", gitTest(t, pr.Path, "rev-parse", "refs/heads/main^{tree}"), "-p", r.Head, "-m", "external push")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, foreign)
	next, err := s.Claim(t.Context())
	if err != nil || next.Queue != nil || next.Issue.ID != "opaque" || next.Handoff == nil {
		t.Fatalf("an externally moved branch must return to a team round: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "未上报的队列合成提交") && !strings.Contains(next.Handoff.Reason, "外部") {
		t.Fatalf("the return must name the cause: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the lane position is released: %+v", slot)
	}
}

func TestQueuePublishHittingBaselineMoveReparksInPlace(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	// The PR record write lands while the target moves again — a real new
	// tip appears only inside the publish: the same candidate parks in its
	// original position for one more synthesis without a failure.
	tree := gitTest(t, pr.Path, "rev-parse", "refs/heads/main^{tree}")
	parent := gitTest(t, pr.Path, "rev-parse", "refs/heads/main")
	next := gitTest(t, pr.Path, "commit-tree", tree, "-p", parent, "-m", "advance during publish")
	gitTest(t, pr.Path, "update-ref", "refs/heads/main", next)
	s.hosts[pr.Name] = advancingHost{f, true, next}
	if err := s.Finish(t.Context(), vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	slot := laneOf(t, pr, "opaque")
	if slot == nil || slot.Stage != laneWait || slot.Claim != "" || slot.Head != syn {
		t.Fatalf("the candidate must re-park in place, dispatchable again: %+v", slot)
	}
	d, _ := readDecision(t.Context(), pr, "opaque")
	if d.Hold != "queue" || d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("a baseline move during publish is not a failure: %+v", d)
	}
	again, err := s.Claim(t.Context())
	if err != nil || again.Queue == nil || again.Issue.ID != "opaque" {
		t.Fatalf("the re-parked candidate dispatches again: %+v %v", again, err)
	}
}

func TestQueueSurvivesRestartWhileParkedAndRedispatches(t *testing.T) {
	s, f, pr, root := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	vj, err := restarted.Claim(t.Context())
	if err != nil || vj.Queue == nil || vj.Head != r.Head {
		t.Fatalf("the reloaded lane dispatches the parked candidate: %+v %v", vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := restarted.Finish(t.Context(), vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	approveSynth(t, restarted, pr, "opaque", syn)
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the reloaded queue completes the delivery: %+v", f)
	}
}

func TestQueueFailedHostedCIReturnsWithoutQueueFailure(t *testing.T) {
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
	// The synthesized candidate passes the local checks but the hosted CI
	// on the PR fails. Only the CI-fix counter applies.
	gate.state = "failed"
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	// The synthesized candidate parks for a fresh approval first (#667);
	// the approval of the exact synthesis then issues the same merge whose
	// hosted-check refusal returns the round with its cause (the refusal
	// surfaces as the approval's error).
	approveSynthHeld(t, s, pr, "opaque", syn)
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err == nil {
		t.Fatal("the failed hosted merge must refuse the approval")
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Hold != "" || d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Detail, "hosted checks") {
		t.Fatalf("a failed hosted CI returns the round with its cause: %+v", d)
	}
	if d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("hosted CI must not count as a queue failure: %+v", d)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the lane position is released: %+v", slot)
	}
}

// The rebind assumption is dead: a result that rewrites the recorded review
// onto the synthesized candidate is refused — the review keeps pointing at
// the original commits, and the synthesis is bound by the Server's own
// provenance proof instead.
func TestQueueRewrittenReviewEchoRefused(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	rebound := verifyResult(r, syn)
	rebound.Review.Head, rebound.Review.Base = syn, vj.Base
	if err := s.Finish(t.Context(), vj.Claim, rebound); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.records != 0 {
		t.Fatalf("a rewritten review must not publish or be recorded: %+v", f)
	}
	d, _ := readDecision(t.Context(), pr, "opaque")
	if d.Hold != "" || d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Handoff.Reason, "不一致") {
		t.Fatalf("the rebound result returns the round to the Lead: %+v", d)
	}
	if tip := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+j.Branch); tip != r.Head {
		t.Fatalf("the branch must keep the reviewed candidate: %s", tip)
	}
}

// The Server proves the synthesis itself: a commit whose parents are not
// exactly the new baseline and the carried candidate is refused even when
// its tree delta matches the reviewed patch.
func TestQueueSynthWithWrongParentsRefused(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	tree := gitTest(t, pr.Path, "rev-parse", syn+"^{tree}")
	fake := gitTest(t, pr.Path, "commit-tree", tree, "-p", vj.Base, "-m", "single-parent synth")
	if err := s.Finish(t.Context(), vj.Claim, verifyResult(r, fake)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	d, _ := readDecision(t.Context(), pr, "opaque")
	if d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Handoff.Reason, "父提交") {
		t.Fatalf("a synthesis without the exact two parents is refused: %+v", d)
	}
}

// A baseline that edits the candidate's own file — even at other lines,
// where git would merge cleanly — is inside the affected scope judged from
// the reviewed baseline: the lane returns the round without synthesizing
// anything the review never saw.
func TestQueueLineMergedBaselineReturnsWithoutDispatch(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	advance(t, f, pr, "seed.txt", "a\nb\nc\nd\n")
	candidateFile(t, pr, "seed.txt", "a\nb\nC\nd\n")
	j, r := readyFor(t, s, "opaque", "")
	advance(t, f, pr, "seed.txt", "A\nb\nc\nd\n")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(t.Context())
	if err != nil || next.Queue != nil || next.Handoff == nil {
		t.Fatalf("a line-merged baseline must return to a team round, never a verify job: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "受影响范围") || !strings.Contains(next.Handoff.Reason, "seed.txt") {
		t.Fatalf("the return must name the affected scope: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the lane position is released: %+v", slot)
	}
}

// A rename performed by the baseline while the candidate edits the old
// path touches the reviewed scope itself: the lane returns the round to a
// real team instead of carrying the reviewed change under a path the
// review never named.
func TestQueueRenamedByBaselineReturnsWithoutDispatch(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	advance(t, f, pr, "seed.txt", "a\nb\nc\n")
	candidateFile(t, pr, "seed.txt", "a\nb\nC\n")
	j, r := readyFor(t, s, "opaque", "")
	resetIndex(t, pr.Path)
	gitTest(t, pr.Path, "mv", "seed.txt", "moved.txt")
	gitTest(t, pr.Path, "add", "-A")
	tree := gitTest(t, pr.Path, "write-tree")
	parent := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	tip := gitTest(t, pr.Path, "commit-tree", tree, "-p", parent, "-m", "rename seed")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+pr.Base, tip)
	resetIndex(t, pr.Path)
	f.base = tip
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(t.Context())
	if err != nil || next.Queue != nil || next.Handoff == nil {
		t.Fatalf("a renamed-by-baseline candidate must return to a team round: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "受影响范围") {
		t.Fatalf("the return must name the affected scope: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the lane position is released: %+v", slot)
	}
}

// A rewritten baseline — the parked candidate's baseline no longer on the
// target branch — can never be integrated safely and returns to the Lead.
func TestQueueBaselineRewriteReturnsToLead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	tree := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base+"^{tree}")
	orphan := gitTest(t, pr.Path, "commit-tree", tree, "-m", "unrelated root")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+pr.Base, orphan)
	f.base = orphan
	next, err := s.Claim(t.Context())
	if err != nil || next.Queue != nil || next.Handoff == nil {
		t.Fatalf("a rewritten baseline must return to a team round: %+v %v", next, err)
	}
	if !strings.Contains(next.Handoff.Reason, "基线") {
		t.Fatalf("the return must name the baseline problem: %+v", next.Handoff.Reason)
	}
	if slot := laneOf(t, pr, "opaque"); slot != nil {
		t.Fatalf("the lane position is released: %+v", slot)
	}
}

// An old Runner without the queue entry answers a verify claim through its
// normal model path: its result can never carry the synthesis proof, so it
// is refused and the round returns to the Lead — never merged, never
// rebound onto the synthesized state.
func TestQueueOldRunnerModelResultCannotMerge(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	old := p.Result{Status: "ready", Head: r.Head, Review: r.Review, Summary: "model round", Evidence: "checked"}
	if err := s.Finish(t.Context(), vj.Claim, old); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.records != 0 {
		t.Fatalf("a model-path answer must not merge or record: %+v", f)
	}
	d, _ := readDecision(t.Context(), pr, "opaque")
	if d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Handoff.Reason, "父提交") {
		t.Fatalf("the old-runner result returns the round to the Lead: %+v", d)
	}
}

// Hosted CI is bound to the exact synthesized commit: the host-level gate
// refuses to pass any PR whose head is not the synthesis, so a merge can
// only follow a publish that actually carried the new commit.
func TestQueueHostedCIJudgesOnlyTheSynthesizedHead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	s.hosts[pr.Name] = &ciBoundGate{fixture: f, expected: syn}
	if err := s.Finish(t.Context(), vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	approveSynth(t, s, pr, "opaque", syn)
	if f.merges != 1 || !f.pr.Merged || f.pr.Head != syn {
		t.Fatalf("only the exact synthesized head passes the hosted gate and merges: %+v", f.pr)
	}
}

type ciBoundGate struct {
	*fixture
	expected string
}

func (c *ciBoundGate) Merge(ctx context.Context, pr p.PR) error {
	if pr.Head != c.expected {
		return checkError("pending")
	}
	return c.fixture.Merge(ctx, pr)
}

// A forged synthesis with the exact two parents but an extra change in its
// tree cannot pass: the tree delta from the new baseline must equal the
// carried candidate's own patch, byte for byte, or the round returns to the
// Lead — a dishonest Runner never merges.
func TestQueueForgedSynthesisWithExtraChangeRefused(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	// Build the forgery in a throwaway clone: the real merge plus one file
	// nobody reviewed, committed with the exact parents the proofs expect.
	clone := t.TempDir()
	gitTest(t, clone, "clone", "--shared", "--no-checkout", pr.Path, ".")
	gitTest(t, clone, "checkout", "--detach", vj.Base)
	gitTest(t, clone, "merge", "--no-ff", "--no-edit", r.Head)
	if err := os.WriteFile(filepath.Join(clone, "smuggled.txt"), []byte("extra\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, clone, "add", "smuggled.txt")
	tree := gitTest(t, clone, "write-tree")
	evil := gitTest(t, clone, "commit-tree", tree, "-p", vj.Base, "-p", r.Head, "-m", "forged synthesis")
	gitTest(t, pr.Path, "fetch", clone, evil)
	if err := s.Finish(t.Context(), vj.Claim, verifyResult(r, evil)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	d, _ := readDecision(t.Context(), pr, "opaque")
	if d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Handoff.Reason, "树变更") {
		t.Fatalf("a synthesis beyond the reviewed patch must return to the Lead: %+v", d)
	}
	if tip := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+j.Branch); tip != r.Head {
		t.Fatalf("the branch must keep the reviewed candidate: %s", tip)
	}
}
