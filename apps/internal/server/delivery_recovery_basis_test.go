package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recordApproval records a formal approval with an explicit review basis
// on a live ready claim, without ever archiving a ready receipt — the
// interrupted delivery whose recovery these tests probe. The
// journal-summary fixture is archived so a review-kind pending entry
// confirms.
func recordApproval(t *testing.T, s *Server, j p.Job, r p.Result, basis *p.ReviewBasis) p.Review {
	t.Helper()
	ctx := t.Context()
	out := "fixture\x00review-model-out"
	outDigest := digest64(t, "review-model-out")
	originalFixture(t, s, "review-out", j.Issue.ID, outDigest, []byte(out))
	summary := p.JournalSummary{Version: 1, Outcome: "ok", Files: []p.JournalEntry{{Rel: "model_out", Digest: outDigest, Size: int64(len(out))}}}
	summaryBody, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	ev := p.Event{Agent: "reviewer", Role: "reviewer", Kind: p.JournalKind, ID: "review-evidence", Text: string(summaryBody), Session: p.RunSession(j.Claim)}
	if err := s.Log(ctx, j.Claim, ev); err != nil {
		t.Fatal(err)
	}
	rec := r.Review
	rec.Reviewer, rec.Guidance, rec.Round = "builtin", "aa110001", 1
	rec.Evidence = "review evidence"
	rec.Basis = basis
	if basis != nil {
		for i := range basis.Pending {
			if basis.Pending[i].Kind == p.EvidenceKindReview {
				basis.Pending[i].Event = p.ArchiveEventID(j.Claim, ev.ID)
			}
		}
	}
	if err := s.recordRound(ctx, j.Claim, rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// fullBasis is the basis of an approval that binds the feedback and check
// facts it was conducted under, with the pending-evidence snapshot.
func fullBasis(j p.Job, pending []p.EvidenceItem) *p.ReviewBasis {
	return &p.ReviewBasis{
		FeedbackHuman: j.FeedbackHuman,
		Checks:        p.CheckSet(j.Project.Checks),
		Pending:       pending,
	}
}

// laterConclusion records a second formal round after the approval, so the
// recorded history no longer ends on a full-candidate approval.
func laterConclusion(t *testing.T, s *Server, j p.Job, head, decision string) {
	t.Helper()
	rec := p.Review{Decision: decision, Message: "a later verdict", Head: head, Base: j.Base, Digest: j.Digest, Round: 2, Reviewer: "builtin", Guidance: "aa110001"}
	if err := s.recordRound(t.Context(), j.Claim, rec); err != nil {
		t.Fatal(err)
	}
}

// A recorded approval is reused only while every fact it bound still
// verifies: a moved baseline, a changed requirement, a plan recorded or
// revised after the review, a changed check list, a newer superseding or
// blocking conclusion, a basis that was never recorded and a basis without
// the pending-evidence snapshot all refuse recovery at dispatch — the
// ordinary flow takes over, and no old approval is presumed.
func TestRecoveryRefusesChangedBasis(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"baseline moved", "requirement changed", "plan recorded after the review", "check list changed", "superseded by a new conclusion", "blocked by a later wait", "no review basis", "no pending-evidence snapshot"} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			j, r := ready(t, s)
			var pending []p.EvidenceItem
			if name != "no pending-evidence snapshot" {
				pending = []p.EvidenceItem{{Kind: p.EvidenceKindReview}}
			}
			switch name {
			case "no review basis":
				recordApproval(t, s, j, r, nil)
			case "no pending-evidence snapshot":
				recordApproval(t, s, j, r, &p.ReviewBasis{FeedbackHuman: j.FeedbackHuman})
			default:
				recordApproval(t, s, j, r, fullBasis(j, pending))
			}
			switch name {
			case "baseline moved":
				tree := gitTest(t, pr.Path, "mktree")
				f.base = gitTest(t, pr.Path, "commit-tree", tree, "-p", f.base, "-m", "baseline advance")
			case "requirement changed":
				f.issues[0].Body = "changed requirement"
			case "plan recorded after the review":
				if err := s.recordSpec(ctx, j.Claim, j.Digest, "a plan recorded after the review"); err != nil {
					t.Fatal(err)
				}
			case "check list changed":
				pr.Checks = [][]string{{"go", "test"}}
				s.projects[pr.Name] = pr
			case "superseded by a new conclusion":
				laterConclusion(t, s, j, r.Head, "changes")
			case "blocked by a later wait":
				laterConclusion(t, s, j, r.Head, "wait")
			}
			s.now = func() time.Time { return time.Now().Add(time.Hour) }
			next, err := s.Claim(ctx)
			if err != nil || next.Claim == "" {
				t.Fatal("reclaim", err)
			}
			if next.Recovery != nil || next.ResumeEvidence != "" {
				t.Fatalf("%s: recovery offered on a changed basis: %+v %+v", name, next.Recovery, next.ResumeEvidence)
			}
			if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) < 1 {
				t.Fatalf("recorded history disturbed: %+v %v", d, err)
			}
		})
	}
}

