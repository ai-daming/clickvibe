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

// A queue synthesis that failed hosted CI binds the reviewed origin the
// derivation stands on, not only the synthesized head it ran on: the next
// reclaim must not offer the recorded approval of the origin for
// re-delivery, the unchanged origin re-judged by the gate replays the same
// owed fix, and a repaired candidate delivers (#988).
func TestQueueCIFailureBindsReviewedOrigin(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f, state: ""}
	s.hosts[pr.Name] = gate
	j, r := readyFor(t, s, "opaque", "one.txt")
	r.Review = completeApproval(j, r, 1)
	oldTip := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	advance(t, f, pr, "base0", "0")
	ctx := t.Context()
	if err := s.recordRound(ctx, j.Claim, r.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	gate.state = "failed"
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.CIFixes != 1 || d.Handoff == nil || d.Handoff.Queue == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != syn || d.Handoff.Head != r.Head {
		t.Fatalf("the queue failure keeps the derivation and binds the synthesized diagnosis: %+v", d.Handoff)
	}

	// The failed re-verification leaves the synthesized candidate on the
	// task branch and the target advanced; a payload where the reviewed
	// origin is still the reclaimable candidate — the target back on the
	// reviewed baseline and the task branch still holding the origin, as
	// under an older Server that never published the synthesis — is the
	// case the derivation binding exists for.
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+pr.Base, oldTip)
	resetIndex(t, pr.Path)
	f.base = oldTip
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, r.Head)

	// The reclaim must not name a recovery or a receipt for the reviewed
	// origin: the derivation ties it to the failed synthesized candidate.
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatalf("reclaim: %v", err)
	}
	if j2.Recovery != nil || j2.ResumeEvidence != "" {
		t.Fatalf("a queue-derived pending CI failure blocks recovery and receipt resume of the origin: %+v %+v", j2.Recovery, j2.ResumeEvidence)
	}
	if j2.Handoff == nil || j2.Handoff.CI == nil || j2.Handoff.CI.Head != syn || j2.Handoff.Queue == nil {
		t.Fatalf("the reclaim carries the derivation-bound diagnosis: %+v", j2.Handoff)
	}
	// The unchanged origin re-judged by the gate replays the same owed
	// fix — the pending diagnosis resolves through the derivation to the
	// same reviewed source — and never charges a second round.
	if err := s.recordRound(ctx, j2.Claim, resubmitSame(j2, r.Head, 2).Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j2.Claim, resubmitSame(j2, r.Head, 2)); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, "opaque")
	if d.CIFixes != 1 || d.Hold != "" || f.merges != 0 {
		t.Fatalf("the unchanged origin never charges a second round: %+v", d)
	}

	// A repaired candidate passes the checks, delivers and clears the budget.
	j3, err := s.Claim(ctx)
	if err != nil || j3.Claim == "" {
		t.Fatalf("claim after repair: %v", err)
	}
	h2 := gitTest(t, j3.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j3.Base, "-m", "queue repair")
	gitTest(t, j3.Project.Path, "update-ref", "refs/heads/"+j3.Branch, h2)
	gate.state = ""
	r3 := resubmitSame(j3, h2, 3)
	if err := s.recordRound(ctx, j3.Claim, r3.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j3.Claim, r3); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("the repaired candidate delivers: %+v", f)
	}
	d, _ = readDecision(ctx, pr, "opaque")
	if d.CIFixes != 0 {
		t.Fatalf("a confirmed merge clears the fix budget: %+v", d)
	}
}

