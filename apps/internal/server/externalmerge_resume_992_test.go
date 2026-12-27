package server

// #992: the actual resume/claim entry binds the paused round to its exact
// original PR — through the retained handoff receipt or, for records
// paused before that field existed, the issue's own audited publish
// history and its actual hosted-CI pause transition — reads that exact PR
// back by number, and completes the delivery only over the platform's own
// recorded merge-result commit sitting in the current target history.
// Closed-only PRs, a different head, a foreign target branch or merge
// result, a changed requirement, missing evidence and partial deliveries
// all keep the issue open with the concrete missing fact; a lost
// verification or close receipt reconciles by reading and never closes
// twice — including across a fresh Server restart; the original CI
// failure stays traceable.

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// pauseForCILimit saves the record a CI-fix cap leaves behind: the handoff
// material and review history stay, the delivery and queue records are
// gone, and the issue holds for the human. The hosted PR has already been
// merged externally into the target. receipt is the retained handoff PR
// reference: "" reproduces a record paused before that field existed.
func pauseForCILimit(t *testing.T, ctx context.Context, s *Server, pr p.Project, issueID string, d *decision, receipt string) {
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
	d.Handoff.PR = receipt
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

// externallyMergedPR builds the platform's record of the externally
// merged PR: merge is the merge-result commit the platform itself
// recorded, sitting in the target tip's history.
func externallyMergedPR(merge string) p.PR {
	return p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base,
		MergeCommit: merge, BaseBranch: "main", Merged: true}
}

// The target tip after the external merge advanced it: a commit distinct
// from the reviewed head, holding it in its history.
func advancedTip(t *testing.T, pr p.Project) string {
	t.Helper()
	return gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.head, "-m", "forward")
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
	pauseForCILimit(t, ctx, s, pr, "opaque", &d, "pr")
	// The external merge landed and the target moved forward afterwards.
	after := advancedTip(t, pr)
	f.base = after
	f.pr = externallyMergedPR(after)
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
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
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

// exactPRHost splits the branch lookup from the exact-number read: the
// branch lookup can report a merged PR while the bound original PR reads
// back as something else entirely — the conflict the verification must
// surface instead of trusting the branch.
type exactPRHost struct {
	*fixture
	lookup p.PR
	read   p.PR
}

func (h *exactPRHost) Lookup(context.Context, string, string) (p.PR, error) {
	return h.lookup, nil
}

func (h *exactPRHost) ReadPR(_ context.Context, _ string, id string) (p.PR, error) {
	if h.read.ID != "" && h.read.ID == id {
		return h.read, nil
	}
	return p.PR{}, nil
}

// The branch lookup's merged verdict never hides a replaced PR: when the
// bound original PR still reads back open, the issue parks with the
// concrete conflict instead of trusting the branch's merged record.
func TestResumeExternalMergeReplacementPRRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	after := advancedTip(t, pr)
	f.base = after
	s.hosts[pr.Name] = &exactPRHost{fixture: f,
		lookup: externallyMergedPR(after),
		read:   p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base}}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on a replaced PR: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a replacement PR never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "still open") {
		t.Fatalf("the replacement conflict is named: %+v", d)
	}
}

// The bound PR no longer reads back as this issue's PR: it parks with the
// concrete fact instead of assuming a delivery.
func TestResumeExternalMergeUnreadablePRRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	after := advancedTip(t, pr)
	f.base = after
	s.hosts[pr.Name] = &exactPRHost{fixture: f, lookup: externallyMergedPR(after)}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on an unreadable PR: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("an unreadable PR never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "no longer reads back") {
		t.Fatalf("the unreadable reference is named: %+v", d)
	}
}

// A prior PR merged with a different commit does not confirm the reviewed
// candidate; the user sees the concrete difference.
func TestResumeExternalMergeOtherHeadRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	other := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "other")
	after := advancedTip(t, pr)
	f.base = after
	f.pr = p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: other, Base: seed.base,
		MergeCommit: after, BaseBranch: "main", Merged: true}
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
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	after := advancedTip(t, pr)
	f.base = after
	f.pr = externallyMergedPR(after)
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
	f.pr = externallyMergedPR(advancedTip(t, pr))
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job without verifiable evidence: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("assumed evidence never closes the issue: %+v", f)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Hold != "needs_input" || !strings.Contains(d.Detail, "no verifiable reviewed delivery evidence") {
		t.Fatalf("the missing evidence is named: %+v", d)
	}
}

// The platform-recorded target branch must be the project's target: a PR
// merged into another branch never confirms delivery, whatever its base
// SHA says.
func TestResumeExternalMergeWrongTargetBranchRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	after := advancedTip(t, pr)
	f.base = after
	x := externallyMergedPR(after)
	x.BaseBranch = "release"
	f.pr = x
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on a foreign target branch: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a foreign target branch never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "not the project target") {
		t.Fatalf("the foreign branch is named: %+v", d)
	}
}

// A merged PR whose platform record carries no merge-result commit fails
// closed: where the merge landed cannot be verified.
func TestResumeExternalMergeMissingMergeResultRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	f.base = advancedTip(t, pr)
	f.pr = externallyMergedPR("")
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job without a recorded merge result: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a missing merge result never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "no merge-result commit") {
		t.Fatalf("the missing merge result is named: %+v", d)
	}
}

// A merge-result commit outside the current target history — an orphan
// commit standing in for a merge on another branch — cannot confirm
// delivery.
func TestResumeExternalMergeOutsideTargetRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	orphan := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-m", "elsewhere")
	f.base = advancedTip(t, pr)
	f.pr = externallyMergedPR(orphan)
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on a foreign merge result: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a foreign merge result never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "outside the project target") {
		t.Fatalf("the foreign merge result is named: %+v", d)
	}
}