// A project that requires a recorded delivery plan cannot recover an
// approval conducted without one — the delivery gate demands a bound plan
// the recovery could never produce, so dispatch never names it. A complete
// receipt still resumes on the unchanged gate, and an approval that does
// bind the recorded plan still recovers: the narrowing touches only the
// planless recovery, never the full-receipt precedence.
func TestRecoveryRequireSpecNeedsARecordedPlan(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"planless approval refused", "complete receipt resumes", "approval with the recorded plan recovers"} {
		t.Run(name, func(t *testing.T) {
			s, _, pr, _ := setup(t, false)
			ctx := t.Context()
			// The policy is part of the recorded receipt: RequireSpec is set
			// before the first claim, the way a plan-requiring project runs.
			pr.RequireSpec = true
			s.projects[pr.Name] = pr
			j, r := ready(t, s)
			rec := recordApproval(t, s, j, r, fullBasis(j, nil))
			switch name {
			case "approval with the recorded plan recovers":
				if err := s.recordSpec(ctx, j.Claim, j.Digest, "the recorded plan"); err != nil {
					t.Fatal(err)
				}
				rec.Basis = &p.ReviewBasis{
					Spec: "the recorded plan", SpecDigest: j.Digest,
					FeedbackHuman: j.FeedbackHuman, Checks: p.CheckSet(j.Project.Checks),
					Pending: []p.EvidenceItem{},
				}
				// Re-record the same round with the plan bound, the way a
				// review conducted under the recorded plan would have.
				d, err := readDecision(ctx, pr, j.Issue.ID)
				if err != nil {
					t.Fatal(err)
				}
				d.Rounds = d.Rounds[:len(d.Rounds)-1]
				if err := d.save(ctx, pr, j.Issue.ID); err != nil {
					t.Fatal(err)
				}
				if err := s.recordRound(ctx, j.Claim, rec); err != nil {
					t.Fatal(err)
				}
			case "complete receipt resumes":
				// A plan-requiring project's receipt carries the plan it
				// delivered under; the resume gate must stay exactly as
				// strong as without RequireSpec.
				if err := s.recordSpec(ctx, j.Claim, j.Digest, "the recorded plan"); err != nil {
					t.Fatal(err)
				}
				rr := r
				rr.Review = rec
				rr.Spec = "the recorded plan"
				rr.Evidence = "candidate, changed files and check results"
				data, err := json.Marshal(rr)
				if err != nil {
					t.Fatal(err)
				}
				ev := p.Event{Agent: "runner", Role: "runner", Kind: "decision", ID: "node.finish", Text: string(data), Session: p.RunSession(j.Claim)}
				if err := s.Log(ctx, j.Claim, ev); err != nil {
					t.Fatal(err)
				}
			}
			s.now = func() time.Time { return time.Now().Add(time.Hour) }
			next, err := s.Claim(ctx)
			if err != nil || next.Claim == "" {
				t.Fatal("reclaim", err)
			}
			switch name {
			case "planless approval refused":
				if next.Recovery != nil || next.ResumeEvidence != "" {
					t.Fatalf("recovery offered without a recordable plan: %+v %+v", next.Recovery, next.ResumeEvidence)
				}
			case "complete receipt resumes":
				if next.ResumeEvidence == "" || next.Recovery != nil {
					t.Fatalf("complete receipt lost its precedence under RequireSpec: %+v %+v", next.ResumeEvidence, next.Recovery)
				}
			case "approval with the recorded plan recovers":
				if next.ResumeEvidence != "" || next.Recovery == nil || next.Recovery.Head != r.Head {
					t.Fatalf("recovery not offered on the plan-bound approval: %+v %+v", next.ResumeEvidence, next.Recovery)
				}
			}
		})
	}
}

// Development progress saved after a recovery claim carries work the
// recovered approval never judged: the submission of the old credential
// refuses, and nothing publishes.
func TestRecoveryRefusesProgressSavedAfterClaim(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	i := f.issues[0]
	j, r := ready(t, s)
	rec := recordApproval(t, s, j, r, fullBasis(j, []p.EvidenceItem{{Kind: p.EvidenceKindReview}}))
	r.Review = rec
	r.Evidence = "candidate, changed files and check results"
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.Recovery == nil {
		t.Fatalf("recovery not offered: %+v %v", next.Recovery, err)
	}
	progressCommit(t, ctx, pr, i.ID, r.Head, j.Base, j.Digest)
	err = s.Finish(ctx, next.Claim, r)
	if err == nil || !strings.Contains(err.Error(), "saved after the claim") {
		t.Fatalf("old approval delivered over post-claim progress: %v", err)
	}
	if d, err := readDecision(ctx, pr, i.ID); err != nil || f.records != 0 || f.merges != 0 {
		t.Fatalf("published over post-claim progress: %+v %v", d, err)
	}
}

