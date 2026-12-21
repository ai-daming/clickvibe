package server

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// After the team's independent review approves a candidate, the task branch
// must still hold that exact commit when Finish publishes. The ancestry and
// version checks above do not read the branch ref, so a branch force-moved
// between review and Finish must stop the publish: no PR, no recorded
// review, no delivery record. The ref check inside land stays — it guards
// the later merge, a different external write.
func TestFinishRefusesMovedTaskBranchBeforePublish(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true) // manual approval: a delivered round parks on the approval hold
	j, r := ready(t, s)
	// The task branch is replaced after the review approved the candidate.
	other := gitTest(t, j.Project.Path, "commit-tree", gitTest(t, j.Project.Path, "rev-parse", "HEAD^{tree}"), "-p", j.Base, "-m", "replaced")
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, other)
	if err := s.Finish(t.Context(), j.Claim, r); err == nil ||
		!strings.Contains(err.Error(), "candidate branch changed") {
		t.Fatalf("a moved task branch must refuse the delivery: %v", err)
	}
	if f.pr.ID != "" || f.records != 0 || f.merges != 0 {
		t.Fatalf("nothing may publish or record a review: %+v", f)
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Delivery != nil {
		t.Fatalf("no delivery may be recorded: %+v %v", d, err)
	}
}

// A corrected body must never adopt a plan by silent rebinding. Resubmitting
// the recorded text against the moved body is refused — the Lead records a
// fresh plan for the current version through the spec entry instead. A
// result that names only a new digest, without carrying the body, is an
// older client and stays compatible only with the claimed, unchanged
// version. A valid latest record plus an old candidate is already refused
// by the version pairing, and the record keeps its binding.
func TestFinishNeverRebindsSpecAcrossVersions(t *testing.T) {
	t.Parallel()
	t.Run("a moved body requires a newly recorded plan", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return time.Now().Add(time.Hour) }
		f.issues[0].Body = "revised acceptance"
		next, r := ready(t, s)
		r.Spec = "plan v1" // the superseded plan travels with the new round
		if err := s.Finish(ctx, next.Claim, r); err == nil ||
			!strings.Contains(err.Error(), "must not be silently rebound") {
			t.Fatalf("the old plan must not be rebound to the moved body: %v", err)
		}
		if f.merges != 0 || f.pr.ID != "" {
			t.Fatalf("nothing may publish: %+v", f)
		}
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		if d.Spec != "plan v1" || d.SpecDigest != j.Digest || d.Delivery != nil {
			t.Fatalf("the record must keep its original binding: %+v", d)
		}
		oldDigest := j.Digest
		// The moved body refuses the old binding: the taking-over Lead can only
		// record a plan against the version it actually sees.
		if err := s.recordSpec(ctx, next.Claim, oldDigest, "late plan"); err == nil ||
			!strings.Contains(err.Error(), "different version") {
			t.Fatalf("the stale digest must not bind after the edit: %v", err)
		}
		if next.Spec != "plan v1" {
			t.Fatalf("the superseded plan must still be handed over as context: %+v", next)
		}
		if next.SpecDigest != oldDigest || next.Digest == oldDigest {
			t.Fatalf("the plan must be detectably stale: %+v", next)
		}
		if err := s.recordSpec(ctx, next.Claim, next.Digest, "plan v2"); err != nil {
			t.Fatal(err)
		}
		r.Spec = "plan v2"
		if err := s.Finish(ctx, next.Claim, r); err != nil || f.merges != 1 {
			t.Fatalf("a plan recorded for the current version must deliver: %v", err)
		}
		d, _ = readDecision(ctx, pr, j.Issue.ID)
		if d.Spec != "plan v2" || d.SpecDigest != next.Digest {
			t.Fatalf("the fresh record must stay binding: %+v", d)
		}
	})
	t.Run("digest only without body after a change", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		// A correction lands mid-run and the round adopted it, but the
		// older client reports only the digest — no carried body.
		f.issues[0].Body = "revised acceptance"
		r.Review.Digest = p.Digest(f.issues[0])
		if err := s.Finish(ctx, j.Claim, r); err == nil ||
			!strings.Contains(err.Error(), "by digest only") {
			t.Fatalf("an unverified digest-only pairing must be refused: %v", err)
		}
		if f.merges != 0 || f.pr.ID != "" {
			t.Fatalf("nothing may publish: %+v", f)
		}
	})
	t.Run("latest record, old candidate", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return time.Now().Add(time.Hour) }
		f.issues[0].Body = "revised acceptance"
		next, err := s.Claim(ctx) // the new Lead takes over; no new candidate yet
		if err != nil || next.Claim == "" {
			t.Fatal(err, next)
		}
		if err := s.Finish(ctx, next.Claim, r); err != nil || f.merges != 0 || f.pr.ID != "" {
			t.Fatalf("an old candidate must not publish: %v %+v", err, f)
		}
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		if d.Delivery != nil || d.Handoff == nil || d.Handoff.Digest != j.Digest {
			t.Fatalf("the round must be returned with its facts: %+v", d)
		}
		if d.Spec != "plan v1" || d.SpecDigest != j.Digest {
			t.Fatalf("the latest record must stay bound: %+v", d)
		}
	})
}

