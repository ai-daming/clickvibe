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

// pauseForCILimit saves the record a CI-fix cap leaves behind: the
// handoff material and review history stay — including the hosted-CI
// diagnosis the cap retained — the delivery and queue records are gone,
// and the issue holds for the human. The hosted PR has already been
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
	if d.Handoff.CI == nil {
		// The cap pause retains the structured diagnosis of the candidate
		// the hosted CI judged — the shape returnCIFailed leaves behind.
		d.Handoff.CI = &p.CIDiagnosis{Head: seed.head, Failed: []p.CIFailure{{Job: "ci", Cause: "flaky"}}}
	}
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

// squashAdvanced builds what a squash merge leaves behind: the merge
// result is a fresh commit carrying the reviewed candidate's tree onto
// the target base — a distinct commit, never a descendant of the
// reviewed head — and a later commit advances the target afterwards. It
// returns the platform's merge result and the advanced target tip.
func squashAdvanced(t *testing.T, pr p.Project, head string) (merge, tip string) {
	t.Helper()
	tree := gitTest(t, pr.Path, "rev-parse", head+"^{tree}")
	merge = gitTest(t, pr.Path, "commit-tree", tree, "-p", seed.base, "-m", "squash")
	tip = gitTest(t, pr.Path, "commit-tree", tree, "-p", merge, "-m", "forward")
	if merge == head || tip == merge {
		t.Fatalf("the squash result and the target tip must be distinct commits: %s %s %s", head, merge, tip)
	}
	return merge, tip
}

// A paused round whose prior PR the platform already merged into the
// target — squash-merged so the reviewed head is not even an ancestor,
// with the target advancing afterwards — completes on resume: the issue
// closes through the existing post-merge chain, no merge is written, and
// the recorded CI failure and review history stay traceable.
func TestResumeCompletesExternallyMergedDelivery(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	d := decision{}
	pauseForCILimit(t, ctx, s, pr, "opaque", &d, "pr")
	// The external squash merge landed and the target moved forward after
	// it: the merge result sits in the target history, the reviewed head
	// itself never does.
	merge, tip := squashAdvanced(t, pr, seed.head)
	if ok, err := isAncestorSHA(ctx, pr, merge, tip); err != nil || !ok {
		t.Fatalf("the squash result must sit in the advanced target history: %v %v", ok, err)
	}
	if ok, err := isAncestorSHA(ctx, pr, seed.head, tip); err != nil || ok {
		t.Fatalf("a squash merge leaves the reviewed head outside the target history: %v %v", ok, err)
	}
	f.base = tip
	f.pr = externallyMergedPR(merge)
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
	// The audit records the external merge as its own fact beside the
	// existing post-merge confirmation, invents no pause, and — in this
	// hand-shaped record with no audit history — keeps the CI diagnosis in
	// the handoff alone. The production-flow test below asserts the full
	// audited CI history.
	es, err := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name, Issue: "opaque", Kind: deliveryKind})
	if err != nil {
		t.Fatal(err)
	}
	resumed, confirmed, paused, failed := 0, 0, 0, 0
	for _, e := range es {
		switch {
		case e.To == "merge/"+attemptConfirmed && strings.Contains(e.Text, "恢复核对"):
			resumed++
		case e.To == "merge/"+attemptConfirmed:
			confirmed++
		case e.To == "checks/"+attemptPaused:
			paused++
		case e.To == "checks/"+attemptFailed:
			failed++
		}
	}
	if resumed != 1 || confirmed != 1 || paused != 0 || failed != 0 {
		t.Fatalf("the audit records the verified resume and the post-merge confirmation, inventing no pause or pass: resumed=%d confirmed=%d paused=%d failed=%d", resumed, confirmed, paused, failed)
	}
	got, err := f.Get(ctx, "opaque")
	if err != nil || !got.Closed {
		t.Fatalf("the platform issue is closed: %+v %v", got, err)
	}
}

// A known bound reference that reads back as nothing — with the generic
// branch lookup reporting either nothing or an open PR — is missing
// evidence, never a dispatch: an ordinary claim here could silently run
// over a possibly already delivered issue.
func TestResumeBoundReferenceAbsentSurfacesMissingEvidence(t *testing.T) {
	t.Parallel()
	for name, lookup := range map[string]p.PR{
		"empty lookup": {},
		"open lookup":  {ID: "r2", Branch: "clickvibe/opaque", Head: "someone-else", Base: seed.base},
	} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
			h := &exactPRHost{fixture: f, lookup: lookup} // the bound reference reads absent
			s.hosts[pr.Name] = h
			job, err := s.Claim(ctx)
			if err != nil || job.Claim != "" {
				t.Fatalf("no job over a missing bound reference: %+v %v", job, err)
			}
			if f.closes != 0 {
				t.Fatalf("missing evidence never closes the issue: %+v", f)
			}
			d := readDecisionOr(t, ctx, pr, "opaque")
			if d.Hold != "needs_input" || !strings.Contains(d.Detail, "no longer reads back") {
				t.Fatalf("the missing evidence is surfaced instead of dispatching: %+v", d)
			}
		})
	}
}