// resumeAudit writes one trusted delivery-audit event into the server's
// own archive, with increasing times so the history orders chronologically.
type resumeAudit struct {
	s    *Server
	pr   p.Project
	id   string
	n    int
	base time.Time
}

func (a *resumeAudit) add(to, candidate, outcome, effect string) {
	a.n++
	e := p.Event{
		ID:        "resume992-" + strconv.Itoa(a.n),
		Project:   a.pr.Name,
		Issue:     a.id,
		Time:      a.base.Add(time.Duration(a.n) * time.Minute).UTC().Format(time.RFC3339Nano),
		Agent:     "server",
		Role:      "server",
		Kind:      deliveryKind,
		To:        to,
		Candidate: candidate,
		Text:      effect,
		Audit:     &p.Audit{Source: "server", Outcome: outcome, Effect: effect},
	}
	if res := a.s.PreserveAudit(context.Background(), e); res.Outcome != p.AuditArchived {
		a.n = -1 << 30 // make the failure loud without a t.Fatal from a helper
	}
}

// A record paused before the handoff carried a PR reference binds through
// the issue's own audited publish history — the confirmed publish of the
// reviewed candidate, the hosted-CI failure of that same candidate and the
// pause after it — and completes exactly like the retained-receipt path.
func TestResumeLegacyPauseBindsThroughAuditedPublishHistory(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	a := &resumeAudit{s: s, pr: pr, id: "opaque", base: time.Now().Add(-time.Hour)}
	// The audited round: publish confirmed for the reviewed candidate,
	// then the hosted-CI failure of that candidate, then the pause.
	a.add("publish/"+attemptConfirmed, seed.head, attemptConfirmed, publishConfirmedMark+"77（head "+seed.head+"）")
	a.add("checks/"+attemptFailed, seed.head, attemptFailed, "托管 CI 失败：ci flaky")
	a.add("checks/"+attemptPaused, "", attemptPaused, "托管 CI 连续修复已达上限")
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "")
	after := advancedTip(t, pr)
	f.base = after
	f.pr = p.PR{ID: "77", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base,
		MergeCommit: after, BaseBranch: "main", Merged: true}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("the bound historical PR completes the delivery: %+v %v", job, err)
	}
	if f.merges != 0 || f.closes != 1 {
		t.Fatalf("exactly one close, zero merges: %+v", f)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Hold != "closed" {
		t.Fatalf("the legacy record completed: %+v", d)
	}
}

// Without the actual CI pause transition — no hosted-CI failure of the
// reviewed candidate recorded after its publish — the historical binding
// refuses and the issue parks with the concrete missing fact.
func TestResumeLegacyPauseWithoutCITransitionRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	a := &resumeAudit{s: s, pr: pr, id: "opaque", base: time.Now().Add(-time.Hour)}
	a.add("publish/"+attemptConfirmed, seed.head, attemptConfirmed, publishConfirmedMark+"77（head "+seed.head+"）")
	// No checks/failed, no pause: the transition cannot be verified.
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "")
	after := advancedTip(t, pr)
	f.base = after
	f.pr = p.PR{ID: "77", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base,
		MergeCommit: after, BaseBranch: "main", Merged: true}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job without the CI pause transition: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("an unverified transition never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "no hosted-CI failure") {
		t.Fatalf("the missing transition is named: %+v", d)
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
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	after := advancedTip(t, pr)
	f.base = after
	f.pr = externallyMergedPR(after)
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

// A fresh Server on the same durable state — after the close was already
// committed but its receipt and read were lost — finds the pending-close
// record, reconciles by reading, closes nothing again and delivers the
// issue exactly once.
func TestResumeExternalMergeFreshServerCompletesPendingClose(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	h := &closeThenLostRead{fixture: f}
	s.hosts[pr.Name] = h
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	after := advancedTip(t, pr)
	f.base = after
	f.pr = externallyMergedPR(after)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 1 {
		t.Fatalf("exactly one close was issued: %+v", f)
	}
	// A fresh Server over the same root and the same durable records.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	advanceClock(t, s2, waitBackoff(1, "close")+time.Minute)
	if job, err := s2.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 1 || f.merges != 0 {
		t.Fatalf("the restarted server reads the closure back instead of closing again: closes=%d merges=%d", f.closes, f.merges)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the fresh server completed the delivery from the read-back: %+v", d)
	}
}

// A partial delivery keeps its remaining work: the existing rule is
// untouched, the external merge verification never runs over it.
func TestResumeExternalMergeKeepsPartialDelivery(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	d := decision{Partial: "剩余工作"}
	pauseForCILimit(t, ctx, s, pr, "opaque", &d, "pr")
	after := advancedTip(t, pr)
	f.base = after
	f.pr = externallyMergedPR(after)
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

// readPRLostOnce fails exactly one exact-PR read transiently: the
// verification read is lost, the pass never decides — no close is issued,
// the claim arms its transient wait, and the due pass completes by
// reading.
type readPRLostOnce struct {
	*fixture
	lost bool
}

func (l *readPRLostOnce) ReadPR(ctx context.Context, issueID, id string) (p.PR, error) {
	if !l.lost {
		l.lost = true
		return p.PR{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return l.fixture.ReadPR(ctx, issueID, id)
}

func TestResumeExternalMergeTransientReadWaitsNotCloses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	h := &readPRLostOnce{fixture: f}
	s.hosts[pr.Name] = h
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	after := advancedTip(t, pr)
	f.base = after
	f.pr = externallyMergedPR(after)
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