// A correction adopted mid-run must reach the outside world: the PR, the
// review record and the completion announcement describe the platform's
// current version, never the copy the claim carried.
func TestDeliveryAnnouncesCurrentVersionOutward(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true) // manual: the delivered round parks on the approval hold
	ctx := t.Context()
	j, r := ready(t, s)
	f.issues[0].Title = "revised title"
	f.issues[0].Body = "revised acceptance"
	adopted := f.issues[0]
	r.IssueTitle, r.IssueBody = adopted.Title, adopted.Body
	r.Review.Digest = p.Digest(adopted)
	ch := make(chan p.Item, 4)
	s.OnIssueMessage(func(i p.Item, _ p.Comment) {
		if i.Project == pr.Name && i.Issue.ID == j.Issue.ID {
			ch <- i
		}
	})
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.publishedIssue.Title != "revised title" || f.publishedIssue.Body != "revised acceptance" {
		t.Fatalf("the PR must be created from the current version: %+v", f.publishedIssue)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Delivery == nil || d.Delivery.IssueBody != "revised acceptance" {
		t.Fatalf("the delivery record must snapshot the current version: %+v %v", d, err)
	}
	var last p.Item
	for len(ch) > 0 {
		last = <-ch
	}
	if last.Issue.Title != "revised title" || last.Issue.Body != "revised acceptance" {
		t.Fatalf("the completion announce must carry the current version: %+v", last)
	}
}

// A late human comment that lands right before Finish must neither swallow
// the finished round nor publish over it: a ready round returns to the Lead
// with its candidate, review conclusion, evidence and exact issue version
// kept as context for the next claim, and the unread comment travels with
// them. The kept snapshot never revives the approval: changed requirements
// still need their own fresh review.
func TestFinishKeepsRoundOverLateComment(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "进度如何？顺便补一份日志"}
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.records != 0 || f.closes != 0 {
		t.Fatalf("an unread comment must stop the publish: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	h := d.Handoff
	if h == nil || h.Head != r.Head || h.Base != j.Base || h.Digest != j.Digest ||
		h.Decision != "approve" || h.Message != "ok" || h.Title != "work" || h.Body != "goal" {
		t.Fatalf("the finished round's facts must be preserved: %+v", h)
	}
	second, err := s.Claim(ctx)
	if err != nil || second.Claim == "" {
		t.Fatal(err, second)
	}
	if second.Handoff == nil || second.Handoff.Head != r.Head || !strings.Contains(second.Feedback, a.Text) {
		t.Fatalf("the next lead must receive the kept facts together with the unread comment: %+v %q", second.Handoff, second.Feedback)
	}
}

// A late comment that stops the publish keeps the finished round for the
// next claim — but only verifiable facts: before the round is recorded, the
// Server reads the task branch back. A branch that no longer holds the
// candidate is a conflict, so the result's claimed head must not be
// snapshotted as a kept fact and nothing publishes.
func TestFinishLateCommentReadsBackTaskBranch(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "进度如何？"}); err != nil {
		t.Fatal(err)
	}
	// The task branch is replaced after the review, before the delivery gate.
	other := gitTest(t, j.Project.Path, "commit-tree", gitTest(t, j.Project.Path, "rev-parse", "HEAD^{tree}"), "-p", j.Base, "-m", "replaced")
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, other)
	if err := s.Finish(ctx, j.Claim, r); err == nil ||
		!strings.Contains(err.Error(), "candidate branch changed") {
		t.Fatalf("a moved task branch must refuse to keep the round: %v", err)
	}
	if f.merges != 0 || f.pr.ID != "" {
		t.Fatalf("nothing may publish over a late comment on a moved branch: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Handoff != nil {
		t.Fatalf("an unverifiable candidate must not be recorded as a kept round: %+v", d.Handoff)
	}
}

func TestFinishKeepsRoundOverLateCommentBasis(t *testing.T) {
	t.Parallel()
	t.Run("a new requirement cannot ride on the kept approval", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "progress?"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		// The requirements change while the round sits with the Lead.
		f.issues[0].Body = "revised acceptance"
		s.now = func() time.Time { return time.Now().Add(time.Hour) }
		next, err := s.Claim(ctx)
		if err != nil || next.Claim == "" {
			t.Fatal(err, next)
		}
		// Resubmitting the kept round binds its approval to the old version:
		// refused, and the round returns again with its facts intact.
		stale := r
		stale.IssueTitle, stale.IssueBody = j.Issue.Title, j.Issue.Body
		if err := s.Finish(ctx, next.Claim, stale); err != nil || f.merges != 0 {
			t.Fatalf("the kept approval must not deliver over changed requirements: %v %+v", err, f)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil || d.Handoff == nil || d.Handoff.Digest != j.Digest {
			t.Fatalf("the stale round must be returned with its own version: %+v %v", d.Handoff, err)
		}
		third, err := s.Claim(ctx)
		if err != nil || third.Claim == "" {
			t.Fatal(err, third)
		}
		// Only a fresh independent review of the current version delivers.
		fresh := p.Result{Status: "ready", Summary: "done", Head: r.Head,
			IssueTitle: f.issues[0].Title, IssueBody: f.issues[0].Body,
			Review: p.Review{Decision: "approve", Message: "re-reviewed", Head: r.Head, Base: j.Base, Digest: p.Digest(f.issues[0])}}
		if err := s.Finish(ctx, third.Claim, fresh); err != nil || f.merges != 1 {
			t.Fatalf("a fresh approval of the current version delivers: %v %+v", err, f)
		}
	})
	t.Run("a failed round over a late comment still releases", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "progress?"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: "workspace broken"}); err != nil {
			t.Fatal(err)
		}
		if f.merges != 0 {
			t.Fatal(f)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil || d.Handoff != nil {
			t.Fatalf("a failed round has no reviewed facts to keep: %+v %v", d.Handoff, err)
		}
	})
}
