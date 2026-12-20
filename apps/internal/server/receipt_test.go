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
// (the list may omit items), so the pass holds for human reconciliation and
// never replays the publish blind.
func TestPublishPendingWithEmptyLookupNeverReplays(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{} // the lookup finds no PR at all
	w := &countingPublish{fixture: f}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking PR publication",
		Delivery: &delivery{Pending: "publish", PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	job, err := s.Claim(ctx)
	if job.Claim != "" {
		t.Fatal("no job while the receipt is unconfirmed", job)
	}
	if err != nil && !strings.Contains(err.Error(), "publish receipt unconfirmed") {
		t.Fatalf("the bounded cause surfaces: %v", err)
	}
	if w.publishes != 0 {
		t.Fatalf("an unconfirmed publish receipt is never replayed: %d", w.publishes)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" {
		t.Fatalf("the unconfirmed receipt holds for reconciliation: %+v", d)
	}
	if !strings.Contains(d.Detail, "publish") {
		t.Fatalf("the bounded cause names the interrupted step: %q", d.Detail)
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
