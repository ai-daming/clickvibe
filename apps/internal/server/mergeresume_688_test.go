package server

// #688: a pre-merge failure of an approved, authorized candidate parks the
// delivery in needs_input with a resumable breakpoint instead of clearing
// it. A human resume reconciles the remote read-only and continues the
// merge itself — never a fresh Team over the unchanged candidate — while
// every existing gate (requirement version, policy, baseline, candidate
// identity, real conflicts) still returns an invalidated round.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gateReadLost fails exactly one read of the merge chain's own issue read:
// the deterministic pre-merge outage of #688, after the action entry read
// has passed.
type gateReadLost struct {
	*fixture
	seen int
}

func (w *gateReadLost) Get(ctx context.Context, id string) (protocol.Issue, error) {
	w.seen++
	if w.seen == 2 { // the merge chain's own read, after the action entry read
		return protocol.Issue{}, errors.New("read lost")
	}
	return w.fixture.Get(ctx, id)
}

// breakpoint parks an approved candidate in needs_input through one
// deterministic failure of the merge chain's own first read, the shape of
// the git fetch outage of #688. It returns the decision after the stop.
func breakpoint(t *testing.T, s *Server, f *fixture, pr p.Project) p.Job {
	t.Helper()
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	s.hosts[pr.Name] = &gateReadLost{fixture: f}
	// The gate failure surfaces as the landing error; the record below is
	// the fact the human acts on.
	_ = s.Act(t.Context(), p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head, RequestID: "card"})
	s.hosts[pr.Name] = f
	d, _ := readDecision(t.Context(), pr, j.Issue.ID)
	if d.Hold != "needs_input" || f.merges != 0 {
		t.Fatalf("the pre-merge failure must stop for its human without a write: hold=%s merges=%d", d.Hold, f.merges)
	}
	if d.Delivery == nil || !d.Delivery.Authorized || d.Delivery.Pending != "merge" || !d.Delivery.PreMerge {
		t.Fatalf("the breakpoint must stay resumable: %+v", d.Delivery)
	}
	return j
}

// The approved PR's pre-merge fetch fails into needs_input: the resume
// continues the merge on the same candidate and closes the issue — the
// round is never released to a Runner again, so no new Team claims it.
func TestResumeContinuesApprovedMergeAfterPreMergeFailure(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		t.Fatalf("resume: %v hold=%s pending=%s premerge=%v merges=%d gets=%d", err, d.Hold, d.Delivery.Pending, d.Delivery.PreMerge, f.merges, f.gets.Load())
	}
	if f.merges != 1 || f.closes != 1 || f.records != 1 {
		t.Fatalf("the resume must finish the same delivery: %+v", f)
	}
	if got, err := s.Claim(ctx); err != nil || got.Claim != "" {
		t.Fatalf("no fresh Team may be pulled for the unchanged candidate: %+v %v", got, err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Delivery == nil || d.Delivery.PreMerge {
		t.Fatalf("the delivery must complete through the breakpoint: hold=%s %+v", d.Hold, d.Delivery)
	}
}

// If the external side merged the PR before the human pressed resume, the
// read-only reconciliation converges the delivery and never merges again.
func TestResumeBreakpointConvergesWhenExternallyMerged(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	f.pr.Merged = true
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("an external merge is never repeated: %d", f.merges)
	}
	if f.closes != 1 {
		t.Fatalf("the reconciled merge must close the delivery: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "closed" {
		t.Fatalf("the delivery must converge read-only: hold=%s detail=%s", d.Hold, d.Detail)
	}
}

// If the requirement changed while the breakpoint held, the resume never
// merges over an expired approval: the round returns to the Lead under the
// existing rules with its facts kept.
func TestResumeBreakpointRequirementChangedReturnsToLead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	f.issues[0].Body = "changed requirement"
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("an invalidated approval never merges: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Detail, "Issue") {
		t.Fatalf("the round must return to the Lead with its facts: %+v detail=%s", d.Delivery, d.Detail)
	}
}

