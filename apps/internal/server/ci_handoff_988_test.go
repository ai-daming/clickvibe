package server

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// reviewedBasis builds the complete review basis a real Runner records with
// its formal approval: the claim's human-feedback digest, the configured
// check fingerprint and an empty collected pending snapshot.
func reviewedBasis(j p.Job) *p.ReviewBasis {
	return &p.ReviewBasis{
		FeedbackHuman: j.FeedbackHuman,
		Checks:        p.CheckSet(j.Project.Checks),
		Pending:       []p.EvidenceItem{},
	}
}

// completeApproval returns the ready result's review completed into a
// structurally full approval of the exact candidate, the shape a real
// independent review produces and delivery recovery re-verifies.
func completeApproval(j p.Job, r p.Result, round int) p.Review {
	rec := r.Review
	rec.Round = round
	rec.Reviewer = "review"
	rec.Guidance = "guidance-1"
	rec.Evidence = "verified feature.txt contents"
	rec.Basis = reviewedBasis(j)
	return rec
}

// resubmitSame returns a fresh ready result that re-delivers the exact
// candidate a previous round already delivered, with a new review round of
// that unchanged candidate — the reclaim that used to re-publish the same
// failing commit.
func resubmitSame(j p.Job, head string, round int) p.Result {
	return p.Result{Status: "ready", Summary: "resubmit", Head: head, Evidence: "candidate, changed files and check results",
		Review: p.Review{Decision: "approve", Message: "ok", Head: head,
			Base: j.Base, Digest: j.Digest, Round: round,
			Reviewer: "review", Guidance: "guidance-1", Evidence: "verified feature.txt contents", Basis: reviewedBasis(j)}}
}

// A complete prior approval must not auto-deliver the failing candidate:
// after a hosted-CI failure the next claim carries the bound diagnosis to
// the Lead and no recovery or receipt credential, the same unchanged
// failure charges the fix budget once across reclaims, a Server restart
// and a manual resume, and a genuinely repaired candidate delivers.
func TestCIFailureReachesLeadBeforeRecoveryAndCountsOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}}
	s.hosts[pr.Name] = dg
	ctx := t.Context()

	j1, r1 := ready(t, s)
	r1.Review = completeApproval(j1, r1, 1)
	h1 := r1.Head
	dg.diag = ciDiagFor(h1)
	if err := s.recordRound(ctx, j1.Claim, r1.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j1.Issue.ID)
	if d.CIFixes != 1 || d.Handoff == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != h1 {
		t.Fatalf("the failed round returns to the Lead charged once: %+v", d)
	}

	// The reclaim must not name a recovery or a receipt for the failing
	// candidate: the Lead starts on the diagnosis instead.
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatalf("reclaim: %v", err)
	}
	if j2.Recovery != nil {
		t.Fatalf("a pending CI failure blocks approval recovery: %+v", j2.Recovery)
	}
	if j2.ResumeEvidence != "" {
		t.Fatalf("a pending CI failure blocks receipt resume: %+v", j2.ResumeEvidence)
	}
	if j2.Handoff == nil || j2.Handoff.CI == nil || j2.Handoff.CI.Head != h1 {
		t.Fatalf("the reclaim carries the bound diagnosis to the Lead: %+v", j2.Handoff)
	}

	// The same candidate is re-delivered unchanged and fails the same
	// hosted check again: still one charged round, still with the Lead.
	dg.diag = ciDiagFor(h1)
	if err := s.recordRound(ctx, j2.Claim, resubmitSame(j2, h1, 2).Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j2.Claim, resubmitSame(j2, h1, 2)); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j1.Issue.ID)
	if d.CIFixes != 1 || d.Hold != "" {
		t.Fatalf("the same unchanged failure never charges twice: %+v", d)
	}
	if !strings.Contains(d.Detail, "不重复计数") {
		t.Fatalf("the user-visible return names the non-charging: %q", d.Detail)
	}

	// A Server restart keeps the failure owed exactly once.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: dg}, true)
	if err != nil {
		t.Fatal(err)
	}
	j3, err := s2.Claim(ctx)
	if err != nil || j3.Claim == "" {
		t.Fatalf("claim after restart: %v", err)
	}
	if j3.Recovery != nil || j3.ResumeEvidence != "" || j3.Handoff == nil || j3.Handoff.CI == nil {
		t.Fatalf("after restart the diagnosis still reaches the Lead with no recovery credential: %+v", j3.Handoff)
	}
	d2, _ := readDecision(ctx, pr, j1.Issue.ID)
	if d2.CIFixes != 1 {
		t.Fatalf("the restart keeps the charged count: %+v", d2)
	}
	if err := s2.recordRound(ctx, j3.Claim, resubmitSame(j3, h1, 3).Review); err != nil {
		t.Fatal(err)
	}
	if err := s2.Finish(ctx, j3.Claim, resubmitSame(j3, h1, 3)); err != nil {
		t.Fatal(err)
	}
	d2, _ = readDecision(ctx, pr, j1.Issue.ID)
	if d2.CIFixes != 1 || d2.Hold != "" {
		t.Fatalf("the same failure stays charged once across the restart: %+v", d2)
	}

	// A manual pause releases the automatic loop; after the human resume
	// the unchanged failure still does not re-charge, and the diagnosis
	// keeps reaching the Lead.
	if err := s2.Act(ctx, p.Action{Project: pr.Name, Issue: j1.Issue.ID, Action: "pause", Text: "human looks", RequestID: "pause-988"}); err != nil {
		t.Fatal(err)
	}
	if err := s2.Act(ctx, p.Action{Project: pr.Name, Issue: j1.Issue.ID, Action: "resume", RequestID: "resume-988"}); err != nil {
		t.Fatal(err)
	}
	j4, err := s2.Claim(ctx)
	if err != nil || j4.Claim == "" {
		t.Fatalf("claim after resume: %v", err)
	}
	if j4.Handoff == nil || j4.Handoff.CI == nil {
		t.Fatalf("after the human resume the diagnosis still reaches the Lead: %+v", j4.Handoff)
	}
	if err := s2.recordRound(ctx, j4.Claim, resubmitSame(j4, h1, 4).Review); err != nil {
		t.Fatal(err)
	}
	if err := s2.Finish(ctx, j4.Claim, resubmitSame(j4, h1, 4)); err != nil {
		t.Fatal(err)
	}
	d2, _ = readDecision(ctx, pr, j1.Issue.ID)
	if d2.Hold != "" {
		t.Fatalf("the unchanged failure never re-pauses the issue: %+v", d2)
	}

	// The repaired candidate passes the hosted checks and delivers; the
	// confirmed merge clears the budget.
	j5, err := s2.Claim(ctx)
	if err != nil || j5.Claim == "" {
		t.Fatalf("claim after repair: %v", err)
	}
	h2 := gitTest(t, j5.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j5.Base, "-m", "real fix")
	gitTest(t, j5.Project.Path, "update-ref", "refs/heads/"+j5.Branch, h2)
	dg.state = ""
	r5 := resubmitSame(j5, h2, 5)
	if err := s2.recordRound(ctx, j5.Claim, r5.Review); err != nil {
		t.Fatal(err)
	}
	if err := s2.Finish(ctx, j5.Claim, r5); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("the repaired candidate delivers: %+v", f)
	}
	d2, _ = readDecision(ctx, pr, j1.Issue.ID)
	if d2.CIFixes != 0 {
		t.Fatalf("a confirmed merge clears the fix budget: %+v", d2)
	}
}