// mismatchPRHost deliberately answers the exact-number read with another
// PR's merged record — the identity failure a lenient reader can produce.
type mismatchPRHost struct {
	*fixture
}

func (h *mismatchPRHost) ReadPR(_ context.Context, _ string, _ string) (p.PR, error) {
	return p.PR{ID: "other-pr", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base,
		MergeCommit: h.base, BaseBranch: "main", Merged: true}, nil
}

// The merged facts are used only when the read-back carries the exact
// bound reference: a host that answers with a different PR's record
// parks the issue with the identity conflict instead of closing.
func TestResumeExactReadbackMismatchRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	f.base = advancedTip(t, pr)
	s.hosts[pr.Name] = &mismatchPRHost{fixture: f}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on a mismatching read-back: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("a mismatched read-back never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "different pull request") || !strings.Contains(d.Detail, "other-pr") {
		t.Fatalf("the identity conflict is named: %+v", d)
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
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "closed without a merge") {
		t.Fatalf("the platform's closed-without-merge fact is stated: %+v", d)
	}
}

// exactPRHost splits the branch lookup from the exact-number read: the
// branch lookup can report a merged PR while the bound original PR reads
// back as something else entirely — the conflict the verification must
// surface instead of trusting the branch. The counters record which read
// drove the decision.
type exactPRHost struct {
	*fixture
	lookup  p.PR
	read    p.PR
	lookups int
	reads   int
}

func (h *exactPRHost) Lookup(context.Context, string, string) (p.PR, error) {
	h.lookups++
	return h.lookup, nil
}

func (h *exactPRHost) ReadPR(_ context.Context, _ string, id string) (p.PR, error) {
	h.reads++
	if h.read.ID != "" && h.read.ID == id {
		return h.read, nil
	}
	return p.PR{}, nil
}

// The exact reported case: a retargeted bound PR reads as absent from
// the generic branch lookup (the hosted lookup filters by the project
// target branch), and the platform's own record shows it merged into a
// foreign branch. The wrong-target hold surfaces with the concrete
// branch difference — the issue never closes, never dispatches.
func TestResumeRetargetedPRWrongTargetWithoutLookupMatch(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	merge, tip := squashAdvanced(t, pr, seed.head)
	f.base = tip
	h := &exactPRHost{fixture: f,
		lookup: p.PR{}, // the lookup's base-branch filter hides the retargeted PR
		read: p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base,
			MergeCommit: merge, BaseBranch: "release", Merged: true}} // retargeted away from the project target
	s.hosts[pr.Name] = h
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job while the exact read drives the decision: %+v %v", job, err)
	}
	if h.lookups != 0 {
		t.Fatalf("the bound exact read must decide before any generic lookup: lookups=%d", h.lookups)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a wrong-target merge never closes the issue: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "not the project target") || !strings.Contains(d.Detail, "release") {
		t.Fatalf("the wrong-target difference is named: %+v", d)
	}
}

// An open replacement PR on the branch can stand first in the generic
// lookup's answer and hide the merged original: the ordinary claim would
// run a fresh Team over an already-delivered issue. The bound exact read
// sees the merged original and completes the delivery.
func TestResumeOpenReplacementHidesMergedOriginal(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	merge, tip := squashAdvanced(t, pr, seed.head)
	f.base = tip
	h := &exactPRHost{fixture: f,
		lookup: p.PR{ID: "r2", Branch: "clickvibe/opaque", Head: "someone-else", Base: seed.base}, // the open replacement, first in the lookup
		read:   p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base, MergeCommit: merge, BaseBranch: "main", Merged: true}}
	s.hosts[pr.Name] = h
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("the merged original behind an open replacement must complete, not dispatch: %+v %v", job, err)
	}
	if f.merges != 0 || f.closes != 1 {
		t.Fatalf("exactly one close, zero merges: %+v", f)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); d.Hold != "closed" {
		t.Fatalf("the merged original closed the issue: %+v", d)
	}
}

// A bound PR that still stands open — nothing delivered externally —
// keeps the ordinary claim: the resumed round dispatches exactly as it
// would have before the verification existed.
func TestResumeOpenBoundPRClaimsOrdinarily(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	pauseForCILimit(t, ctx, s, pr, "opaque", &decision{}, "pr")
	open := p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base}
	h := &exactPRHost{fixture: f, lookup: open, read: open}
	s.hosts[pr.Name] = h
	job, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if job.Claim == "" {
		t.Fatalf("an open bound PR must keep the ordinary claim: %+v", job)
	}
	if f.closes != 0 {
		t.Fatalf("an open PR never closes the issue: %+v", f)
	}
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

