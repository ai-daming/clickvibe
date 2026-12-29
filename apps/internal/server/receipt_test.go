package server

// The write-receipt red lines of the recovery pass: an unknown publish
// receipt is never replayed from one empty lookup, a pending close is never
// closed a second time, a transient read after an issued write waits out
// the persisted backoff instead of degrading into a human question, a
// paused record is never auto-recovered behind the human's back, and the
// lane head's reads wait behind the same gates as every other pass.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// manualLinkHost counts the recovery pass's reads and serves the host's
// manual-open page, so a pause detail can carry the actionable entry.
type manualLinkHost struct {
	*fixture
	publishes int
	reads     int
	down      int // remaining transient lookup failures
}

func (m *manualLinkHost) Publish(ctx context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	m.publishes++
	return m.fixture.Publish(ctx, i, b, h, a, s)
}

func (m *manualLinkHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	m.reads++
	if m.down > 0 {
		m.down--
		return p.PR{}, waitErr("github lookup pr: gh: HTTP 503: Service Unavailable")
	}
	return m.fixture.Lookup(ctx, id, branch)
}

func (m *manualLinkHost) CreatePRURL(branch string) string {
	return "https://example.test/compare/" + branch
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

// The human resume of a paused publish receipt is strictly read-only
// (#1100): a fresh lookup that still finds no PR never re-drives the
// publish — the issue-keyed lookup cannot prove remote absence, and a
// push could fast-forward a remote branch someone reset. The resume
// instead opens a fresh bounded chain (immediate read, fresh budget),
// and the budget spent it pauses again with the host link the human
// follows to open the PR from the existing candidate by hand.
func TestPausedPublishResumeNeverWritesOnStillAbsentReceipt(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{} // the fresh lookup still finds no PR
	h := &manualLinkHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	resumeSeedBranch(t, pr)
	pausedPublishReceipt(t, ctx, pr, "paused")
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", RequestID: "resume-pub"}); err != nil {
		t.Fatal(err)
	}
	if h.publishes != 0 {
		t.Fatalf("the read-only resume never publishes: %d", h.publishes)
	}
	if h.reads != 1 {
		t.Fatalf("the first resume reads the remote immediately: %d", h.reads)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Kind != "publish" || d.Wait.Count != 1 {
		t.Fatalf("the resume opened a fresh bounded chain, not a re-drive: hold=%q wait=%+v", d.Hold, d.Wait)
	}
	if d.Delivery == nil || d.Delivery.Pending != "publish" {
		t.Fatalf("the unknown receipt keeps its pending marker: %+v", d.Delivery)
	}
	// The fresh chain runs its own bounded schedule and pauses again
	// with the manual-open entry — never a publish.
	now := time.Now()
	s.now = func() time.Time { return now }
	for n := 2; n <= maxWaitCount+1; n++ {
		now = d.Wait.Next
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		d = readDecisionOr(t, ctx, pr, "opaque")
		if h.publishes != 0 {
			t.Fatalf("pass %d replayed the write: %d", n, h.publishes)
		}
	}
	if d.Hold != "paused" {
		t.Fatalf("the spent fresh chain pauses again: %+v", d)
	}
	if !strings.Contains(d.Detail, "手动发起 PR") || !strings.Contains(d.Detail, "Refs #opaque") ||
		!strings.Contains(d.Detail, "https://example.test/compare/clickvibe/opaque") {
		t.Fatalf("the pause carries the host's manual-open entry: %q", d.Detail)
	}
}

// actionEntry posts one Web console action through the real connector and
// server entry without assuming success, so refusal paths stay observable.
func actionEntry(t *testing.T, h http.Handler, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/actions", bytes.NewReader(raw))
	r.SetBasicAuth("admin", "pass")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// pausePublishReceiptViaChain drives a legacy needs_input publish receipt
// through its bounded confirmed-empty chain into the human pause, so the
// public entry tests read the exact pause the Server persists.
func pausePublishReceiptViaChain(t *testing.T, ctx context.Context, s *Server, pr p.Project) {
	t.Helper()
	now := time.Now()
	s.now = func() time.Time { return now }
	d := decision{Hold: "needs_input", Detail: "Checking PR publication",
		Delivery: &delivery{Issue: "opaque", Policy: policy(pr), Pending: "publish",
			PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
			Review: p.Review{Decision: "approve", Digest: digest(p.Issue{ID: "opaque", Title: "work", Body: "goal"}), Head: seed.head, Base: seed.base, Message: "ok"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= maxWaitCount+1; n++ {
		if n > 1 {
			now = d.Wait.Next
		}
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		d = readDecisionOr(t, ctx, pr, "opaque")
	}
	if d.Hold != "paused" || !strings.Contains(d.Detail, "手动发起 PR") {
		t.Fatalf("the bounded chain must end at the manual-open pause: hold=%q detail=%q", d.Hold, d.Detail)
	}
}

// The actual Web action entry drives the read-only resume of a paused
// publish receipt: the discussion item shows the pause with the host's
// manual-open link and issue reference, and the click immediately reads the
// remote without publishing, opening a fresh bounded chain.
func TestPausedPublishResumeActualActionEntry(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{}
	h := &manualLinkHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	pausePublishReceiptViaChain(t, ctx, s, pr)
	h.reads = 0
	web := entryConsole(t, s)
	_, v := entryGet(t, web, "/api/issues/discussion?project=demo&issue=opaque")
	it := v.Item
	if it == nil || it.Status != "paused" || !strings.Contains(it.Detail, "手动发起 PR") ||
		!strings.Contains(it.Detail, "Refs #opaque") ||
		!strings.Contains(it.Detail, "https://example.test/compare/clickvibe/opaque") {
		t.Fatalf("the paused item carries the actionable manual-open entry: %+v", it)
	}
	res := actionEntry(t, web, map[string]any{
		"project": "demo", "issue": "opaque", "action": "resume",
		"expected_status": "paused", "expected_wait_id": "", "head": it.PR.Head,
		"request_id": "web-resume-1100",
	})
	if res.Code != http.StatusOK {
		t.Fatalf("the actual resume click must succeed: HTTP %d %s", res.Code, res.Body)
	}
	if h.publishes != 0 || h.reads != 1 {
		t.Fatalf("the resume reads once and never publishes: publishes=%d reads=%d", h.publishes, h.reads)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Kind != "publish" || d.Wait.Count != 1 {
		t.Fatalf("the resume opens a fresh bounded chain: hold=%q wait=%+v", d.Hold, d.Wait)
	}
	if d.Delivery == nil || d.Delivery.Pending != "publish" {
		t.Fatalf("the unknown receipt keeps its pending marker: %+v", d.Delivery)
	}
	// A second click from the stale paused page — the record has already
	// moved to its bounded automatic wait — is a definite 409 conflict, not
	// an unknown outcome, and reads or writes nothing more.
	stale := actionEntry(t, web, map[string]any{
		"project": "demo", "issue": "opaque", "action": "resume",
		"expected_status": "paused", "expected_wait_id": "", "head": it.PR.Head,
		"request_id": "web-resume-1100-stale",
	})
	if stale.Code != http.StatusConflict {
		t.Fatalf("the old paused-page click conflicts: HTTP %d %s", stale.Code, stale.Body)
	}
	if h.publishes != 0 || h.reads != 1 {
		t.Fatalf("the stale click reads and writes nothing: publishes=%d reads=%d", h.publishes, h.reads)
	}
}

// A stale resume click — one served for an earlier pause the record no
// longer carries — is refused through the real action entry on its wait
// identity before any read or write (#876): it can never act on the newer
// pause.
func TestPausedPublishStaleResumeClickIsRefused(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{}
	h := &manualLinkHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	pausedPublishReceipt(t, ctx, pr, "paused")
	web := entryConsole(t, s)
	res := actionEntry(t, web, map[string]any{
		"project": "demo", "issue": "opaque", "action": "resume",
		"expected_status": "paused", "expected_wait_id": "wait-generation-that-no-longer-exists",
		"request_id": "web-resume-stale",
	})
	if res.Code != http.StatusConflict {
		t.Fatalf("a stale wait identity refuses the resume as 409: HTTP %d %s", res.Code, res.Body)
	}
	if h.publishes != 0 || h.reads != 0 {
		t.Fatalf("the stale click reads and writes nothing: publishes=%d reads=%d", h.publishes, h.reads)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" || d.Wait == nil || d.Wait.Count != maxWaitCount+1 {
		t.Fatalf("the newer pause stays untouched: %+v %+v", d.Hold, d.Wait)
	}
}

// The first resume after a spent publish chain reads the remote immediately
// and a transient failure there opens a fresh bounded retry budget instead
// of inheriting the exhausted wait or pausing at once. No pass publishes.
func TestPausedPublishResumeTransientLookupGetsFreshBoundedBudget(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{}
	h := &manualLinkHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	pausedPublishReceipt(t, ctx, pr, "paused")
	now := time.Now()
	s.now = func() time.Time { return now }
	h.reads, h.down = 0, 1
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", RequestID: "resume-transient"}); err != nil {
		t.Fatal(err)
	}
	if h.publishes != 0 || h.reads != 1 {
		t.Fatalf("the resume reads immediately and never publishes: publishes=%d reads=%d", h.publishes, h.reads)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Kind != "publish" || d.Wait.Count != 1 || d.Wait.Rewrite {
		t.Fatalf("a transient resume failure starts a fresh bounded chain: hold=%q wait=%+v", d.Hold, d.Wait)
	}
	if !strings.Contains(d.Wait.Reason, "503") || !now.Before(d.Wait.Next) {
		t.Fatalf("the transient cause and next retry stay visible: %+v", d.Wait)
	}
	if strings.Contains(d.Detail, "手动发起 PR") {
		t.Fatalf("a transient failure never proves absence or offers manual creation: %q", d.Detail)
	}
	// The fresh budget still runs its full bounded schedule: after the
	// transient test the reachable host reports confirmed absence, and only
	// the spent fresh chain pauses again with the manual-open entry.
	for n := 2; n <= maxWaitCount; n++ {
		now = d.Wait.Next
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		d = readDecisionOr(t, ctx, pr, "opaque")
		if d.Hold != "" || d.Wait == nil || d.Wait.Count != n {
			t.Fatalf("fresh retry %d stays in the bounded auto chain: hold=%q wait=%+v", n, d.Hold, d.Wait)
		}
		if h.publishes != 0 {
			t.Fatalf("retry %d replayed the write: %d", n, h.publishes)
		}
	}
	now = d.Wait.Next
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" || !strings.Contains(d.Detail, "手动发起 PR") {
		t.Fatalf("the spent fresh chain pauses with the manual-open entry: hold=%q detail=%q", d.Hold, d.Detail)
	}
	if h.publishes != 0 {
		t.Fatalf("the fresh chain never publishes: %d", h.publishes)
	}
}

// A chain paused on repeated transient lookup failures never prompts the
// human to create a PR by hand — the failed reads do not prove absence. The
// pending receipt and its bounded diagnostic stay, and the human can resume
// to continue the read-only verification.
func TestPublishPendingTransientLookupPauseNeverPromptsManualCreate(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{}
	h := &manualLinkHost{fixture: f, down: maxWaitCount + 1}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	now := time.Now()
	s.now = func() time.Time { return now }
	d := decision{Hold: "needs_input", Detail: "Checking PR publication",
		Delivery: &delivery{Issue: "opaque", Policy: policy(pr), Pending: "publish",
			PR:     p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"},
			Review: p.Review{Decision: "approve", Digest: digest(p.Issue{ID: "opaque", Title: "work", Body: "goal"}), Head: seed.head, Base: seed.base, Message: "ok"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= maxWaitCount+1; n++ {
		if n > 1 {
			now = d.Wait.Next
		}
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
		d = readDecisionOr(t, ctx, pr, "opaque")
		if n <= maxWaitCount && (d.Hold == "paused" || d.Wait == nil || d.Wait.Count != n) {
			t.Fatalf("transient retry %d stays in the bounded chain: hold=%q wait=%+v", n, d.Hold, d.Wait)
		}
	}
	if d.Hold != "paused" || d.Delivery == nil || d.Delivery.Pending != "publish" {
		t.Fatalf("the transient chain pauses with its receipt kept: %+v", d)
	}
	if strings.Contains(d.Detail, "手动发起 PR") || strings.Contains(d.Detail, "https://example.test") {
		t.Fatalf("an unproven absence never offers manual PR creation: %q", d.Detail)
	}
	if !strings.Contains(d.Detail, "503") {
		t.Fatalf("the transient cause stays diagnosable: %q", d.Detail)
	}
	if h.publishes != 0 {
		t.Fatalf("transient reads never replay the publish: %d", h.publishes)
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
