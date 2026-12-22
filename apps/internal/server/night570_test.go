package server

// The #570 recovery-chain regression rounds: a wait chain accumulates
// across interrupted-step kinds until a stage genuinely completes, a ready
// result re-submission never restarts the budget, a write whose receipt is
// unknown reconciles read-only (never a second write, never a blunt human
// stop while the reads may still recover), a resting manual gate shows
// itself again once its reads recover, the receipts reconcile even when
// the host list fails or a job is served, and the bounded wait line keeps
// the tail root cause through Item.Reply.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// writeAttemptedErr is a typed transient failure raised after the external
// write command was already issued: the outcome is unknown.
type writeAttemptedErr string

func (e writeAttemptedErr) Error() string        { return string(e) }
func (e writeAttemptedErr) Transient() bool      { return true }
func (e writeAttemptedErr) WriteAttempted() bool { return true }

// claimFailGet fails the issue read with a typed transient cause.
type claimFailGet struct {
	*fixture
	failNext int
}

func (c *claimFailGet) Get(ctx context.Context, id string) (p.Issue, error) {
	if c.failNext > 0 {
		c.failNext--
		return p.Issue{}, waitErr("gh: HTTP 429: rate limit exceeded")
	}
	return c.fixture.Get(ctx, id)
}

// The interrupted step's failures accumulate in one wait chain whatever
// their kind — a claim read and a model outage alternating never restart
// the count — and the chain pauses for a human at the bound.
func TestWaitChainAccumulatesAcrossKinds(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &claimFailGet{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	wait := p.Result{Status: "wait", Summary: "模型服务 429 限流，请稍后重试"}
	for i := 1; i <= 6; i++ {
		advanceClock(t, s, waitBackoff(i, "claim")+time.Minute)
		j, err := s.Claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if j.Claim == "" {
			// The claim read failed transiently: the chain grew on the claim kind.
			d := readDecisionOr(t, ctx, pr, "opaque")
			if d.Wait == nil || d.Wait.Count != i || d.Wait.Kind != "claim" || d.Hold != "" {
				t.Fatalf("round %d armed the claim read in the same chain: %+v", i, d.Wait)
			}
		} else {
			if err := s.Finish(ctx, j.Claim, wait); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != i || d.Hold != "" {
				t.Fatalf("round %d armed the model wait in the same chain: %+v", i, d.Wait)
			}
		}
		// Alternate the kinds inside one chain: a claim read failure and a
		// model outage without any completed stage in between.
		if i == 2 || i == 5 {
			h.failNext = 1 // the next claim's Get fails transiently
		}
	}
	advanceClock(t, s, waitBackoff(7, "model")+time.Minute)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("the due claim re-runs the issue: %+v %v", j, err)
	}
	if err := s.Finish(ctx, j.Claim, wait); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("the exhausted chain pauses for a human: %+v", d)
	}
	if !strings.Contains(d.Detail, "人工") {
		t.Fatalf("the pause names the human handoff: %q", d.Detail)
	}
}

// The same ready result re-submitted after each transient read failure
// never restarts the budget: the second submission's failure counts as the
// second, and the chain pauses at the bound instead of looping forever.
func TestFinishReadyResubmitAccumulatesBudget(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &waitGet{fixture: f, failNext: 0}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	for i := 1; i <= 6; i++ {
		h.failNext = 1
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Count != i || d.Wait.Kind != "remote" {
			t.Fatalf("submission %d must accumulate in one chain: %+v", i, d.Wait)
		}
		if i < 6 {
			advanceClock(t, s, waitBackoff(i+1, "remote")+time.Minute)
			j2, err := s.Claim(ctx)
			if err != nil || j2.Claim == "" {
				t.Fatalf("reclaim %d: %+v %v", i, j2, err)
			}
			j = j2
		}
	}
	advanceClock(t, s, waitBackoff(7, "remote")+time.Minute)
	j7, err := s.Claim(ctx)
	if err != nil || j7.Claim == "" {
		t.Fatalf("the due claim re-runs the issue: %+v %v", j7, err)
	}
	h.failNext = 1
	if err := s.Finish(ctx, j7.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "paused" {
		t.Fatalf("the resubmission loop pauses at the bound: %+v", d)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("no write ever ran behind the lost reads: %+v", f)
	}
}

// publishChainHost counts publishes and fails the given 1-based lookup
// invocation, everything else passing through the gated fixture.
type publishChainHost struct {
	*gated
	pubFails int // failing Publish calls before the write lands
	pubs     int
	lookupAt int // the 1-based failing lookup invocation
	lookups  int
}

func (q *publishChainHost) Publish(ctx context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	q.pubs++
	if q.pubFails > 0 {
		q.pubFails--
		return p.PR{}, waitErr("github verify base: dial tcp: lookup api.github.com: no such host")
	}
	return q.gated.Publish(ctx, i, b, h, a, s)
}

func (q *publishChainHost) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	q.lookups++
	if q.lookups == q.lookupAt {
		return p.PR{}, waitErr("github lookup pr: gh: HTTP 503: Service Unavailable")
	}
	return q.gated.Lookup(ctx, id, br)
}