// A production-shaped legacy record — the actual hosted-CI verdict chain
// run to its repair cap: the real publish confirmations, the real
// failure audits, the retained diagnosis, and no pause event at all —
// binds through that history alone once only the new handoff receipt is
// removed, and completes the externally merged delivery exactly like the
// retained-receipt path.
func TestResumeLegacyPauseBindsThroughProductionCIHistory(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	dg := &diagnosing{gated: &gated{fixture: f, state: "failed"}, diag: ciDiagFor(seed.head)}
	s.hosts[pr.Name] = dg
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	branch := ""
	var last p.Result
	for n := 2; n <= 3; n++ {
		jj, rr := fixRound(t, s, n)
		if n == 3 {
			dg.diag = ciDiagFor(rr.Head)
			branch = jj.Branch
			last = rr
		}
		if err := s.Finish(ctx, jj.Claim, rr); err != nil {
			t.Fatal(err)
		}
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" || d.Handoff == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != last.Head {
		t.Fatalf("the repair cap pauses with the retained diagnosis: %+v", d)
	}
	// The production shape: the audited publish and failure records of the
	// final candidate exist, and the cap wrote no pause event at all.
	es, err := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name, Issue: "opaque", Kind: deliveryKind})
	if err != nil {
		t.Fatal(err)
	}
	published, failed, paused := 0, 0, 0
	for _, e := range es {
		switch {
		case e.To == "publish/"+attemptConfirmed && e.Candidate == last.Head:
			published++
		case e.To == "checks/"+attemptFailed && e.Candidate == last.Head:
			failed++
		case e.To == "checks/"+attemptPaused:
			paused++
		}
	}
	if published != 1 || failed < 1 || paused != 0 {
		t.Fatalf("the production history has the publish and failure of the candidate and no pause audit: published=%d failed=%d paused=%d", published, failed, paused)
	}
	// Simulate a record paused before the receipt existed: remove only the
	// new handoff PR reference.
	d.Handoff.PR = ""
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	// The external squash merge of the exact reviewed candidate landed and
	// the target advanced afterwards.
	merge, tip := squashAdvanced(t, pr, last.Head)
	f.base = tip
	f.pr = p.PR{ID: "pr", Branch: branch, Head: last.Head, Base: seed.base,
		MergeCommit: merge, BaseBranch: "main", Merged: true}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("the bound historical PR completes the delivery: %+v %v", job, err)
	}
	if f.merges != 0 || f.closes != 1 {
		t.Fatalf("exactly one close, zero merges: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Delivery == nil || d.Delivery.PR.ID != "pr" || d.Delivery.PR.Head != last.Head {
		t.Fatalf("the legacy record completed over the exact bound PR: %+v", d)
	}
	if d.Handoff == nil || d.Handoff.CI == nil || d.Handoff.CI.Head != last.Head || len(d.Handoff.CI.Failed) != 1 {
		t.Fatalf("the original CI diagnosis stays traceable: %+v", d.Handoff)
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

// A retained CI diagnosis that names a different candidate than the
// reviewed one is an ambiguity the binding never resolves by guessing:
// the issue parks with the concrete conflict.
func TestResumeLegacyPauseAmbiguousDiagnosisRefuses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	a := &resumeAudit{s: s, pr: pr, id: "opaque", base: time.Now().Add(-time.Hour)}
	a.add("publish/"+attemptConfirmed, seed.head, attemptConfirmed, publishConfirmedMark+"77（head "+seed.head+"）")
	a.add("checks/"+attemptFailed, seed.head, attemptFailed, "托管 CI 失败：ci flaky")
	d := decision{Handoff: &p.Handoff{CI: &p.CIDiagnosis{Head: "another-candidate", Failed: []p.CIFailure{{Job: "ci"}}}}}
	pauseForCILimit(t, ctx, s, pr, "opaque", &d, "")
	merge, tip := squashAdvanced(t, pr, seed.head)
	f.base = tip
	f.pr = p.PR{ID: "77", Branch: "clickvibe/opaque", Head: seed.head, Base: seed.base,
		MergeCommit: merge, BaseBranch: "main", Merged: true}
	job, err := s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("no job on an ambiguous diagnosis: %+v %v", job, err)
	}
	if f.closes != 0 {
		t.Fatalf("an ambiguous diagnosis never closes the issue: %+v", f)
	}
	d2 := readDecisionOr(t, ctx, pr, "opaque")
	if d2.Hold != "needs_input" || !strings.Contains(d2.Detail, "not the reviewed") {
		t.Fatalf("the ambiguity is named: %+v", d2)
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
	// Stage and cause survive the claim failure: the persisted wait names
	// the interrupted step (claim) and keeps the bounded redacted cause.
	if d.Wait == nil || d.Wait.Kind != "claim" || !strings.Contains(d.Wait.Reason, "503") || d.Hold == "closed" {
		t.Fatalf("the lost read waits out the backoff with its stage and cause instead of deciding: hold=%q wait=%+v", d.Hold, d.Wait)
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