// A legacy needs_input record without a merge breakpoint keeps its resume
// behaviour: the round is withdrawn and released, nothing merges.
func TestLegacyNeedsInputResumeStaysCompatible(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	// Strip the breakpoint: the shape a decision recorded before #688.
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	d.Delivery.Pending = ""
	d.Delivery.PreMerge = false
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a legacy record never resumes into a merge: %+v", f)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery != nil {
		t.Fatalf("the legacy round is withdrawn for the next claim: %+v", d.Delivery)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim == "" {
		t.Fatalf("the withdrawn round is released to the Runner: %+v %v", job, err)
	}
}

// recHost layers the recovery pass's reconciliation read over the fixture,
// counting the lookups so a test can prove a record was — or was never —
// read from the remote.
type recHost struct {
	*fixture
	recFail int
	recErr  error
	lookups int
}

func (w *recHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	w.lookups++
	return w.fixture.Lookup(ctx, id, branch)
}

func (w *recHost) ReconcileMerge(ctx context.Context, id string, pr p.PR) (p.PR, error) {
	if w.recFail > 0 {
		w.recFail--
		return p.PR{}, w.recErr
	}
	return w.fixture.Lookup(ctx, id, pr.Branch)
}

// The inert breakpoint is a human pause, not an automatic stop: a claim
// pass never reads the remote for it — a lookup or reconciliation here
// could arm a wait or return the round and silently release the pause —
// and the human can still resume it afterwards.
func TestInertBreakpointNeverReadsOrAutoDrives(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	w := &recHost{fixture: f, recFail: 9, recErr: errors.New("reconcile refused")}
	s.hosts[pr.Name] = w
	for i := 0; i < 3; i++ {
		got, err := s.Claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got.Claim != "" {
			t.Fatalf("the held breakpoint is never released to a Runner: %+v", got)
		}
	}
	if w.lookups != 0 || f.merges != 0 {
		t.Fatalf("the inert breakpoint must not touch the remote: lookups=%d merges=%d", w.lookups, f.merges)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || d.Wait != nil || !d.Delivery.PreMerge || d.Delivery.Pending != "merge" {
		t.Fatalf("the pause must survive every pass untouched: hold=%s wait=%+v", d.Hold, d.Wait)
	}
	w.recFail = 0
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the human resume still finishes the same delivery: %+v", f)
	}
}

// A failed resume keeps the breakpoint: a deterministic reconciliation
// read error surfaces its fresh bounded cause and the record returns to
// needs_input still resumable — a second resume then completes the merge.
func TestFailedResumeRetainsBreakpointWithFreshCause(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	w := &recHost{fixture: f, recFail: 1, recErr: errors.New("reconcile refused")}
	s.hosts[pr.Name] = w
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err == nil {
		t.Fatal("the deterministic refusal must be reported")
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a refused reconciliation never writes: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || d.Wait != nil || d.Delivery.Pending != "merge" || !d.Delivery.PreMerge {
		t.Fatalf("the breakpoint must stay resumable after the failed resume: hold=%s wait=%+v", d.Hold, d.Wait)
	}
	if !strings.Contains(d.Detail, "merge:") || !strings.Contains(d.Detail, "reconcile refused") {
		t.Fatalf("the fresh bounded cause must show: %q", d.Detail)
	}
	// The retained breakpoint is inert again: no pass reads the remote.
	w.lookups = 0
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if w.lookups != 0 {
		t.Fatalf("the re-armed pause must not read the remote: %d", w.lookups)
	}
	// A second human resume continues the merge.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the retried resume finishes the delivery: %+v", f)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Delivery.PreMerge {
		t.Fatalf("the delivery must complete: hold=%s %+v", d.Hold, d.Delivery)
	}
}

// A delivery-rule change while the breakpoint held invalidates the
// approval: the resume stops at the gate with the readable cause and
// nothing merges.
func TestResumeBreakpointPolicyChangedStopsAtGate(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	proj := s.projects[pr.Name]
	proj.Manual = !proj.Manual
	s.projects[pr.Name] = proj
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a changed delivery rule never merges: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, "项目交付规则已变更") {
		t.Fatalf("the changed rule must stop visibly: hold=%s detail=%s", d.Hold, d.Detail)
	}
	if d.Delivery == nil || d.Delivery.PreMerge || d.Delivery.Authorized {
		t.Fatalf("the invalidated breakpoint must not stay resumable: %+v", d.Delivery)
	}
}

