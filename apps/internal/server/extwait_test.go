package server

// The persisted auto-wait chain: typed transient external failures — the
// merge gate's own reads hitting a rate limit, hosted CI still running,
// lost recovery reads, model service quota — enter a backoff that the
// decision record persists across restarts. While it runs the claim is
// released and the lane order kept, the reason, count and next retry are
// queryable without manufacturing a human to-do, and exhaustion of the
// recovery window pauses the issue for a human while leaving a clean
// resume. A transient read failure must never read as a merge that was
// already called.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// waitErr is the typed transient failure a fake host returns, the shape of
// a rate limit or outage the real gh-based host reports.
type waitErr string

func (e waitErr) Error() string   { return string(e) }
func (e waitErr) Transient() bool { return true }

// waitMerge fails the merge gate's own reads with a typed transient cause
// for the first fail invocations and never records a write: the shape of a
// 429 seen while reading the PR state, before any merge command ran.
type waitMerge struct {
	*gated
	fail  int
	calls int
}

func (w *waitMerge) Merge(ctx context.Context, pr p.PR) error {
	w.calls++
	if w.fail > 0 {
		w.fail--
		return waitErr("github verify merge state: gh: HTTP 429: rate limit exceeded")
	}
	return w.gated.Merge(ctx, pr)
}

// countingGated counts every merge-gate drive, whatever the verdict.
type countingGated struct {
	*gated
	drives int
}

func (c *countingGated) Merge(ctx context.Context, pr p.PR) error {
	c.drives++
	return c.gated.Merge(ctx, pr)
}

func advanceClock(t *testing.T, s *Server, d time.Duration) {
	t.Helper()
	real := s.now
	s.now = func() time.Time { return real().Add(d) }
}

// A transient failure of the merge gate's own reads proves no write was
// issued: the pre-merge state is restored (never a false "merge called"),
// the backoff is persisted across a restart, the remote is left alone
// until the wait is due, and the due pass re-drives the same delivery.
func TestMergeReadTransientWaitsInsteadOfMarkingMergeCalled(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	w := &waitMerge{gated: &gated{fixture: f}, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	seedQueueFailures(t, pr, 2, j.Base)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Drifts != 2 || d.DriftBase != j.Base {
		t.Fatalf("a transient pre-write read preserves queue failures: %+v", d)
	}
	if w.calls != 1 || f.merges != 0 {
		t.Fatalf("the gate read ran once without any write: calls=%d %+v", w.calls, f)
	}
	if d.Delivery == nil || d.Delivery.Pending == "merge" {
		t.Fatalf("a read failure must never be marked as a merge call: %+v", d.Delivery)
	}
	if d.Hold != "approval" || !d.Delivery.Authorized {
		t.Fatalf("the approval receipt stays live for the re-drive: %+v", d)
	}
	if d.Wait == nil || d.Wait.Kind != "merge" || d.Wait.Count != 1 {
		t.Fatalf("the wait is armed once: %+v", d.Wait)
	}
	if d.Handoff != nil {
		t.Fatalf("the round is not returned to the Lead: %+v", d.Handoff)
	}
	// A restarted Server reads the same persisted backoff from the
	// decision record and stays quiet until it is due.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: w}, true)
	if err != nil {
		t.Fatal(err)
	}
	if job, err := s2.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if w.calls != 1 {
		t.Fatalf("the remote is not read again before the wait is due: %d", w.calls)
	}
	advanceClock(t, s2, 45*time.Second)
	if job, err := s2.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if w.calls != 2 || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the due pass re-drives the same delivery once: calls=%d %+v", w.calls, f)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Wait != nil || d.Drifts != 0 || d.DriftBase != "" {
		t.Fatalf("a completed delivery clears the wait and queue failures: %+v", d)
	}
}