// Under the manual approval policy the hosted-CI precheck precedes the
// human approval: a pending gate waits before approval opens, a failed
// verdict at the resume re-read returns the round to the Lead, a reclaim
// carries no re-delivery credential, the unchanged replay does not
// re-charge, and the repaired candidate re-enters the gate, opens the
// approval hold and delivers after the human approves.
func TestManualApprovalPrecheckReclaimRepairs(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f) // verdict "pending"
	ctx := t.Context()

	j1, r1 := ready(t, s)
	r1.Review = completeApproval(j1, r1, 1)
	h1 := r1.Head
	if err := s.recordRound(ctx, j1.Claim, r1.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	exhaustApprovalGate(t, s, j1)
	h.verdict = "failed"
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j1.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j1.Issue.ID)
	if d.CIFixes != 1 || d.Hold != "" || d.Handoff == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != h1 || f.merges != 0 {
		t.Fatalf("the failed precheck verdict returns the round to the Lead charged once: %+v", d)
	}

	// The reclaim carries no recovery or receipt for the failing candidate.
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatalf("reclaim: %v", err)
	}
	if j2.Recovery != nil || j2.ResumeEvidence != "" || j2.Handoff == nil || j2.Handoff.CI == nil {
		t.Fatalf("the reclaim carries only the bound diagnosis: %+v", j2)
	}

	// The replay re-enters the gate and its failed verdict returns the
	// same unrepaired candidate to the Lead without charging again.
	if err := s.recordRound(ctx, j2.Claim, resubmitSame(j2, h1, 2).Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j2.Claim, resubmitSame(j2, h1, 2)); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j1.Issue.ID)
	if d.CIFixes != 1 || d.Hold != "" || f.merges != 0 {
		t.Fatalf("the unchanged replay never charges or delivers under the manual policy: %+v", d)
	}

	// The repaired candidate passes the gate, opens the approval hold and
	// delivers after the human approves; the confirmed merge clears the
	// budget.
	j3, err := s.Claim(ctx)
	if err != nil || j3.Claim == "" {
		t.Fatalf("claim after repair: %v", err)
	}
	h2 := gitTest(t, j3.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j3.Base, "-m", "manual fix")
	gitTest(t, j3.Project.Path, "update-ref", "refs/heads/"+j3.Branch, h2)
	h.verdict = ""
	r3 := resubmitSame(j3, h2, 3)
	if err := s.recordRound(ctx, j3.Claim, r3.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j3.Claim, r3); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j1.Issue.ID)
	if d.Hold != "approval" || f.merges != 0 {
		t.Fatalf("the manual policy still waits for the human approval: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j1.Issue.ID, Head: h2, Base: j3.Base}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("the human-approved repaired candidate delivers: %+v", f)
	}
	d, _ = readDecision(ctx, pr, j1.Issue.ID)
	if d.CIFixes != 0 {
		t.Fatalf("a confirmed merge clears the fix budget: %+v", d)
	}
}

// Diagnostic details on the same unrepaired candidate are not a new
// failure: a different failed-job set, a truncated list or a diagnosis
// whose fetch failed entirely all replay the same owed fix and never
// charge a second round; only a new candidate head does.
func TestCIFailureDedupIgnoresDiagnosticChanges(t *testing.T) {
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

	for n, alter := range []func(*p.CIDiagnosis){
		func(d *p.CIDiagnosis) { d.Failed[0].Job = "ci/lint" },
		func(d *p.CIDiagnosis) { d.Failed = nil; d.Note = "诊断暂不可读，仅保留已知失败" },
		func(d *p.CIDiagnosis) {
			d.Failed = append(d.Failed, p.CIFailure{Job: "ci/extra", Cause: "新增判定"})
		},
	} {
		j2, err := s.Claim(ctx)
		if err != nil || j2.Claim == "" {
			t.Fatalf("reclaim %d: %v", n, err)
		}
		other := ciDiagFor(h1)
		alter(&other)
		dg.diag = other
		if err := s.recordRound(ctx, j2.Claim, resubmitSame(j2, h1, n+2).Review); err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, j2.Claim, resubmitSame(j2, h1, n+2)); err != nil {
			t.Fatal(err)
		}
		d, _ := readDecision(ctx, pr, j1.Issue.ID)
		if d.CIFixes != 1 || d.Hold != "" {
			t.Fatalf("changed diagnostic details on the unrepaired candidate must not charge again (case %d): %+v", n, d)
		}
	}
}