// A failure of a genuinely new candidate charges its own round: the
// once-only rule never merges two distinct failures into one.
func TestCIFailureDistinctCandidatesChargeEach(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}}
	s.hosts[pr.Name] = dg
	ctx := t.Context()

	j1, r1 := ready(t, s)
	r1.Review = completeApproval(j1, r1, 1)
	dg.diag = ciDiagFor(r1.Head)
	if err := s.recordRound(ctx, j1.Claim, r1.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	j2, _ := s.Claim(ctx)
	h2 := gitTest(t, j2.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j2.Base, "-m", "attempt 2")
	gitTest(t, j2.Project.Path, "update-ref", "refs/heads/"+j2.Branch, h2)
	dg.diag = ciDiagFor(h2)
	if err := s.recordRound(ctx, j2.Claim, resubmitSame(j2, h2, 2).Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j2.Claim, resubmitSame(j2, h2, 2)); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j1.Issue.ID)
	if d.CIFixes != 2 {
		t.Fatalf("a genuinely new failed candidate charges its own round: %+v", d)
	}
	if ci := d.Handoff.CI; ci == nil || ci.Head != h2 {
		t.Fatalf("the diagnosis follows the new candidate: %+v", d.Handoff)
	}
}

// A distinct failed job on the same candidate is a new failure, not a
// repeat of the pending one.
func TestCIFailureNewFailedJobCharges(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}}
	s.hosts[pr.Name] = dg
	ctx := t.Context()

	j1, r1 := ready(t, s)
	r1.Review = completeApproval(j1, r1, 1)
	h1 := r1.Head
	dg.diag = ciDiagFor(h1)
	if err := s.recordRound(ctx, j1.Claim, r1.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	j2, _ := s.Claim(ctx)
	other := ciDiagFor(h1)
	other.Failed[0].Job = "ci/lint"
	dg.diag = other
	if err := s.recordRound(ctx, j2.Claim, resubmitSame(j2, h1, 2).Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j2.Claim, resubmitSame(j2, h1, 2)); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j1.Issue.ID)
	if d.CIFixes != 2 {
		t.Fatalf("a different failed job is a new failure: %+v", d)
	}
}
