package server

// The #570 rework round's regressions, bound to the exact behaviors under
// repair: a stale automatic wait never re-drives a publish or masks a real
// failure, an external merge closes the issue behind any interrupted step,
// the same stage's consecutive failures accumulate into the pause, the
// window stops the line before a re-drive writes, an unknown publish
// receipt survives the pause for reconciliation, an off-list close receipt
// still reconciles without a second close, and the hosted-CI fill stays
// bounded, redacted and neutral about jobs the diagnosis never judged.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// downLookup fails this many consecutive Lookup reads with a typed
// transient cause, then serves the fixture again.
type downLookup struct {
	*gated
	down int
}

func (l *downLookup) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	if l.down > 0 {
		l.down--
		return p.PR{}, waitErr("github lookup pr: gh: HTTP 503: Service Unavailable")
	}
	return l.gated.Lookup(ctx, id, br)
}

// mergeLostGet loses the typed-transient post-merge read while the recorded
// PR says merged: the write landed, the reads that drive the close phase
// fail.
type mergeLostGet struct {
	*fixture
	fail int
}

func (l *mergeLostGet) Get(ctx context.Context, id string) (p.Issue, error) {
	if l.fail > 0 && l.pr.Merged {
		l.fail--
		return p.Issue{}, waitErr("gh: HTTP 429: rate limit exceeded")
	}
	return l.fixture.Get(ctx, id)
}

// hiddenList serves nothing: the closed issue has left the host's list
// entirely, while Get by ID still answers.
type hiddenList struct {
	*fixture
}

func (h *hiddenList) List(context.Context) ([]p.Issue, error) { return nil, nil }

// denyBlockers refuses the eligibility probe deterministically.
type denyBlockers struct {
	*fixture
	cause string
}

func (b *denyBlockers) Blockers(context.Context, string) ([]string, error) {
	return nil, errors.New(b.cause)
}

// reviewLostOnce loses the RecordReview write's own pre-write read once:
// nothing was written, the transient marker says so.
type reviewLostOnce struct {
	*gated
	fail int
}

func (r *reviewLostOnce) RecordReview(ctx context.Context, pr p.PR, v p.Review) error {
	if r.fail > 0 {
		r.fail--
		return waitErr("gh: HTTP 503: Service Unavailable")
	}
	return r.gated.RecordReview(ctx, pr, v)
}

// publishLostOnce fails the publish's own pre-write read once.
type publishLostOnce struct {
	*gated
	fail      int
	publishes int
}

func (w *publishLostOnce) Publish(ctx context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	w.publishes++
	if w.fail > 0 {
		w.fail--
		return p.PR{}, waitErr("github verify base: dial tcp: lookup api.github.com: no such host")
	}
	return w.fixture.Publish(ctx, i, b, h, a, s)
}

// bulkDiagnoser fails the diagnosis fetch while the merge gate reports a
// large judged-jobs list.
type bulkDiagnoser struct {
	*gated
	jobs []string
}

func (b *bulkDiagnoser) Merge(ctx context.Context, pr p.PR) error {
	if b.state != "" {
		return gateJobs{job: b.jobs[0], jobs: b.jobs, what: "completed unsuccessfully"}
	}
	return b.fixture.Merge(ctx, pr)
}

func (b *bulkDiagnoser) CIDiag(context.Context, p.PR) (p.CIDiagnosis, error) {
	return p.CIDiagnosis{}, errDiagLostErr
}

// wrapGate refuses the merge with the merge-state verdict carried through
// a wrapping error, the shape of an adapter that annotates the gate error.
type wrapGate struct {
	*diagnosing
}

func (w *wrapGate) Merge(ctx context.Context, pr p.PR) error {
	if w.state != "" {
		return fmt.Errorf("github merge: %w", gateJobs{job: "merge state", what: "PR is a draft"})
	}
	return w.diagnosing.Merge(ctx, pr)
}

