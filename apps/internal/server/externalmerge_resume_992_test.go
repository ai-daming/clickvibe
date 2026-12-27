package server

// #992: the actual resume/claim entry verifies an externally merged prior
// PR against the recorded round before anything holds. Complete verifiable
// evidence closes the issue through the existing post-merge chain; closed-
// only, a different head or branch, a changed requirement, missing
// evidence and partial deliveries all keep the issue open with the
// concrete missing fact; a lost close receipt reconciles by reading and
// never closes twice; the original CI failure stays traceable.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// pauseForCILimit saves the record a CI-fix cap leaves behind: the handoff
// material and review history stay, the delivery and queue records are
// gone, and the issue holds for the human. The hosted PR has already been
// merged externally into the target.
func pauseForCILimit(t *testing.T, ctx context.Context, s *Server, pr p.Project, issueID string, d *decision) {
	t.Helper()
	if d.Handoff == nil {
		d.Handoff = &p.Handoff{}
	}
	d.Handoff.Decision = "approve"
	d.Handoff.Head = seed.head
	d.Handoff.Base = seed.base
	d.Handoff.Digest = digest(p.Issue{ID: issueID, Title: "work", Body: "goal"})
	d.Handoff.Summary = "done"
	d.Handoff.Evidence = "reviewed facts"
	if d.Handoff.Title == "" {
		d.Handoff.Title, d.Handoff.Body = "work", "goal"
	}
	if d.Rounds == nil {
		d.Rounds = []p.Review{{Decision: "approve", Message: "ok", Head: seed.head, Base: seed.base, Digest: d.Handoff.Digest}}
	}
	d.Delivery = nil
	d.Lane = nil
	d.Hold = "paused"
	d.clearResult()
	if err := d.save(ctx, pr, issueID); err != nil {
		t.Fatal(err)
	}
	// The human clicks resume: the actual entry lifts the hold before the
	// next claim pass reads the hosted truth.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: issueID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
}

func externallyMergedPR() p.PR {
	return p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base, Merged: true}
}

// A paused round whose prior PR the platform already merged into the
// target — with the target advancing afterwards — completes on resume:
// the issue closes through the existing post-merge chain, no merge is
// written, and the recorded CI failure and review history stay traceable.
func TestResumeCompletesExternallyMergedDelivery(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	d := decision{Handoff: &p.Handoff{CI: &p.CIDiagnosis{Head: seed.head, Failed: []p.CIFailure{{Job: "ci", Cause: "flaky"}}}}}
	pauseForCILimit(t, ctx, s, pr, "opaque", &d)
	// The external merge landed and the target moved forward afterwards.
	after := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.head, "-m", "forward")
	f.pr = externallyMergedPR()
	f.base = after
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("the verified external delivery must not hand out a job: %+v %v", job, err)
	}
	if f.merges != 0 || f.closes != 1 {
		t.Fatalf("the delivery completes by reading, never by merging again: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" {
		t.Fatalf("the issue must close: %+v", d)
	}
	if !strings.Contains(d.Detail, "External merge (verified on resume)") || !strings.Contains(d.Detail, "done") {
		t.Fatalf("the user sees the delivered result: %+v", d)
	}
	if d.Delivery == nil || d.Delivery.PR.ID != "pr" || d.Delivery.PR.Head != seed.head || !d.Delivery.PR.Merged {
		t.Fatalf("the delivery record binds the exact external PR: %+v", d.Delivery)
	}
	if d.Handoff == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != seed.head || len(d.Handoff.CI.Failed) != 1 {
		t.Fatalf("the original CI failure stays traceable: %+v", d.Handoff)
	}
	if len(d.Rounds) != 1 || d.Rounds[0].Decision != "approve" {
		t.Fatalf("the review history stays as recorded: %+v", d.Rounds)
	}
	got, err := f.Get(ctx, "opaque")
	if err != nil || !got.Closed {
		t.Fatalf("the platform issue is closed: %+v %v", got, err)
	}
}

// A prior PR that was only closed — never merged — keeps the original
// hold and never closes the issue.
func TestResumeExternalMergeClosedOnlyStaysNeedsInput(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{})
	f.pr = p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base, Closed: true}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job while the PR is only closed: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a closed-only PR never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "Prior PR is closed") {
		t.Fatalf("the closed-only PR parks for the human: %+v", d)
	}
}

