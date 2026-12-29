package server

// The write-receipt red lines of the recovery pass: an unknown publish
// receipt is never replayed from one empty lookup, a pending close is never
// closed a second time, a transient read after an issued write waits out
// the persisted backoff instead of degrading into a human question, a
// paused record is never auto-recovered behind the human's back, and the
// lane head's reads wait behind the same gates as every other pass.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// countingPublish counts every Publish call, so a replayed write can never
// hide behind an idempotent success.
type countingPublish struct {
	*fixture
	publishes int
}

func (c *countingPublish) Publish(ctx context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	c.publishes++
	return c.fixture.Publish(ctx, i, b, h, a, s)
}

// A record whose publish marker predates the write keeps that marker when
// the read-back cannot confirm the write: one empty lookup proves nothing
// (the list may omit items), so the pass never replays the publish blind.
// It re-reads on the persisted backoff instead (#1100): a legacy record —
// a needs_input hold without a wait — opens its own bounded chain on the
// first pass, and the budget spent it pauses for the human with a visible
// recovery entry, never a silent forever "no action needed" loop.
func TestPublishPendingWithEmptyLookupWaitsThenPauses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{} // the lookup finds no PR at all
	w := &countingPublish{fixture: f}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	now := time.Now()
	s.now = func() time.Time { return now }
	d := decision{Hold: "needs_input", Detail: "Checking PR publication",
		Delivery: &delivery{Pending: "publish", PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	job, err := s.Claim(ctx)
	if job.Claim != "" {
		t.Fatal("no job while the receipt is unconfirmed", job)
	}
	if err != nil {
		t.Fatalf("the bounded re-read chain arms without failing the pass: %v", err)
	}
	if w.publishes != 0 {
		t.Fatalf("an unconfirmed publish receipt is never replayed: %d", w.publishes)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Kind != "publish" || d.Wait.Count != 1 || d.Wait.Rewrite {
		t.Fatalf("the first empty lookup arms a bounded publish chain that proves the write may have landed: %+v", d.Wait)
	}
	if d.Delivery == nil || d.Delivery.Pending != "publish" {
		t.Fatalf("the unknown receipt keeps its pending marker on the chain: %+v", d.Delivery)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "blocked" || it.WaitKind != "publish" {
		t.Fatalf("the bounded verification reads as an automatic wait: %+v %v", it, err)
	}
	// The chain re-reads on its schedule and never replays the write.
	for n := 2; n <= maxWaitCount; n++ {
		now = d.Wait.Next
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		d = readDecisionOr(t, ctx, pr, "opaque")
		if d.Wait == nil || d.Wait.Count != n || (d.Hold == "paused") != (n > maxWaitCount) {
			t.Fatalf("reconciliation retry %d: hold=%q wait=%+v", n, d.Hold, d.Wait)
		}
		if w.publishes != 0 {
			t.Fatalf("retry %d replayed the write: %d", n, w.publishes)
		}
	}
	// The budget spent: the pause names the human recovery entry and the
	// item offers it — never a silent "no action needed" hold.
	now = d.Wait.Next
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" || !strings.Contains(d.Detail, "恢复入口") {
		t.Fatalf("the spent chain pauses with a visible recovery entry: hold=%q detail=%q", d.Hold, d.Detail)
	}
	if w.publishes != 0 {
		t.Fatalf("the pause never replays the write: %d", w.publishes)
	}
	if it, err = s.Item(ctx, pr.Name, "opaque"); err != nil || it.Status != "paused" {
		t.Fatalf("the paused receipt shows the human hold: %+v %v", it, err)
	}
}

// A pending close is reconciled by reading, never by closing again: the
// issue already closed completes silently, an issue still open after the
// issued close is an explicit human case, and a transient read waits out
// the backoff — none of the three issues a second Close.
func TestPendingCloseNeverClosesTwice(t *testing.T) {
	t.Parallel()
	closes := func(t *testing.T, closed bool, failGet bool) {
		s, f, pr, _ := setup(t, false)
		f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
		for i := range f.issues {
			if f.issues[i].ID == "opaque" {
				f.issues[i].Closed = closed
			}
		}
		h := &waitGet{fixture: f, failNext: 0}
		if failGet {
			h.failNext = 1 // the reconciliation read fails transiently once
		}
		s.hosts[pr.Name] = h
		ctx := t.Context()
		d := decision{Hold: "needs_input", Detail: "Checking merge",
			Delivery: &delivery{Pending: "close", PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
		if err := d.save(ctx, pr, "opaque"); err != nil {
			t.Fatal(err)
		}
		job, err := s.Claim(ctx)
		if job.Claim != "" {
			t.Fatal("no job while a close receipt reconciles", job)
		}
		if f.closes != 0 {
			t.Fatalf("a pending close is never closed a second time: %+v", f)
		}
		d = readDecisionOr(t, ctx, pr, "opaque")
		switch {
		case closed:
			if err != nil || d.Hold != "closed" {
				t.Fatalf("the confirmed closure completes the delivery: %+v %v", d, err)
			}
		case failGet:
			if err != nil || d.Wait == nil {
				t.Fatalf("a transient reconciliation read waits out the backoff: %+v %v", d, err)
			}
		default:
			if d.Hold != "needs_input" || err == nil || !strings.Contains(err.Error(), "still open") {
				t.Fatalf("an issued close that did not take holds for the human: %+v %v", d, err)
			}
		}
	}
	t.Run("already closed", func(t *testing.T) { closes(t, true, false) })
	t.Run("reconciliation read transient", func(t *testing.T) { closes(t, false, true) })
	t.Run("close did not take", func(t *testing.T) { closes(t, false, false) })
}

// closeThenLostRead fails the first Get after a successful Close: the write
// was issued, its confirmation read is lost.
type closeThenLostRead struct {
	*fixture
	closed    bool
	failAfter bool
}

func (c *closeThenLostRead) Close(ctx context.Context, id string) error {
	if err := c.fixture.Close(ctx, id); err != nil {
		return err
	}
	c.closed = true
	c.failAfter = true
	return nil
}

func (c *closeThenLostRead) Get(ctx context.Context, id string) (p.Issue, error) {
	if c.failAfter {
		c.failAfter = false
		return p.Issue{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return c.fixture.Get(ctx, id)
}

// A Close whose confirmation read failed transiently keeps the lane
// position (so the closed issue stays reachable even off the host list),
// waits out the persisted backoff, and the due pass completes the delivery
// by reading — never by closing again.
func TestCloseConfirmTransientWaitsThenCompletes(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &closeThenLostRead{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the merge and the close were issued: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil {
		t.Fatalf("the lost closure confirmation armed the wait: %+v", d)
	}
	if d.Hold != "needs_input" || d.Delivery == nil || d.Delivery.Pending != "close" {
		t.Fatalf("the close receipt stays pending: %+v", d)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "closed" && it.Status != "blocked" {
		t.Fatalf("an automatic reconciliation wait is not a human to-do: %+v", it)
	}
	// The due pass reconciles by reading and completes without a second
	// Close.
	advanceClock(t, s, waitBackoff(1, "close")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 1 {
		t.Fatalf("the delivery never closes twice: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil || d.Lane != nil {
		t.Fatalf("the delivery completed from the recorded receipts: %+v", d)
	}
}

// mergeThenLostGet fails the first Get after a successful Merge: the write
// landed, the read that drives the close phase is lost.
type mergeThenLostGet struct {
	*fixture
	merged    bool
	failAfter bool
}

func (m *mergeThenLostGet) Merge(ctx context.Context, pr p.PR) error {
	if err := m.fixture.Merge(ctx, pr); err != nil {
		return err
	}
	m.merged = true
	m.failAfter = true
	return nil
}

func (m *mergeThenLostGet) Get(ctx context.Context, id string) (p.Issue, error) {
	if m.failAfter {
		m.failAfter = false
		return p.Issue{}, waitErr("gh: HTTP 429: rate limit exceeded")
	}
	return m.fixture.Get(ctx, id)
}

// A transient read right after a confirmed merge waits out the backoff
// instead of manufacturing an uncertain human question; the due pass
// finishes the delivery by reading.
func TestPostMergeGetTransientWaitsNotUncertain(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &mergeThenLostGet{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("the merge was issued: %+v", f)
	}
	if f.closes != 0 {
		t.Fatalf("no close followed a lost post-merge read: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil {
		t.Fatalf("the transient post-merge read armed the wait: %+v", d)
	}
	if d.Delivery == nil || d.Delivery.Pending == "close" {
		t.Fatalf("no close was issued before the post-merge read returned: %+v", d.Delivery)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" {
		t.Fatalf("the automatic wait is not a human to-do: %+v", it)
	}
	// The due pass completes the close phase by reading.
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 1 {
		t.Fatalf("the due pass completed the delivery: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil || d.Lane != nil {
		t.Fatalf("the delivery completed: %+v", d)
	}
}

// A paused record is never auto-recovered — not even a pending merge
// receipt. The pass leaves it to the human; the resume drives the same
// reconciliation and completes.
func TestPausedRecordIsNotAutoRecovered(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
	s.hosts[pr.Name] = &countingPublish{fixture: f}
	ctx := t.Context()
	d := decision{Hold: "paused", Detail: "已暂停等待人工处理。",
		Delivery: &delivery{Pending: "merge",
			PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
			Review: p.Review{Decision: "approve", Digest: digest(f.issues[0])}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("a paused record never auto-recovers: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" || d.Delivery == nil || d.Delivery.Pending != "merge" {
		t.Fatalf("the paused record is untouched: %+v", d)
	}
	// The human resume drives the reconciliation once.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", Text: "继续", RequestID: "resume-merge"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("the reconciliation reads, never re-merges: %+v", f)
	}
	if f.closes != 1 {
		t.Fatalf("the resumed reconciliation completed the delivery: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "closed" {
		t.Fatalf("the resumed delivery completed: %+v", d)
	}
}

// The lane head's reads wait behind the same gates as every other pass: a
// running backoff means no remote read at all, and a transient read of the
// due pass arms the same persisted wait.
func TestClaimLaneHeadGetGatedByWait(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
	h := &waitGet{fixture: f, failNext: 0}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking PR publication",
		Wait:     &extWait{Kind: "publish", Reason: "lost read", Count: 1, First: s.now(), Next: s.now().Add(time.Hour)},
		Lane:     &laneSlot{Stage: lanePublish, Issue: "opaque"},
		Delivery: &delivery{Pending: "publish", PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if h.gets != 0 {
		t.Fatalf("a running backoff gates the lane head's read: %d", h.gets)
	}
	// The wait becomes due: the head's read runs and a transient failure
	// arms the next backoff instead of surfacing a raw error.
	d = readDecisionOr(t, ctx, pr, "opaque")
	d.Wait.Next = s.now().Add(-time.Minute)
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	h.failNext = 1
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || !s.now().Before(d.Wait.Next) {
		t.Fatalf("the due head's transient read armed the next backoff: %+v", d.Wait)
	}
}

// pausedPublishReceipt builds the persisted state a spent publish chain
// leaves behind: the human pause with the receipt kept and the pending
// marker preserved.
func pausedPublishReceipt(t *testing.T, ctx context.Context, pr p.Project, hold string) {
	t.Helper()
	d := decision{Hold: hold, Detail: "自动等待 6 次后仍未恢复，已暂停等待人工处理",
		Wait: &extWait{Kind: "publish", Count: maxWaitCount + 1, First: time.Now().Add(-time.Hour), Next: time.Now().Add(-time.Minute)},
		Delivery: &delivery{Pending: "publish", Policy: policy(pr),
			PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
			Review: p.Review{Decision: "approve", Digest: digest(p.Issue{ID: "opaque", Title: "work", Body: "goal"}), Head: seed.head, Base: seed.base, Message: "ok"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
}

// resumeSeedBranch materializes the candidate branch the receipt is bound
// to, so the resume's revalidation finds the local branch unchanged.
func resumeSeedBranch(t *testing.T, pr p.Project) {
	t.Helper()
	gitTest(t, pr.Path, "update-ref", "refs/heads/clickvibe/opaque", seed.head)
}

// The human resume of a paused publish receipt whose fresh lookup still
// finds no PR re-drives the publish once, bound to the exact wait chain
// and candidate (#1100): the read-first publish creates the missing PR —
// never a second one beside a standing PR — and the flag clears, so no
// later automatic failure inherits the human's authorization.
func TestPausedPublishResumeRepublishesStillAbsentReceipt(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{} // the fresh lookup still finds no PR
	w := &countingPublish{fixture: f}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	resumeSeedBranch(t, pr)
	pausedPublishReceipt(t, ctx, pr, "paused")
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", RequestID: "resume-pub"}); err != nil {
		t.Fatal(err)
	}
	if w.publishes != 1 {
		t.Fatalf("the human resume re-drives the missing publish exactly once: %d", w.publishes)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait != nil && d.Wait.Resumed {
		t.Fatalf("the human authorization does not survive its own re-drive: %+v", d.Wait)
	}
	if f.records != 1 || f.pr.ID != "pr" || f.pr.Head != seed.head {
		t.Fatalf("the re-driven publish completed its receipt and review: %+v", f)
	}
	// A later pass continues the chain by reading — never a second publish.
	for range 3 {
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if w.publishes != 1 {
		t.Fatalf("the standing PR is never published beside: %d", w.publishes)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "approval" || d.Delivery.Authorized {
		t.Fatalf("the recovered round rests at its approval hold: %+v", d)
	}
}

// The same resume with the PR now visible (created manually, or visible
// late) confirms the receipt by reading — no write at all — and continues
// the chain (#1100).
func TestPausedPublishResumeConfirmsAppearedPR(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
	w := &countingPublish{fixture: f}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	pausedPublishReceipt(t, ctx, pr, "paused")
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", RequestID: "resume-pub"}); err != nil {
		t.Fatal(err)
	}
	if w.publishes != 0 {
		t.Fatalf("a standing matching PR is confirmed by reading, never published beside: %d", w.publishes)
	}
	if f.records != 1 {
		t.Fatalf("the receipt confirmed and the review recorded: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "approval" {
		t.Fatalf("the recovered round rests at its approval hold: %+v", d)
	}
}