// A candidate head that moved while the breakpoint held returns the round
// to the Lead under the existing identity rules — never a merge over an
// unreviewed head.
func TestResumeBreakpointHeadChangedReturnsToLead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	f.pr.Head = "moved"
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a moved head never merges: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Detail, "外部改动") {
		t.Fatalf("the round must return to the Lead: %+v detail=%s", d.Delivery, d.Detail)
	}
}

// A target branch that advanced while the breakpoint held parks the
// candidate in the merge lane for ordered re-verification — no merge.
func TestResumeBreakpointBaselineAdvancedParksInLane(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	f.base = seed.head
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("an advanced baseline never merges directly: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "queue" || d.Lane == nil || d.Delivery != nil {
		t.Fatalf("the candidate must park in the lane: hold=%s lane=%+v", d.Hold, d.Lane)
	}
}

// A real merge conflict is the repository's own refusal: the resume
// returns the round to the Lead with the readable cause — no gate is
// bypassed and no CI-fix round is charged.
func TestResumeBreakpointConflictReturnsToLead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	s.hosts[pr.Name] = &conflictGate{fixture: f}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a conflicted merge is refused, never written: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Delivery != nil || d.Handoff == nil || !strings.Contains(d.Detail, "托管门禁拒绝合入") {
		t.Fatalf("the conflict must return visibly: %+v detail=%s", d.Delivery, d.Detail)
	}
}

// conflictGate serves the typed conflict refusal on the merge call.
type conflictGate struct{ *fixture }

type refusedConflictError struct{}

func (refusedConflictError) Error() string {
	return "github verify merge state: required check merge state merge conflict"
}
func (refusedConflictError) CIState() string { return "failed" }
func (refusedConflictError) CIJob() string   { return "merge state" }
func (refusedConflictError) CIRefusalText() string {
	return "存在合并冲突，需先解决冲突后重新合入"
}

func (g *conflictGate) Merge(ctx context.Context, pr p.PR) error {
	return refusedConflictError{}
}

// The breakpoint marker cannot survive the transition into an issued merge
// whose receipt came back unknown: the resume issues the merge, the
// confirmation is lost, the read-back converges the delivery — and the
// record afterwards is an unknown receipt, never a resumable gate.
func TestBreakpointMarkerClearedOnceMergeIssued(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	f.loseAck = true
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		t.Fatalf("resume: %v hold=%s detail=%s", err, d.Hold, d.Detail)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the read-back must converge the issued merge: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || (d.Delivery != nil && d.Delivery.PreMerge) {
		t.Fatalf("an issued merge never reads as a pre-merge gate: hold=%s %+v", d.Hold, d.Delivery)
	}
}