// A prior PR merged with a different commit does not confirm the reviewed
// candidate; the user sees the concrete difference.
func TestResumeExternalMergeOtherHeadRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{})
	other := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "other")
	f.pr = p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: other, Base: seed.base, Merged: true}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on a head mismatch: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a different head never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "different commit") {
		t.Fatalf("the mismatch names the commits: %+v", d)
	}
}

// A requirement edited after the recorded review is not settled by the
// external merge.
func TestResumeExternalMergeRequirementChangedRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{})
	f.pr = externallyMergedPR()
	for i := range f.issues {
		if f.issues[i].ID == "opaque" {
			f.issues[i].Body = "changed goal"
		}
	}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on a changed requirement: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a changed requirement never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "requirement changed") {
		t.Fatalf("the changed requirement is named: %+v", d)
	}
}

// A legacy paused record without verifiable evidence is never completed by
// assumption: it parks exactly as before.
func TestResumeExternalMergeWithoutEvidenceStaysOpen(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	d := decision{}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	f.pr = externallyMergedPR()
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job without verifiable evidence: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("assumed evidence never closes the issue: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "no verifiable reviewed delivery evidence") {
		t.Fatalf("the missing evidence is named: %+v", d)
	}
}

// A merge whose record does not sit in the target branch's history — a
// shared base SHA on another branch — cannot confirm delivery.
func TestResumeExternalMergeOutsideTargetRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{})
	orphan := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-m", "elsewhere")
	f.pr = p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: seed.head, Base: orphan, Merged: true}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on a foreign base: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a foreign base never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "outside the project target branch") {
		t.Fatalf("the foreign target is named: %+v", d)
	}
}

// A close issued by the verified resume whose confirmation read was lost
// waits out the persisted backoff, then reconciles by reading — never a
// second close — and completes the delivery.
func TestResumeExternalMergeCloseReceiptLostReconciles(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	h := &closeThenLostRead{fixture: f}
	s.hosts[pr.Name] = h
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{})
	f.pr = externallyMergedPR()
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 1 {
		t.Fatalf("exactly one close was issued: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "" || d.Delivery == nil || d.Delivery.Pending != "close" || d.Wait == nil || d.Wait.Kind != "close" {
		t.Fatalf("the lost close receipt keeps the pending record: hold=%q detail=%q delivery=%+v wait=%+v", d.Hold, d.Detail, d.Delivery, d.Wait)
	}
	// The due pass reconciles by reading and never closes again.
	advanceClock(t, s, waitBackoff(1, "close")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 1 {
		t.Fatalf("the delivery never closes twice: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the delivery completed from the read-back: %+v", d)
	}
}

// A partial delivery keeps its remaining work: the existing rule is
// untouched, the external merge verification never runs over it.
func TestResumeExternalMergeKeepsPartialDelivery(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	d := decision{Partial: "剩余工作"}
	pauseForCILimit(t, ctx, s, pr, "opaque", &d)
	f.pr = externallyMergedPR()
	job, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = job
	if f.closes != 0 {
		t.Fatalf("a partial delivery is never closed by an external merge: %+v", f)
	}
	if d, _ := readDecision(ctx, pr, "opaque"); !strings.Contains(d.Detail, "剩余工作") || d.Partial != "剩余工作" {
		// A fresh round may dispatch over the partial rule; the external
		// close path itself must never have run.
		if d.Hold == "closed" {
			t.Fatalf("the external close must not settle a partial delivery: %+v", d)
		}
	}
}

// lookupLostOnce fails exactly one PR lookup transiently: the verification
// read is lost, the pass never decides — no close is issued, the claim
// arms its transient wait, and the due pass completes by reading.
type lookupLostOnce struct {
	*fixture
	lost bool
}

func (l *lookupLostOnce) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	if !l.lost {
		l.lost = true
		return p.PR{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return l.fixture.Lookup(ctx, id, branch)
}

func TestResumeExternalMergeTransientLookupWaitsNotCloses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	h := &lookupLostOnce{fixture: f}
	s.hosts[pr.Name] = h
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{})
	f.pr = externallyMergedPR()
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 0 {
		t.Fatalf("a lost verification read never issues the close: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Hold == "closed" {
		t.Fatalf("the lost read waits out the backoff instead of deciding: hold=%q wait=%+v", d.Hold, d.Wait)
	}
	// The due pass verifies and completes.
	advanceClock(t, s, waitBackoff(1, "claim")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 1 {
		t.Fatalf("the due pass completes the verified delivery: %+v", f)
	}
	if d = readDecisionOr(t, ctx, pr, "opaque"); d.Hold != "closed" {
		t.Fatalf("the delivery completed on the due pass: %+v", d)
	}
}