// A stale automatic wait on the resting manual gate never re-drives the
// publish: the due pass verifies identity and receipts first, and an
// external merge during the wait closes the issue per the receipt rules.
func TestStaleWaitRestingGateReconcilesExternalMerge(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	fl := &flakyLookup{gated: &gated{fixture: f}, failAt: 3}
	s.hosts[pr.Name] = fl
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Delivery.Authorized || d.Wait != nil {
		t.Fatalf("the candidate rests at the manual gate: %+v", d)
	}
	// One pass whose reconciliation read fails arms the merge-stage wait.
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "merge" {
		t.Fatalf("the lost recovery read armed the wait: %+v", d.Wait)
	}
	// The PR merges externally while the stale wait sits on the record.
	f.pr.Merged = true
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("an external merge is never re-merged: %+v", f)
	}
	if f.closes != 1 {
		t.Fatalf("the external merge closes the issue: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the delivery closed from the receipts: %+v", d)
	}
}

// An authorized delivery whose merge-gate read a transient failure
// interrupted re-verifies identity first: a PR merged externally during the
// wait completes the delivery by reading, never by merging again.
func TestAuthorizedInterruptedMergeClosesOnExternalMerge(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitMerge{gated: &gated{fixture: f}, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || !d.Delivery.Authorized || d.Wait == nil || d.Wait.Kind != "merge" {
		t.Fatalf("the merge-gate read failure waits: %+v", d)
	}
	f.pr.Merged = true
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("the externally merged PR is never merged again: %+v", f)
	}
	if f.closes != 1 {
		t.Fatalf("the external merge completes the delivery: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" {
		t.Fatalf("the delivery closed: %+v", d)
	}
}

// The merge stage's consecutive read failures accumulate in one chain: the
// second failure of the same interrupted step counts, it never restarts at
// one.
func TestMergeGateReadLimitAccumulatesSameChain(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitMerge{gated: &gated{fixture: f}, fail: 2}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("the first rate limit arms the chain: %+v", d.Wait)
	}
	first := d.Wait.First
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 2 || !d.Wait.First.Equal(first) || d.Wait.Kind != "merge" {
		t.Fatalf("the same-stage failure accumulates in one chain: %+v", d.Wait)
	}
	if f.merges != 0 {
		t.Fatalf("no write ran behind the rate limits: %+v", f)
	}
}

// The post-merge reads belong to the same merge stage: consecutive
// transient failures accumulate instead of restarting the count per pass.
func TestPostMergeReadLimitAccumulates(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &mergeLostGet{fixture: f, fail: 2}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("the merge landed; the post-merge read is lost: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 1 || d.Wait.Kind != "merge" {
		t.Fatalf("the lost post-merge read arms the merge chain: %+v", d.Wait)
	}
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 2 {
		t.Fatalf("the same merge-stage read failure accumulates: %+v", d.Wait)
	}
	if f.closes != 0 {
		t.Fatalf("no close ran before the post-merge read returned: %+v", f)
	}
	// The recovered read completes the delivery.
	h.fail = 0
	advanceClock(t, s, waitBackoff(2, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.closes != 1 {
		t.Fatalf("the due pass completed the close: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the delivery completed: %+v", d)
	}
}

// Past the recovery window the scheduling pass stops the line before the
// due step re-drives: a rate-limited merge never writes first and pauses
// only on its next failure.
func TestWaitWindowStopsTheLineBeforeRedrive(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitMerge{gated: &gated{fixture: f}, fail: 100}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	calls := w.calls
	for i := 0; i < 20; i++ {
		advanceClock(t, s, 16*time.Minute)
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Hold != "paused" {
			calls = w.calls
			continue
		}
		if w.calls != calls {
			t.Fatalf("the spent window stops the line before the re-drive: calls %d → %d", calls, w.calls)
		}
		if f.merges != 0 {
			t.Fatalf("no write ever ran: %+v", f)
		}
		if !strings.Contains(d.Detail, "人工") {
			t.Fatalf("the pause names the human handoff: %q", d.Detail)
		}
		return
	}
	t.Fatal("the chain never paused within the recovery window")
}

// An unknown publish receipt survives the pause with its pending marker:
// the resume reconciles by reading, and neither the resume nor a model
// claim replays the unknown write. The spent window also stops the
// reconciliation pass before it reads again.
func TestPausedUnknownPublishKeepsReceiptForResume(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
	lk := &publishProbe{gated: &gated{fixture: f}, down: 1}
	s.hosts[pr.Name] = lk
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking PR publication",
		Delivery: &delivery{Issue: "opaque", Pending: "publish",
			PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
			Review: p.Review{Decision: "approve", Digest: digest(f.issues[0])}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Kind != "publish" || d.Delivery.Pending != "publish" {
		t.Fatalf("the lost receipt read arms the publish chain: %+v", d)
	}
	// Re-drive on the schedule until the window is spent, then the pass
	// pauses without reading again.
	paused := false
	for i := 0; i < 12; i++ {
		lk.down = 1
		advanceClock(t, s, 16*time.Minute)
		before := lk.down
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		d = readDecisionOr(t, ctx, pr, "opaque")
		if d.Hold == "paused" {
			if lk.down != before {
				t.Fatalf("the spent window stops the reconciliation before it reads: %d → %d", before, lk.down)
			}
			paused = true
			break
		}
		if d.Wait == nil || d.Delivery.Pending != "publish" {
			t.Fatalf("the receipt stays pending across the chain: %+v", d)
		}
	}
	if !paused {
		t.Fatal("the exhausted chain paused")
	}
	if d.Delivery == nil || d.Delivery.Pending != "publish" {
		t.Fatalf("the unknown publish receipt keeps its marker through the pause: %+v", d.Delivery)
	}
	if lk.publishes != 0 {
		t.Fatalf("the pause never replays the write: %d", lk.publishes)
	}
	// The human resume resets the spent budget and reconciles by reading —
	// never by publishing again. The remote answers again by now.
	lk.down = 0
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", Text: "核对后继续", RequestID: "resume-pub"}); err != nil {
		t.Fatal(err)
	}
	if lk.publishes != 0 {
		t.Fatalf("the resume reconciles by reading, never replays: %d", lk.publishes)
	}
	if f.records != 1 {
		t.Fatalf("the recovered receipt completed the chain: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "approval" || d.Delivery.Authorized {
		t.Fatalf("the manual candidate rests at its gate after reconciliation: %+v", d)
	}
}

// publishProbe serves the publish counting and the failing lookup on one
// host value.
type publishProbe struct {
	*gated
	down      int // remaining transient lookup failures
	publishes int
}

func (q *publishProbe) Publish(ctx context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	q.publishes++
	return q.gated.Publish(ctx, i, b, h, a, s)
}

func (q *publishProbe) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	if q.down > 0 {
		q.down--
		return p.PR{}, waitErr("github lookup pr: gh: HTTP 503: Service Unavailable")
	}
	return q.gated.Lookup(ctx, id, br)
}

// A close receipt whose issue has left the host's list entirely still
// reconciles — through the decision record alone, never by closing again —
// even when the record holds no lane position.
func TestCloseReceiptOffListStillReconciles(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
	for i := range f.issues {
		f.issues[i].Closed = true
	}
	s.hosts[pr.Name] = &hiddenList{fixture: f}
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking merge",
		Delivery: &delivery{Issue: "opaque", Pending: "close",
			PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 0 {
		t.Fatalf("the close is never issued twice: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Delivery == nil || d.Delivery.Pending != "" {
		t.Fatalf("the off-list close receipt reconciled by reading: %+v", d)
	}
}

// A typed transient failure of the claim phase's eligibility probe persists
// the same automatic backoff: the issue is skipped until it is due instead
// of being probed on every pass.
// countedBlockers counts every eligibility probe, so the test can tell a
// gated pass from a re-probe.
type countedBlockers struct {
	*blockersHost
	probes int
}

func (c *countedBlockers) Blockers(ctx context.Context, id string) ([]string, error) {
	c.probes++
	return c.blockersHost.Blockers(ctx, id)
}

// A typed transient failure of the claim phase's eligibility probe persists
// the same automatic backoff: the issue is skipped until it is due instead
// of being probed on every pass, and the due pass re-probes and claims.
func TestClaimEligibleTransientPersists(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	bh := &countedBlockers{blockersHost: &blockersHost{fixture: f, failNext: 1}}
	s.hosts[pr.Name] = bh
	ctx := t.Context()
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Kind != "claim" {
		t.Fatalf("the transient eligibility probe persisted the wait: %+v", d.Wait)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "blocked" || !strings.Contains(it.Detail, "无需人工介入") {
		t.Fatalf("the automatic wait is queryable, not a human to-do: %+v %v", it, err)
	}
	// The backoff gates the probe until it is due.
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if bh.probes != 1 {
		t.Fatalf("the backoff holds the probe back until it is due: %d probes", bh.probes)
	}
	// The due pass re-probes; the probe now answers and the issue claims.
	advanceClock(t, s, waitBackoff(1, "claim")+time.Minute)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("the due pass re-probes and claims: %+v %v", j, err)
	}
	if bh.probes != 2 {
		t.Fatalf("the due pass re-probed once: %d probes", bh.probes)
	}
}

// A deterministic refusal at any entry clears the stale wait it inherited:
// the real failure shows, and the record never keeps claiming that no
// human action is needed.
func TestDeterministicEligibleFailureClearsStaleWait(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	bh := &denyBlockers{fixture: f, cause: "gh: HTTP 401: Bad credentials"}
	s.hosts[pr.Name] = bh
	ctx := t.Context()
	d := decision{Wait: &extWait{Kind: "claim", Reason: "限流", Count: 2,
		First: s.now().Add(-30 * time.Minute), Next: s.now().Add(-time.Minute)}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx); err == nil {
		t.Fatal("the deterministic refusal surfaces")
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait != nil {
		t.Fatalf("the permanent refusal clears the stale wait: %+v", d.Wait)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(it.Detail, "无需人工介入") {
		t.Fatalf("the stale wait line masks the real failure: %+v", it)
	}
	if !strings.Contains(it.Detail, "401") {
		t.Fatalf("the real refusal cause is queryable: %q", it.Detail)
	}
}

// A RecordReview write whose own pre-write read failed transiently waits
// out the backoff and re-records on the due pass — it never rests on
// "confirmation missing". A record without the pre-write interruption
// marker still refuses to re-write a review nobody confirmed.
func TestReviewPreWriteTransientRecovers(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &reviewLostOnce{gated: &gated{fixture: f}, fail: 1}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "review" || d.Delivery.Pending != "review" {
		t.Fatalf("the pre-write review failure waits with its marker: %+v", d)
	}
	if f.records != 0 || f.merges != 0 {
		t.Fatalf("nothing was written behind the lost read: %+v", f)
	}
	advanceClock(t, s, waitBackoff(1, "review")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.records != 1 || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the due pass re-recorded once and completed: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the delivery completed: %+v", d)
	}
}

func TestReviewCrashWindowWithoutMarkerNeverReRecords(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
	s.hosts[pr.Name] = &gated{fixture: f}
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Recording review",
		Delivery: &delivery{Issue: "opaque", Pending: "review",
			PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
			Review: p.Review{Decision: "approve", Digest: digest(f.issues[0])}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Claim(ctx)
	if err == nil || !strings.Contains(err.Error(), "confirmation missing") {
		t.Fatalf("an unmarked pending review holds for the human: %v", err)
	}
	if f.records != 0 {
		t.Fatalf("a review without a pre-write marker is never re-recorded: %+v", f)
	}
}

// A gate error that carries its merge-state verdict through a wrapping
// error keeps the refusal plain: no diagnosis read, no CI-fix charge.
func TestWrappedGateErrorKeepsJobsAndMergeState(t *testing.T) {
	t.Parallel()
	t.Run("helpers read wrapped errors", func(t *testing.T) {
		t.Parallel()
		multi := fmt.Errorf("github merge: %w", gateJobs{job: "ci/go", jobs: []string{"ci/go", "ci/docs"}, what: "completed unsuccessfully"})
		if got := failedJobsFromErr(multi); len(got) != 2 || got[0] != "ci/go" || got[1] != "ci/docs" {
			t.Fatalf("the wrapped gate error keeps every judged job: %v", got)
		}
		single := fmt.Errorf("github merge: %w", gateJobs{job: "ci/lint", what: "completed unsuccessfully"})
		if got := failedJobsFromErr(single); len(got) != 1 || got[0] != "ci/lint" {
			t.Fatalf("the wrapped single-job error keeps its job: %v", got)
		}
		draft := fmt.Errorf("github merge: %w", gateJobs{job: "merge state", what: "PR is a draft"})
		if !isMergeStateRefusal(draft) {
			t.Fatal("the wrapped merge-state refusal stays a refusal")
		}
	})
	t.Run("gate refusal stays plain", func(t *testing.T) {
		t.Parallel()
		s, f, pr, _ := setup(t, false)
		j, r := ready(t, s)
		dg := &diagnosing{gated: &gated{fixture: f}}
		s.hosts[pr.Name] = &wrapGate{diagnosing: dg}
		dg.state = "failed"
		ctx := t.Context()
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		if dg.calls != 0 {
			t.Fatalf("a wrapped refusal reads no diagnosis: %d", dg.calls)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.CIFixes != 0 || d.Drifts != 0 {
			t.Fatalf("a draft or conflict is neither a CI fix nor a drift: %+v", d)
		}
		if !strings.Contains(d.Detail, "draft") {
			t.Fatalf("the explicit refusal names its cause: %q", d.Detail)
		}
	})
}

// The gate's judged jobs fill a failed or partial diagnosis boundedly: the
// list stays capped with a truncation note, every name travels redacted,
// and a job the diagnosis never judged never inherits the first judged
// job's error as its own cause.
func TestCIJobsFillStaysBoundedAndNeutral(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := ready(t, s)
	jobs := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		jobs = append(jobs, fmt.Sprintf("ci/job-%02d", i))
	}
	jobs[7] = "ci/deploy secret=ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP"
	dg := &bulkDiagnoser{gated: &gated{fixture: f, state: "failed"}, jobs: jobs}
	s.hosts[pr.Name] = dg
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	ci := d.Handoff.CI
	if ci == nil {
		t.Fatal("the diagnosis travels")
	}
	if len(ci.Failed) > 10 {
		t.Fatalf("the failed list stays bounded: %d", len(ci.Failed))
	}
	if ci.Note == "" || !strings.Contains(ci.Note, "30") {
		t.Fatalf("the truncation note says what was dropped: %q", ci.Note)
	}
	raw, _ := json.Marshal(ci)
	if strings.Contains(string(raw), "ghp_") {
		t.Fatalf("every name travels redacted: %s", raw)
	}
	if len(ci.Failed) < 2 {
		t.Fatalf("more than the first judged job is listed: %+v", ci.Failed)
	}
	for _, f := range ci.Failed[1:] {
		if strings.Contains(f.Cause, "ci/job-00") || strings.Contains(f.Cause, "completed unsuccessfully") {
			t.Fatalf("a gap job never inherits the first judged job's error: %+v", f)
		}
	}
	if !strings.Contains(d.Detail, "ci/job-01") {
		t.Fatalf("the user-visible line names the filled jobs: %q", d.Detail)
	}
}

// The queue turn's eligibility probe waits out a typed transient failure
// like every other read: the head keeps its position and the due pass
// dispatches, while a deterministic refusal still withdraws.
func TestQueueHeadEligibleTransientWaits(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f}
	s.hosts[pr.Name] = gate
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	bh := &blockersHost{fixture: f, failNext: 1}
	s.hosts[pr.Name] = bh
	if vj, err := s.Claim(ctx); err != nil || vj.Claim != "" {
		t.Fatal(vj, err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Kind != "queue" {
		t.Fatalf("the transient probe armed the queue chain: %+v", d.Wait)
	}
	if slot := laneOf(t, pr, "opaque"); slot == nil {
		t.Fatalf("the head keeps its position: %+v", d)
	}
	// The due pass dispatches the re-verification.
	advanceClock(t, s, waitBackoff(1, "queue")+time.Minute)
	s.hosts[pr.Name] = gate
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatalf("the due pass dispatches: %+v %v", vj, err)
	}
}

// A synthesized queue candidate whose publish read failed before any write
// waits out the same persisted backoff and re-drives the idempotent
// publish — it never degrades into an uncertain human question.
func TestQueueAcceptPublishTransientWaits(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f}
	s.hosts[pr.Name] = gate
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	w := &publishLostOnce{gated: gate, fail: 1}
	s.hosts[pr.Name] = w
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if w.publishes != 1 || f.merges != 0 {
		t.Fatalf("the publish read failed before any write: %+v", w)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Kind != "publish" {
		t.Fatalf("the pre-write publish failure armed the wait: %+v", d.Wait)
	}
	// The due pass re-drives the publish and parks the delivery for its
	// fresh approval (#667); the approval then completes the chain.
	advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	approveSynth(t, s, pr, "opaque", syn)
	if w.publishes != 2 || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the due pass completed the chain: publishes=%d %+v", w.publishes, f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the delivery completed: %+v", d)
	}
}

// An approval of a candidate whose PR the outside world replaced refuses
// visibly and releases the candidate: the round returns to the Lead with
// its facts and holds no lane position.
func TestApproveRefusalReleasesLaneAndReturnsRound(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	f.pr = p.PR{ID: "other", Head: "moved", Base: seed.base, Branch: j.Branch}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head, RequestID: "approve-1"}); err == nil {
		t.Fatal("the externally replaced PR refuses to merge")
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Delivery != nil || d.Lane != nil {
		t.Fatalf("the refused candidate holds nothing: %+v", d)
	}
	if !strings.Contains(d.Detail, "外部改动") {
		t.Fatalf("the refusal names the external change: %q", d.Detail)
	}
}

// A paused record's resume acts on the human's decision: the spent wait
// budget and the pause marker reset before the reconciliation re-drives,
// so a fresh transient failure arms a fresh chain instead of resuming an
// already spent one.
func TestPausedReceiptResumeResetsBudget(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
	dl := &downLookup{gated: &gated{fixture: f}, down: 1}
	s.hosts[pr.Name] = dl
	ctx := t.Context()
	d := decision{Hold: "paused", Detail: "已暂停等待人工处理。",
		Wait: &extWait{Kind: "merge", Reason: "限流", Count: 6, First: s.now().Add(-time.Hour), Next: s.now()},
		Delivery: &delivery{Issue: "opaque", Pending: "merge",
			PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
			Review: p.Review{Decision: "approve", Digest: digest(f.issues[0])}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", Text: "继续", RequestID: "resume-merge"}); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold == "paused" {
		t.Fatalf("the resume lifts the pause: %+v", d)
	}
	if d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("the resumed reconciliation arms a fresh chain: %+v", d.Wait)
	}
	// The recovered read completes the delivery without a second merge.
	dl.down = 0
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 1 {
		t.Fatalf("the reconciliation reads, never re-merges: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" {
		t.Fatalf("the resumed delivery completed: %+v", d)
	}
}

// A due publish wait re-drives only after full revalidation: a target that
// advanced while the publish waited parks the candidate for a mechanical
// re-verification instead of publishing over the moved base.
func TestRepublishRevalidatesBeforeReDriving(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitPublish{fixture: f, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advance(t, f, pr, "other.txt", "moved")
	advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if w.publishes != 1 {
		t.Fatalf("the drifted candidate is not re-published: %d", w.publishes)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Lane == nil || d.Hold != "queue" || d.Delivery != nil {
		t.Fatalf("the drifted candidate re-queues for re-verification: %+v", d)
	}
}