// Hosted CI pending: the first observation backs off a positive interval
// like every other waitable failure, further observations double it, and
// the wait gates every drive in between — the merge gate is not hammered
// while CI runs, and the lane position is kept so later candidates cannot
// merge ahead.
func TestHostedChecksBackOffBetweenDrives(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	cg := &countingGated{gated: &gated{fixture: f, state: "pending"}}
	s.hosts[pr.Name] = cg
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "blocked" || d.Delivery.Pending != "checks" {
		t.Fatalf("the blocked state is unchanged: %+v", d)
	}
	// The first observation re-drives once its positive backoff is due.
	advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if cg.drives != 2 {
		t.Fatalf("the first pending observation re-drives at once, got %d", cg.drives)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 2 || !s.now().Before(d.Wait.Next) {
		t.Fatalf("the second observation backs off: %+v", d.Wait)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if cg.drives != 2 {
		t.Fatalf("the backoff gates the pass before it is due: %d", cg.drives)
	}
	// CI finishes: the due pass continues automatically, in order.
	gate := cg.gated
	gate.state = ""
	advanceClock(t, s, 2*time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the delivery completed on its own: %+v", f)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Wait != nil || d.Lane != nil {
		t.Fatalf("the completed delivery cleared its wait and lane position: %+v", d)
	}
}

// The model-service auto-wait result: the claim is released, the reason,
// count and next retry are queryable without a human to-do, the backoff
// survives a restart, the due claim re-runs the issue, and repeated
// failures beyond the recovery window pause it for a human while a resume
// keeps working.
func TestModelWaitHoldsAndResumes(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	wait := p.Result{Status: "wait", Summary: "模型服务 429 限流，请稍后重试"}
	if err := s.Finish(ctx, j.Claim, wait); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" {
		t.Fatalf("the auto-wait is visible and not a human to-do: %+v %v", it, err)
	}
	if !strings.Contains(it.Detail, "第 1 次") || !strings.Contains(it.Detail, "429") || !strings.Contains(it.Detail, "自动") {
		t.Fatalf("reason, count and automatic nature are queryable: %q", it.Detail)
	}
	raw, _ := json.Marshal(readDecisionOr(t, ctx, pr, j.Issue.ID))
	if strings.Contains(string(raw), j.Claim) {
		t.Fatalf("the persisted wait never leaks the claim: %s", raw)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatalf("the backoff gates the claim: %+v %v", job, err)
	}
	advanceClock(t, s, 45*time.Second)
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" || j2.Issue.ID != j.Issue.ID {
		t.Fatalf("the due claim re-runs the issue: %+v %v", j2, err)
	}
	// The count persists across claims and restarts: after the recovery
	// window the issue pauses for a human instead of looping. Each round
	// advances the clock past the previous claim's lease and to the next
	// retry due time.
	for i := 2; i <= 7; i++ {
		delay := waitBackoff(i, "model")
		// The simulated retry rhythm stays inside the recovery window so
		// the count bound — not the wall clock — is what pauses the chain
		// on the seventh model round.
		if delay > 17*time.Minute {
			delay = 17 * time.Minute
		}
		if delay < ttl+2*time.Second {
			delay = ttl + 2*time.Second
		}
		advanceClock(t, s, delay)
		s3, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: s.hosts[pr.Name]}, true)
		if err != nil {
			t.Fatal(err)
		}
		s3.now = s.now
		jj, err := s3.Claim(ctx)
		if err != nil || jj.Claim == "" {
			t.Fatalf("claim %d: %+v %v", i, jj, err)
		}
		if err := s3.Finish(ctx, jj.Claim, wait); err != nil {
			t.Fatal(err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if i < 7 {
			if d.Hold != "" || d.Wait == nil || d.Wait.Count != i {
				t.Fatalf("wait %d persists: hold=%q %+v", i, d.Hold, d.Wait)
			}
		} else {
			if d.Hold != "paused" {
				t.Fatalf("beyond the recovery window the issue pauses: %+v", d)
			}
			if !strings.Contains(d.Detail, "人工") {
				t.Fatalf("the pause names the human decision: %q", d.Detail)
			}
		}
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	// The human resume keeps working: the issue is claimable again.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "限流已解除"}); err != nil {
		t.Fatal(err)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim == "" {
		t.Fatalf("the resumed issue claims again: %+v %v", job, err)
	}
}

// A publish whose read phase fails transiently never starts a write and
// never returns the round to the Lead: the approval receipt waits out the
// backoff and the due pass completes the idempotent publish — no model
// round repeats, no PR duplicates.
func TestPublishTransientWaitsAndRepublishes(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitPublish{fixture: f, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if w.publishes != 1 || f.records != 0 {
		t.Fatalf("the publish read failed before any write: %+v", w)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Handoff != nil {
		t.Fatalf("a transient publish failure must not return the round: %+v", d.Handoff)
	}
	if d.Hold != "approval" || d.Delivery.Pending != "" || d.Wait == nil || d.Wait.Kind != "publish" {
		t.Fatalf("the approval waits with the publish receipt: %+v", d)
	}
	advanceClock(t, s, 45*time.Second)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if w.publishes != 2 || f.records != 1 || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the due pass completed the publish chain: publishes=%d %+v", w.publishes, f)
	}
}

type waitPublish struct {
	*fixture
	fail      int
	publishes int
}

func (w *waitPublish) Publish(ctx context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	w.publishes++
	if w.fail > 0 {
		w.fail--
		return p.PR{}, waitErr("github verify base: dial tcp: lookup api.github.com: no such host")
	}
	return w.fixture.Publish(ctx, i, b, h, a, s)
}

// A lost recovery read backs off the same way: the receipt reconciliation
// waits for the persisted backoff instead of re-reading the remote on
// every pass, then reconciles.
func TestRecoverReadTransientWaits(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	fl := &flakyLookup{gated: &gated{fixture: f, state: "pending"}, failAt: 4}
	s.hosts[pr.Name] = fl
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if fl.lookups != 3 {
		t.Fatalf("the claim and the delivery reads read twice each: %d", fl.lookups)
	}
	// The recovery read waits out the persisted backoff like every other
	// drive; the simulated clock moves to it.
	advanceClock(t, s, waitBackoff(2, "checks")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if fl.lookups != 4 {
		t.Fatalf("the recovery read ran on the pass: %d", fl.lookups)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 2 || !s.now().Before(d.Wait.Next) {
		t.Fatalf("the lost recovery read armed the backoff: %+v", d.Wait)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if fl.lookups != 4 {
		t.Fatalf("the remote is not re-read before the wait is due: %d", fl.lookups)
	}
	advanceClock(t, s, time.Minute)
	fl.gated.state = ""
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the due pass reconciled and completed: %+v", f)
	}
}

type flakyLookup struct {
	*gated
	failAt  int // exactly this invocation fails transiently
	lookups int
}

func (l *flakyLookup) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	l.lookups++
	if l.lookups == l.failAt {
		return p.PR{}, waitErr("github lookup pr: gh: HTTP 503: Service Unavailable")
	}
	return l.gated.Lookup(ctx, id, br)
}

// Hosted CI pending beyond the recovery window pauses for a human,
// releases the lane position, and the resume re-drives the delivery chain
// from the recorded receipt — no blind rewrite.
func TestChecksWaitWindowPausesForHuman(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	cg := &countingGated{gated: &gated{fixture: f, state: "pending"}}
	s.hosts[pr.Name] = cg
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(err, job)
		}
		advanceClock(t, s, 17*time.Minute)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "paused" || d.Lane != nil {
		t.Fatalf("the exhausted wait paused the issue and released the lane: %+v", d)
	}
	if d.Delivery == nil || d.Delivery.PR.ID == "" {
		t.Fatalf("the published candidate's receipt stays for the resume: %+v", d.Delivery)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "CI 已恢复"}); err != nil {
		t.Fatal(err)
	}
	cg.gated.state = ""
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the resumed delivery completed: %+v", f)
	}
}

// readDecisionOr is readDecision with a fatal wrap for multi-step tests.
func readDecisionOr(t *testing.T, ctx context.Context, pr p.Project, id string) decision {
	t.Helper()
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