// A real next claim after a failed queue synthesis can name the exact
// synthesized head on the task branch — the refs stay where the failed
// re-verification left them — and an ordinary review of that same head
// submitted as a fresh result fails the same hosted checks again. The
// exact checked head is the same failing change regardless of which
// derivation resolves it, so the replay never charges a second round,
// the returned handoff keeps the origin binding for an older payload,
// and a repaired candidate still delivers (#988).
func TestQueueSynthOrdinaryReviewReplayChargesOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	dg := &diagnosing{gated: &gated{fixture: f}}
	s.hosts[pr.Name] = dg
	j, r := readyFor(t, s, "opaque", "one.txt")
	r.Review = completeApproval(j, r, 1)
	origin := r.Head
	advance(t, f, pr, "base0", "0")
	ctx := t.Context()
	if err := s.recordRound(ctx, j.Claim, r.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, origin, j.Branch)
	dg.state = "failed"
	dg.diag = ciDiagFor(syn)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.CIFixes != 1 || d.Handoff == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != syn || d.Handoff.Queue == nil {
		t.Fatalf("the failed synthesis charges once and binds the checked head: %+v", d.Handoff)
	}

	// No refs rewound and no new queue trace: the target stays advanced and
	// the task branch still holds the synthesized head, so the real next
	// claim names the exact head the failed checks ran on.
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatalf("reclaim: %v", err)
	}
	if j2.Head != syn {
		t.Fatalf("the reclaim names the synthesized head still on the task branch: %q != %q", j2.Head, syn)
	}
	if j2.Recovery != nil || j2.ResumeEvidence != "" {
		t.Fatalf("a pending CI failure blocks recovery and receipt resume: %+v %+v", j2.Recovery, j2.ResumeEvidence)
	}
	if j2.Handoff == nil || j2.Handoff.CI == nil || j2.Handoff.CI.Head != syn {
		t.Fatalf("the reclaim carries the diagnosis of the actual checked head: %+v", j2.Handoff)
	}

	// The same synthesized head is reviewed and submitted as an ordinary
	// result and fails the same hosted checks again: the exact checked head
	// equals the pending diagnosis, so this is the same replay and never a
	// second charge.
	r2 := resubmitSame(j2, syn, 2)
	if err := s.recordRound(ctx, j2.Claim, r2.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, "opaque")
	if d.CIFixes != 1 || d.Hold != "" || f.merges != 0 {
		t.Fatalf("the same checked head is the same replay and never charges twice: %+v", d)
	}
	if !strings.Contains(d.Detail, "不重复计数") {
		t.Fatalf("the user-visible return names the non-charging: %q", d.Detail)
	}
	// The recorded replay keeps the origin binding the derivation carried:
	// an older payload whose recoverable candidate is the reviewed origin
	// stays blocked from re-delivering the same failing change.
	if d.Handoff == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != syn || !d.Handoff.BindsCI(origin) {
		t.Fatalf("the replay recording keeps the origin binding: %+v", d.Handoff)
	}

	// A repaired candidate passes the checks, delivers and clears the budget.
	j3, err := s.Claim(ctx)
	if err != nil || j3.Claim == "" {
		t.Fatalf("claim after repair: %v", err)
	}
	h2 := gitTest(t, j3.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j3.Base, "-m", "post-synth repair")
	gitTest(t, j3.Project.Path, "update-ref", "refs/heads/"+j3.Branch, h2)
	dg.state = ""
	r3 := resubmitSame(j3, h2, 3)
	if err := s.recordRound(ctx, j3.Claim, r3.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j3.Claim, r3); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("the repaired candidate delivers: %+v", f)
	}
	d, _ = readDecision(ctx, pr, "opaque")
	if d.CIFixes != 0 {
		t.Fatalf("a confirmed merge clears the fix budget: %+v", d)
	}
}

// The resume offer is refused for the reviewed origin when the pending
// diagnosis binds it only through the queue derivation — the synthesized
// head is what the checks judged, the origin is what a receipt would
// re-deliver — and a failure of another candidate never blocks a receipt.
func TestResumeOfferBlockedByDerivedCI(t *testing.T) {
	t.Parallel()
	const origin, synth, other = "1111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222", "3333333333333333333333333333333333333333"
	s, _, _, _ := setup(t, false)
	ctx := t.Context()
	const ciReason = "The archived ready receipt cannot resume: hosted CI failed on this exact candidate and its repair is still owed to the Lead."
	d := decision{Handoff: &p.Handoff{
		Head:  origin,
		Queue: &p.QueueDerivation{Origin: origin, Synth: synth},
		CI:    &p.CIDiagnosis{Head: synth},
	}}
	j := p.Job{Head: origin}
	s.offerResume(ctx, &j, d)
	if j.ResumeUnavailableReason != ciReason {
		t.Fatalf("the derivation must bind the origin's receipt: %q", j.ResumeUnavailableReason)
	}
	j2 := p.Job{Head: synth}
	s.offerResume(ctx, &j2, d)
	if j2.ResumeUnavailableReason != ciReason {
		t.Fatalf("the synthesized head binds directly: %q", j2.ResumeUnavailableReason)
	}
	j3 := p.Job{Head: other}
	s.offerResume(ctx, &j3, d)
	if j3.ResumeUnavailableReason == ciReason {
		t.Fatal("another candidate's receipt is not blocked by this failure")
	}
}