// A publish recovery survives a reconciliation read failing in between:
// the interrupted publish stage keeps its wait (and its accumulated
// count), the round is never returned to the Lead over a lost read, and a
// restart plus a due pass complete the idempotent publish exactly once.
func TestPublishRecoverySurvivesInterspersedReadTransients(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	h := &publishChainHost{gated: &gated{fixture: f}, pubFails: 1, lookupAt: 3}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "publish" || d.Wait.Count != 1 {
		t.Fatalf("the pre-write publish failure arms the publish chain: %+v", d.Wait)
	}
	// The due pass's own reconciliation read fails transiently: the same
	// publish stage's chain grows, and the round stays its own.
	advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "publish" || d.Wait.Count != 2 {
		t.Fatalf("the interspersed read failure stays in the publish chain: %+v", d.Wait)
	}
	if d.Hold != "approval" || d.Delivery == nil {
		t.Fatalf("a lost reconciliation read never returns the round: %+v", d)
	}
	// A restart happens; the due pass then recovers the publish once.
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: s.hosts[pr.Name]}, true)
	if err != nil {
		t.Fatal(err)
	}
	real := s.now
	restarted.now = func() time.Time { return real().Add(waitBackoff(2, "publish") + time.Minute) }
	if _, err := restarted.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if h.pubs != 2 {
		t.Fatalf("the publish re-drove exactly once: %d", h.pubs)
	}
	if f.records != 1 || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the recovered chain completed the delivery: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the completed delivery cleared the chain: %+v", d)
	}
}

// reviewScript scripts the review write: the first call fails before the
// write (nothing issued), the second issues the write and loses its
// result, and the recorded review never becomes visible to the reads.
type reviewScript struct {
	*gated
	calls int
}

func (r *reviewScript) RecordReview(ctx context.Context, pr p.PR, rev p.Review) error {
	r.calls++
	switch r.calls {
	case 1:
		return waitErr("gh: HTTP 429: rate limit exceeded")
	case 2:
		r.records++ // the write was issued; its outcome is unknown
		return writeAttemptedErr("gh: HTTP 503: Service Unavailable")
	}
	return r.gated.RecordReview(ctx, pr, rev)
}

func (r *reviewScript) ReviewRecorded(context.Context, p.PR, p.Review) (bool, error) {
	return false, nil
}