// The recovered approval travels verbatim: a rewritten round number or an
// edited conclusion is not the approval recovery named and refuses.
func TestRecoveryRefusesRewrittenRound(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"round renumbered", "conclusion edited"} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			i := f.issues[0]
			j, r := ready(t, s)
			rec := recordApproval(t, s, j, r, fullBasis(j, []p.EvidenceItem{{Kind: p.EvidenceKindReview}}))
			r.Review = rec
			r.Evidence = "candidate, changed files and check results"
			s.now = func() time.Time { return time.Now().Add(time.Hour) }
			next, err := s.Claim(ctx)
			if err != nil || next.Claim == "" || next.Recovery == nil {
				t.Fatalf("recovery not offered: %+v %v", next.Recovery, err)
			}
			forged := r
			switch name {
			case "round renumbered":
				forged.Review.Round = 2
			case "conclusion edited":
				forged.Review.Message = "a rewritten conclusion"
			}
			err = s.Finish(ctx, next.Claim, forged)
			refusal := "not the recorded approval"
			if name == "round renumbered" {
				// A renumbered round is no longer the round the claim
				// snapshot recorded, so the round ledger refuses it first.
				refusal = "was never recorded under this claim"
			}
			if err == nil || !strings.Contains(err.Error(), refusal) {
				t.Fatalf("rewritten round delivered: %v", err)
			}
			if d, err := readDecision(ctx, pr, i.ID); err != nil || f.records != 0 || f.merges != 0 {
				t.Fatalf("published a rewritten round: %+v %v", d, err)
			}
		})
	}
}

// A recovery run that cannot produce its mandatory evidence yet returns
// failed with an explicit retry hint: the approval stays valid, the wait
// backoff is persisted on its RetryAt, and the due claim re-offers the
// recovery with the missing list recomputed from the archive — only the
// evidence still missing remains, nothing re-archived.
func TestRecoveryFailedRetryAtShrinksMissing(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	i := f.issues[0]
	orig1, orig2 := digest64(t, "original-1"), digest64(t, "original-2")
	j, r := ready(t, s)
	recordApproval(t, s, j, r, fullBasis(j, []p.EvidenceItem{
		{Kind: p.EvidenceKindReview},
		{Kind: p.OriginalKind, Digest: orig1},
		{Kind: p.OriginalKind, Digest: orig2},
	}))
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.Recovery == nil {
		t.Fatalf("recovery not offered: %+v %v", next.Recovery, err)
	}
	if len(next.Recovery.Missing) != 2 {
		t.Fatalf("wrong missing list: %+v", next.Recovery.Missing)
	}
	retryAt := time.Now().Add(time.Hour + 5*time.Minute)
	err = s.Finish(ctx, next.Claim, p.Result{Status: "failed", Summary: "the named originals are not recovered yet", RetryAt: retryAt})
	if err != nil {
		t.Fatal("failed recovery hint", err)
	}
	d, err := readDecision(ctx, pr, i.ID)
	if err != nil || d.Wait == nil || d.Wait.Kind != "model" || len(d.Rounds) != 1 {
		t.Fatalf("retry hint not armed or approval disturbed: %+v %v", d, err)
	}
	if !d.Wait.Next.Equal(retryAt.Add(retryAtBuffer).UTC()) {
		t.Fatalf("wait not scheduled on the runner's RetryAt: %s", d.Wait.Next)
	}
	if f.records != 0 || f.merges != 0 {
		t.Fatalf("published over missing evidence: %d %d", f.records, f.merges)
	}
	// One of the two originals is recovered before the retry comes due.
	originalFixture(t, s, "original-1", i.ID, orig1, []byte("original one"))
	s.now = func() time.Time { return retryAt.Add(retryAtBuffer).Add(time.Minute) }
	next2, err := s.Claim(ctx)
	if err != nil || next2.Claim == "" || next2.Recovery == nil {
		t.Fatalf("recovery not re-offered: %+v %v", next2.Recovery, err)
	}
	if len(next2.Recovery.Missing) != 1 || next2.Recovery.Missing[0].Digest != orig2 {
		t.Fatalf("missing list not recomputed: %+v", next2.Recovery.Missing)
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir(pr.Name, i.ID), p.OriginalsRoot, orig1)); err != nil {
		t.Fatal("recovered original disturbed", err)
	}
}