// A typed transient preflight failure after the resume's successful
// read-only reconciliation keeps the pre-write breakpoint identity: the
// backoff re-drives the same merge without a new Team and without a
// duplicate write, and the record never reads as an issued merge whose
// receipt went unknown.
func TestResumeBreakpointTransientPreflightKeepsIdentity(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	fb := &flakyBase{fixture: f, failNext: 1}
	s.hosts[pr.Name] = fb
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if f.merges != 0 {
		t.Fatalf("no write precedes the failed preflight read: %d", f.merges)
	}
	if d.Hold != "approval" || d.Wait == nil {
		t.Fatalf("the typed transient preflight failure arms the persisted backoff: hold=%s wait=%+v", d.Hold, d.Wait)
	}
	if d.Delivery == nil || d.Delivery.Pending != "merge" || !d.Delivery.PreMerge {
		t.Fatalf("the pre-write identity must survive the backoff: %+v", d.Delivery)
	}
	// The record is not an issued merge: the next pass reconciles read-only
	// and re-drives the same merge once the transient cause clears.
	fb.failNext = 0
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if f.merges != 1 || f.closes != 1 || f.records != 1 {
		t.Fatalf("the due pass must finish the same delivery exactly once: %+v", f)
	}
	if got, err := s.Claim(ctx); err != nil || got.Claim != "" {
		t.Fatalf("no fresh Team may be pulled for the unchanged candidate: %+v %v", got, err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || (d.Delivery != nil && d.Delivery.PreMerge) {
		t.Fatalf("the delivery must settle with the marker cleared: hold=%s %+v", d.Hold, d.Delivery)
	}
}

// offListTransient hides the issue from the host list and fails every
// fresh Get with a typed transient cause — the scan shape whose lookup
// failure once armed a merge wait over the human-held breakpoint.
type offListTransient struct{ *fixture }

func (w *offListTransient) List(context.Context) ([]p.Issue, error) { return nil, nil }

func (w *offListTransient) Get(ctx context.Context, id string) (p.Issue, error) {
	return p.Issue{}, waitErr("gh: HTTP 503: Service Unavailable")
}

// An off-list pre-merge breakpoint stays a human pause across background
// claim passes (F1): the receipt scan's fresh Get fails transiently, but
// the pause must never convert into an automatic backoff whose due pass
// would re-drive land and merge past the human — no Wait is armed, no
// remote write happens, and the record resumes only by the human's Act.
func TestOffListTransientGetKeepsBreakpointInert(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	s.hosts[pr.Name] = &offListTransient{fixture: f}
	for i := 0; i < 4; i++ {
		got, err := s.Claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got.Claim != "" {
			t.Fatalf("the held breakpoint is never released to a Runner: %+v", got)
		}
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("no pass may write past the human pause: %+v", f)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || d.Wait != nil || !d.Delivery.PreMerge || d.Delivery.Pending != "merge" {
		t.Fatalf("the pause must stay inert without a backoff: hold=%s wait=%+v", d.Hold, d.Wait)
	}
	// The pause holds even after every retry budget would have spent:
	// a due claim pass with no Act must still not auto-drive the merge.
	// The #743 budget is per-attempt counts over a bounded backoff, so one
	// day outruns any chain it could arm.
	advanceClock(t, s, 24*time.Hour)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("the due pass must not merge past the human pause: %+v", f)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || d.Wait != nil || !d.Delivery.PreMerge {
		t.Fatalf("the pause must survive the due pass untouched: hold=%s wait=%+v", d.Hold, d.Wait)
	}
	// The human's explicit resume still continues the same merge.
	s.hosts[pr.Name] = f
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the resume finishes the same delivery: %+v", f)
	}
}

// A human pause is independent of any residual wait record (F3): a
// breakpoint carrying a stale Wait — the shape an older scan could leave
// behind — stays inert across scans and due passes, never auto-merges,
// and one explicit resume still completes the delivery.
func TestBreakpointPauseIndependentOfResidualWait(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	// A stale wait record, already due well past any budget: the shape a
	// pre-#688 scan armed.
	d.Wait = &extWait{Kind: "merge", First: s.now().Add(-24 * time.Hour), Next: s.now().Add(-time.Hour), Count: 1}
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	w := &recHost{fixture: f, recFail: 9, recErr: errors.New("reconcile refused")}
	s.hosts[pr.Name] = w
	for i := 0; i < 2; i++ {
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f.merges != 0 || f.closes != 0 || w.lookups != 0 {
		t.Fatalf("the pause must stay inert across the residual wait: %+v lookups=%d", f, w.lookups)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || !d.Delivery.PreMerge || d.Delivery.Pending != "merge" {
		t.Fatalf("the pause must survive with its facts intact: hold=%s %+v", d.Hold, d.Delivery)
	}
	s.hosts[pr.Name] = f
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the explicit resume finishes the delivery: %+v", f)
	}
}

// Other actions at the breakpoint report the accurate fact (F2): nothing
// was written yet, so the unverified-write wording would misstate it.
func TestBreakpointOtherActionGetsAccurateWording(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	head := ""
	if d, err := readDecision(ctx, pr, j.Issue.ID); err == nil && d.Delivery != nil {
		head = d.Delivery.PR.Head
	}
	err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Head: head})
	if err == nil || !strings.Contains(err.Error(), "合入前检查已暂停") {
		t.Fatalf("the breakpoint must name its own pause: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || !d.Delivery.PreMerge || f.merges != 0 {
		t.Fatalf("the refused action must leave the pause intact: hold=%s merges=%d", d.Hold, f.merges)
	}
}

// preWriteMergeLost fails the merge call itself with a typed transient
// cause that proves no write was issued — the shape of a rate limit on
// the merge gate's own pre-write read (F4): the write boundary save has
// already cleared the breakpoint marker when the failure arrives.
type preWriteMergeLost struct{ *fixture }

func (w *preWriteMergeLost) Merge(context.Context, p.PR) error {
	return waitErr("gh: HTTP 503: Service Unavailable")
}

// The resumed breakpoint's merge call fails transiently before any write
// (F4): the pre-write proof — not an unconfirmed merge receipt — stays on
// the record, the due pass re-drives land under the same backoff, and the
// delivery completes once with no fresh Team.
func TestResumedMergeTransientPreWriteRetriesAndCompletes(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	s.hosts[pr.Name] = &preWriteMergeLost{fixture: f}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if f.merges != 0 {
		t.Fatalf("the adapter proves no write was issued: %d", f.merges)
	}
	if d.Delivery == nil || d.Delivery.Pending != "merge" || !d.Delivery.PreMerge || d.Wait == nil || !d.Wait.Rewrite {
		t.Fatalf("the pre-write breakpoint identity must survive the merge-stage failure: %+v wait=%+v", d.Delivery, d.Wait)
	}
	if strings.Contains(d.Detail, "回执未确认") || strings.Contains(d.Detail, "unconfirmed") {
		t.Fatalf("a never-issued merge must not read as an unconfirmed receipt: %s", d.Detail)
	}
	// The record keeps re-driving land, never the unknown-receipt path:
	// once the transient cause clears, the due pass merges exactly once.
	s.hosts[pr.Name] = f
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if f.merges != 1 || f.closes != 1 || f.records != 1 {
		t.Fatalf("the due pass must finish the same delivery exactly once: %+v", f)
	}
	if got, err := s.Claim(ctx); err != nil || got.Claim != "" {
		t.Fatalf("no fresh Team may be pulled for the unchanged candidate: %+v %v", got, err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || (d.Delivery != nil && d.Delivery.PreMerge) {
		t.Fatalf("the delivery must settle with the marker cleared: hold=%s %+v", d.Hold, d.Delivery)
	}
}

// The same merge-stage pre-write failure, sustained: the spent window
// pauses the record honestly for its human — still a breakpoint, never
// an unconfirmed receipt — and the explicit resume continues the merge.
func TestResumedMergeTransientPreWritePauseStillResumes(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j := breakpoint(t, s, f, pr)
	s.hosts[pr.Name] = &preWriteMergeLost{fixture: f}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	// Every due pass past the spent budget pauses before the due step
	// could write past it; the breakpoint identity never degrades. The
	// #743 budget counts merge attempts, so drive the due passes until
	// the chain exhausts maxWaitCount.
	for i := 0; i < maxWaitCount+2; i++ {
		advanceClock(t, s, waitBackoff(i+1, "merge")+time.Minute)
		if _, err := s.Claim(ctx); err != nil {
			t.Fatalf("claim %d: %v", i+1, err)
		}
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if f.merges != 0 || d.Hold != "paused" || d.Delivery == nil || d.Delivery.Pending != "merge" || !d.Delivery.PreMerge {
		t.Fatalf("the exhausted chain must pause as the same breakpoint: hold=%s merges=%d %+v", d.Hold, f.merges, d.Delivery)
	}
	if strings.Contains(d.Detail, "回执未确认") || strings.Contains(d.Detail, "unconfirmed") {
		t.Fatalf("the pause must keep the honest never-written cause: %s", d.Detail)
	}
	// The human's explicit resume reconciles read-only and continues.
	s.hosts[pr.Name] = f
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the explicit resume finishes the delivery: %+v", f)
	}
}