// A proven pre-write review failure retries the write once — the retry
// clears the persisted proof before it writes — and once the write's
// outcome is unknown the chain reconciles read-only: a restart and empty
// reads never re-record, and the exhausted chain pauses for a human.
func TestReviewRetryObeyesProofAndNeverReRecords(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	h := &reviewScript{gated: &gated{fixture: f}}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "review" || d.Wait.Count != 1 {
		t.Fatalf("the pre-write review failure arms the review chain: %+v", d.Wait)
	}
	if h.calls != 1 || h.records != 0 {
		t.Fatalf("the first failure proved no write: %+v", h)
	}
	// The due pass re-drives: the proof is cleared first, the write is
	// issued once and its result is lost.
	advanceClock(t, s, waitBackoff(1, "review")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if h.calls != 2 || h.records != 1 {
		t.Fatalf("the retry issued the write exactly once: %+v", h)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 2 {
		t.Fatalf("the lost write result reconciles on the chain: %+v", d.Wait)
	}
	if d.Hold == "needs_input" && d.Wait == nil {
		t.Fatalf("an unknown write result is not a blunt human stop: %+v", d)
	}
	// A restart happens mid-reconciliation; the empty reads never re-write.
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	real := s.now
	restarted.now = func() time.Time { return real().Add(waitBackoff(2, "review") + time.Minute) }
	if _, err := restarted.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if h.calls != 2 || h.records != 1 {
		t.Fatalf("an unknown receipt is never written again: calls=%d records=%d", h.calls, h.records)
	}
	// The chain keeps reconciling read-only until the retries are spent, then
	// pauses for a human with the facts kept.
	for i := 3; i <= 7; i++ {
		advanceClock(t, restarted, waitBackoff(i, "review")+time.Minute)
		if _, err := restarted.Claim(ctx); err != nil {
			t.Fatal(err)
		}
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if h.calls != 2 {
		t.Fatalf("no write past the unknown receipt: calls=%d", h.calls)
	}
	if d.Hold != "paused" {
		t.Fatalf("the exhausted reconciliation pauses for a human: %+v", d)
	}
	if !strings.Contains(d.Detail, "人工") {
		t.Fatalf("the pause names the human handoff: %q", d.Detail)
	}
	if d.Delivery == nil || d.Delivery.Pending != "review" {
		t.Fatalf("the unknown review receipt keeps its marker through the pause: %+v", d.Delivery)
	}
}

// reviewLostReads fails the review reconciliation reads (the lookup, then
// the recorded-review check) transiently before they answer empty: the
// shape of a crash-window record whose write outcome nobody saw.
type reviewLostReads struct {
	*gated
	lookups    int
	rechecks   int
	failLookup int
	failCheck  int
}

func (r *reviewLostReads) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	r.lookups++
	if r.failLookup > 0 {
		r.failLookup--
		return p.PR{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return r.gated.Lookup(ctx, id, br)
}

func (r *reviewLostReads) ReviewRecorded(ctx context.Context, pr p.PR, rev p.Review) (bool, error) {
	r.rechecks++
	if r.failCheck > 0 {
		r.failCheck--
		return false, waitErr("gh: HTTP 429: rate limit exceeded")
	}
	return false, nil
}

// A pending review whose receipt nobody saw — the record holds no proof
// that the write may repeat — reconciles read-only across a restart: zero
// review writes, no blunt human stop while the reads may recover, and the
// exhausted chain pauses for a human.
func TestReviewUnknownReceiptReconcilesWithoutRewrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		failLookup, failC bool
	}{
		{"first lookup transient", true, false},
		{"first recorded-read transient", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			h := &reviewLostReads{gated: &gated{fixture: f}, failLookup: boolInt(tc.failLookup), failCheck: boolInt(tc.failC)}
			s.hosts[pr.Name] = h
			ctx := t.Context()
			f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
			d := decision{Hold: "needs_input", Detail: "Recording review",
				Delivery: &delivery{Issue: "opaque", Pending: "review",
					PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
					Review: p.Review{Decision: "approve", Digest: digest(f.issues[0])}}}
			if err := d.save(ctx, pr, "opaque"); err != nil {
				t.Fatal(err)
			}
			// The first reconciliation read fails transiently; the chain arms.
			if _, err := s.Claim(ctx); err != nil {
				t.Fatal(err)
			}
			d = readDecisionOr(t, ctx, pr, "opaque")
			if d.Wait == nil || d.Wait.Kind != "review" || d.Wait.Count != 1 {
				t.Fatalf("the lost reconciliation read arms the chain: %+v", d.Wait)
			}
			if f.records != 0 {
				t.Fatalf("a lost read never wrote: %+v", f)
			}
			// A restart happens; the second read answers empty: without the
			// write proof the record is never re-written — it keeps
			// reconciling read-only on the schedule.
			restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
			if err != nil {
				t.Fatal(err)
			}
			real := s.now
			restarted.now = func() time.Time { return real().Add(waitBackoff(1, "review") + time.Minute) }
			if _, err := restarted.Claim(ctx); err != nil {
				t.Fatal(err)
			}
			if f.records != 0 {
				t.Fatalf("an unknown review receipt is never re-written: %+v", f)
			}
			d = readDecisionOr(t, ctx, pr, "opaque")
			if d.Hold == "needs_input" && d.Wait == nil {
				t.Fatalf("one empty read is not a blunt human stop: %+v", d)
			}
			if d.Wait == nil || d.Wait.Count != 2 {
				t.Fatalf("the empty read stays in the read-only chain: %+v", d.Wait)
			}
			// The next due reconciliation still runs after a long queue
			// delay. Exhaust the remaining retries with the receipt intact.
			advanceClock(t, restarted, 73*time.Minute)
			for n := 3; n <= maxWaitCount+1; n++ {
				if _, err := restarted.Claim(ctx); err != nil {
					t.Fatal(err)
				}
				d = readDecisionOr(t, ctx, pr, "opaque")
				if d.Wait == nil || d.Wait.Count != n || (d.Hold == "paused") != (n > maxWaitCount) {
					t.Fatalf("reconciliation attempt %d: hold=%q wait=%+v", n, d.Hold, d.Wait)
				}
				advanceClock(t, restarted, waitBackoff(n, "review")+time.Second)
			}
			if f.records != 0 {
				t.Fatalf("zero review writes through the whole chain: %+v", f)
			}
			if d.Hold != "paused" || !strings.Contains(d.Detail, "人工") {
				t.Fatalf("the exhausted chain pauses for a human: %+v", d)
			}
			if d.Delivery == nil || d.Delivery.Pending != "review" {
				t.Fatalf("the unknown receipt keeps its marker: %+v", d.Delivery)
			}
		})
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// reviewChainHost fails the given 1-based lookup invocation and the given
// number of leading RecordReview calls, everything else passing through.
type reviewChainHost struct {
	*gated
	failBase bool
	recFails int // failing RecordReview calls before the write lands
	recs     int
	lookupAt int // the 1-based failing lookup invocation
	lookups  int
}

func (r *reviewChainHost) Base(ctx context.Context) (string, error) {
	if r.failBase {
		r.failBase = false
		return "", waitErr("target unavailable")
	}
	return r.gated.Base(ctx)
}

func (r *reviewChainHost) RecordReview(ctx context.Context, pr p.PR, v p.Review) error {
	r.recs++
	if r.recFails > 0 {
		r.recFails--
		return waitErr("gh: HTTP 503: Service Unavailable")
	}
	return r.gated.RecordReview(ctx, pr, v)
}

func (r *reviewChainHost) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	r.lookups++
	if r.lookups == r.lookupAt {
		return p.PR{}, waitErr("github lookup pr: gh: HTTP 503: Service Unavailable")
	}
	return r.gated.Lookup(ctx, id, br)
}

// A proven pre-write review wait survives an interspersed reconciliation
// read failure: the proof says the write never issued and a lost read
// cannot invalidate it, so the due pass re-drives the write exactly once.
func TestReviewProofSurvivesInterspersedReadTransient(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &reviewChainHost{gated: &gated{fixture: f}, recFails: 1, lookupAt: 3}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "review" {
		t.Fatalf("the pre-write failure arms the review chain: %+v", d.Wait)
	}
	advanceClock(t, s, waitBackoff(1, "review")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "review" || d.Wait.Count != 2 {
		t.Fatalf("the interspersed read failure stays in the review chain: %+v", d.Wait)
	}
	if f.records != 0 {
		t.Fatalf("the lost read never wrote: %+v", f)
	}
	// A stale PR base requires another read before the retry can write.
	f.pr.Base = "old"
	h.failBase = true
	advanceClock(t, s, waitBackoff(2, "review")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || !d.Wait.Rewrite || d.Wait.Kind != "review" || d.Wait.Count != 3 || f.records != 0 {
		t.Fatalf("the failed target read must preserve the review retry: %+v", d.Wait)
	}
	// The due pass re-drives the write exactly once and completes.
	advanceClock(t, s, waitBackoff(3, "review")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if h.recs != 2 || f.records != 1 || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the proven retry wrote once and completed: recs=%d %+v", h.recs, f)
	}
}

// A merge write whose confirmation read failed transiently reconciles on
// the persisted chain: the merge is never re-issued, and the due pass
// completes the delivery by reading.
func TestMergeConfirmReadTransientWaitsReadOnly(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &confirmLost{gated: &gated{fixture: f}, fail: 1}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("the merge landed; only its confirmation read is lost: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold == "needs_input" && d.Wait == nil {
		t.Fatalf("a lost confirmation read is not a blunt human stop: %+v", d)
	}
	if d.Wait == nil {
		t.Fatalf("the lost confirmation read arms the merge chain: %+v", d)
	}
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("the merge is never issued twice: %+v", f)
	}
	if f.closes != 1 {
		t.Fatalf("the due pass completed the close by reading: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the delivery completed: %+v", d)
	}
}

// confirmLost fails the PR lookup with a typed transient cause once, after
// the merge landed: the write was issued, its confirmation read is lost.
type confirmLost struct {
	*gated
	fail int
}

func (c *confirmLost) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	if c.fail > 0 && c.pr.Merged {
		c.fail--
		return p.PR{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return c.gated.Lookup(ctx, id, br)
}

// publishLostAfterWrite lands the publish write and then loses both its
// result and the first confirmation read: the write was issued, the
// outcome is unknown until the reads recover.
type publishLostAfterWrite struct {
	*gated
	down       int
	publishes  int
	lookupDown int
}

func (q *publishLostAfterWrite) Publish(ctx context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	q.publishes++
	pr, err := q.gated.Publish(ctx, i, b, h, a, s)
	if q.down > 0 {
		q.down--
		return p.PR{}, writeAttemptedErr("gh: HTTP 503: Service Unavailable")
	}
	return pr, err
}

func (q *publishLostAfterWrite) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	if q.lookupDown > 0 && q.pr.ID != "" {
		q.lookupDown--
		return p.PR{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return q.gated.Lookup(ctx, id, br)
}

// A publish whose write was issued but whose result and first confirmation
// read are both lost keeps the pending receipt and reconciles read-only:
// the publish never replays, and the recovered read completes the chain.
func TestPublishAttemptedWriteWaitsReadOnly(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &publishLostAfterWrite{gated: &gated{fixture: f}, down: 1, lookupDown: 1}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if h.publishes != 1 {
		t.Fatalf("the publish was issued exactly once: %+v", h)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold == "needs_input" && d.Wait == nil {
		t.Fatalf("an unknown publish result is not a blunt human stop: %+v", d)
	}
	if d.Wait == nil || d.Delivery == nil || d.Delivery.Pending != "publish" {
		t.Fatalf("the unknown receipt keeps its pending marker on the chain: %+v", d)
	}
	advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if h.publishes != 1 || f.records != 1 || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the recovered read completed the chain without a replay: publishes=%d %+v", h.publishes, f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the delivery completed: %+v", d)
	}
}

// gateLookupLost fails the recovery lookup once, after the PR exists: the
// resting manual gate's own reconciliation read.
type gateLookupLost struct {
	*gated
	down int
}

func (g *gateLookupLost) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	if g.down > 0 && g.pr.ID != "" {
		g.down--
		return p.PR{}, waitErr("github lookup pr: gh: HTTP 503: Service Unavailable")
	}
	return g.gated.Lookup(ctx, id, br)
}

// A resting manual approval whose reconciliation read failed once shows
// its approval gate again once the reads recover: the stale wait goes, the
// human approves, and nothing ever auto-approves.
func TestRestingApprovalClearsSpentWait(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	lk := &gateLookupLost{gated: &gated{fixture: f}, down: 1}
	s.hosts[pr.Name] = lk
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Delivery.Authorized || d.Wait != nil {
		t.Fatalf("the candidate rests at the manual gate: %+v", d)
	}
	// One pass whose reconciliation read fails arms the wait.
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.merges != 0 {
		t.Fatalf("a lost read never merges: %+v", f)
	}
	// The due pass's read succeeds and confirms the exact candidate still
	// rests at the gate: the wait goes and the approval is visible again.
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("the recovery never auto-approves: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait != nil || d.Hold != "approval" {
		t.Fatalf("the confirmed resting gate clears the spent wait: %+v", d)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "approval" {
		t.Fatalf("the approval gate is visible again: %+v %v", it, err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head, RequestID: "ok"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the human approval completed the delivery: %+v", f)
	}
}

// listFailHost fails the host's issue list with a typed transient cause.
type listFailHost struct {
	*fixture
	fail int
}

func (l *listFailHost) List(ctx context.Context) ([]p.Issue, error) {
	if l.fail > 0 {
		l.fail--
		return nil, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return l.fixture.List(ctx)
}

// A confirmed merge's pending close receipt still reconciles when the
// host's issue list fails transiently: the pass never re-issues the close
// and the delivery completes from the record alone.
func TestCloseReceiptReconcilesWhenListFails(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
	for i := range f.issues {
		f.issues[i].Closed = true
	}
	s.hosts[pr.Name] = &listFailHost{fixture: f, fail: 1}
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking merge",
		Delivery: &delivery{Issue: "opaque", Pending: "close",
			PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx); err == nil {
		t.Fatal("the lost list surfaces as a failed claim round")
	}
	if f.closes != 0 {
		t.Fatalf("the close is never issued twice: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Delivery == nil || d.Delivery.Pending != "" {
		t.Fatalf("the receipt reconciled by reading despite the lost list: %+v", d)
	}
}

// splitListPR serves only the claimable issue on the list and one PR truth
// per issue, so a second issue can claim while the first holds a receipt.
type splitListPR struct {
	*fixture
	keep string
	prs  map[string]p.PR
}

func (l *splitListPR) List(context.Context) ([]p.Issue, error) {
	for _, i := range l.fixture.issues {
		if i.ID == l.keep {
			return []p.Issue{i}, nil
		}
	}
	return nil, nil
}

func (l *splitListPR) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	if pr, ok := l.prs[id]; ok {
		return pr, nil
	}
	return l.fixture.Lookup(ctx, id, br)
}

// A served job never starves a receipt whose issue left the host list: the
// same claim pass both hands out the job and reconciles the receipt, once.
func TestServedJobDoesNotStarveOffListReceipt(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.issues = append(f.issues, p.Issue{ID: "beta", Title: "work2", Body: "goal2"})
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
	for i := range f.issues {
		if f.issues[i].ID == "opaque" {
			f.issues[i].Closed = true
		}
	}
	s.hosts[pr.Name] = &splitListPR{fixture: f, keep: "beta", prs: map[string]p.PR{"beta": {}}}
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking merge",
		Delivery: &delivery{Issue: "opaque", Pending: "close",
			PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "beta" {
		t.Fatalf("the claimable issue is served: %+v %v", j, err)
	}
	if f.closes != 0 {
		t.Fatalf("the close is never issued twice: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" || d.Delivery == nil || d.Delivery.Pending != "" {
		t.Fatalf("the served job did not starve the receipt: %+v", d)
	}
}

// openAfterCloseRead reports the issue closed on the pass's first read and
// open again on the delivery's own re-read: the shape of a flaky platform
// answering differently between two reads of the same closed issue.
type openAfterCloseRead struct {
	*fixture
	gets int
}

func (g *openAfterCloseRead) Get(ctx context.Context, id string) (p.Issue, error) {
	g.gets++
	i, err := g.fixture.Get(ctx, id)
	if err == nil && g.gets >= 1 {
		i.Closed = false
	}
	return i, err
}

// A pending close whose issue was already read closed is never closed a
// second time because a later read reports it open: the issued close
// reconciles by reading, and one contradicting read holds for the human.
func TestCloseReceiptNotReplayedAfterOpenRead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
	for i := range f.issues {
		f.issues[i].Closed = true
	}
	s.hosts[pr.Name] = &openAfterCloseRead{fixture: f}
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking merge",
		Delivery: &delivery{Issue: "opaque", Pending: "close",
			PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
			Review: p.Review{Decision: "approve", Digest: digest(f.issues[0])}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Claim(ctx)
	if f.closes != 0 {
		t.Fatalf("a pending close is never issued again: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || err == nil || !strings.Contains(err.Error(), "still open") {
		t.Fatalf("one contradicting read holds for the human without a replay: %+v %v", d, err)
	}
}

// The wait line is composed inside the diagnostic bound: a long model
// outage summary keeps its tail root cause through the stored reason and
// the Item.Reply rendering, never cut away by a head truncation.
func TestModelWaitReasonKeepsTailCause(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	padding := strings.Repeat("上游网关返回 502，第 1 次重试仍然失败，", 45)
	summary := "模型服务暂时不可用，本次执行已自动暂停；系统将按退避计划自动重新领取并继续，无需人工介入。\n原因：" +
		padding + "gh: HTTP 429: rate limit exceeded\n已写入执行记录的过程与结论会保留；尚未记录的进行中工作不会保留，恢复后的执行从已保存的记录继续。"
	wait := p.Result{Status: "wait", Summary: summary}
	if err := s.Finish(ctx, j.Claim, wait); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil {
		t.Fatal("the model wait armed")
	}
	if !strings.Contains(d.Wait.Reason, "HTTP 429: rate limit exceeded") {
		t.Fatalf("the stored reason keeps the tail root cause: %q", d.Wait.Reason)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" {
		t.Fatalf("the wait is queryable: %+v %v", it, err)
	}
	// The queryable line and the reply both render the short Chinese
	// summary instead of the raw English error. The raw redacted cause
	// stays verbatim in the stored wait record and in the audit trail —
	// only the display projection is summarized.
	for _, shown := range []string{it.Detail, it.Reply()} {
		if !strings.Contains(shown, "速率限制") || strings.Contains(shown, "HTTP 429: rate limit exceeded") {
			t.Fatalf("the display projection renders the transient summary: %q", shown)
		}
	}
}

// A resumed run that records a fresh reviewer round for the same candidate
// and re-delivers it never restarts the wait chain: one new formal record
// does not prove the remote read recovered, so every re-delivery's
// transient failure counts in the same chain until the bound pauses it.
func TestFinishReadyStructuredRoundAccumulates(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &waitGet{fixture: f, failNext: 0}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	submit := func(j p.Job, n int, wantPaused bool) {
		rev := r.Review
		rev.Round = n
		rev.Reviewer, rev.Guidance = "reviewer", "g1"
		if err := s.recordRound(ctx, j.Claim, rev); err != nil {
			t.Fatalf("round %d: %v", n, err)
		}
		r2 := r
		r2.Review = rev
		h.failNext = 1
		if err := s.Finish(ctx, j.Claim, r2); err != nil {
			t.Fatal(err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if wantPaused {
			if d.Hold != "paused" {
				t.Fatalf("the re-recorded candidate's chain pauses at the bound: %+v", d)
			}
			return
		}
		if d.Wait == nil || d.Wait.Count != n || d.Wait.Kind != "remote" {
			t.Fatalf("submission %d must accumulate in one chain: %+v", n, d.Wait)
		}
	}
	submit(j, 1, false)
	for n := 2; n <= 6; n++ {
		advanceClock(t, s, waitBackoff(n, "remote")+time.Minute)
		jn, err := s.Claim(ctx)
		if err != nil || jn.Claim == "" {
			t.Fatalf("reclaim %d: %+v %v", n, jn, err)
		}
		submit(jn, n, false)
	}
	advanceClock(t, s, waitBackoff(7, "remote")+time.Minute)
	j7, err := s.Claim(ctx)
	if err != nil || j7.Claim == "" {
		t.Fatalf("the due claim re-runs the issue: %+v %v", j7, err)
	}
	submit(j7, 7, true)
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("no write ever ran behind the lost reads: %+v", f)
	}
}

// A queue head already holding a publish-stage wait keeps that stage when
// the head's own issue read fails transiently: the lane's reconciliation
// read serves the armed step, and the publish recovery is never relabeled
// into a queue wait that would lose it.
func TestLaneHeadTransientKeepsPublishStep(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &waitGet{fixture: f, failNext: 0}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking PR publication",
		Wait:     &extWait{Kind: "publish", Reason: "lost read", Count: 1, First: s.now(), Next: s.now().Add(-time.Minute)},
		Lane:     &laneSlot{Stage: lanePublish, Issue: "opaque"},
		Delivery: &delivery{Issue: "opaque", Pending: "publish", PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	h.failNext = 1
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Kind != "publish" || d.Wait.Count != 2 {
		t.Fatalf("the head read failure stays in the publish chain: %+v", d.Wait)
	}
	if d.Delivery == nil || d.Delivery.Pending != "publish" {
		t.Fatalf("the receipt keeps its marker: %+v", d.Delivery)
	}
}
