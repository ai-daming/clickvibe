package audit

// Tests for the daemon-owned asynchronous dispatcher: a milestone POST held
// open on GitHub must never block the caller, review/merged milestones queue
// durably in SQLite (strict FIFO, nothing sheds them, restart recovery), the
// closure queue sheds overflow with an explicit safe loss line, shutdown
// drains with a bound, and the durable claim-before-POST with no retries
// must hold on timeout paths.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// gatedHost is the audit.GitHub double for dispatch tests: every POST
// signals it entered, then holds until released (or its context is
// cancelled), and records completed bodies in posting order.
type gatedHost struct {
	mu      sync.Mutex
	tries   int
	bodies  []string
	entered chan struct{}
	release chan struct{}
	letGo   sync.Once
}

func newGatedHost() *gatedHost {
	return &gatedHost{entered: make(chan struct{}, 16), release: make(chan struct{})}
}

func (g *gatedHost) PostComment(ctx context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
	g.mu.Lock()
	g.tries++
	g.mu.Unlock()
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-ctx.Done():
		return github.Comment{}, ctx.Err()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bodies = append(g.bodies, body)
	return github.Comment{ID: int64(len(g.bodies)), Body: body}, nil
}

func (g *gatedHost) openTheGate() { g.letGo.Do(func() { close(g.release) }) }

func (g *gatedHost) attempts() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tries
}

func (g *gatedHost) posts() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.bodies...)
}

// captureDispatchLines constructs a dispatcher whose safe loss lines are
// captured, returning the dispatcher and a snapshot reader. The capture
// callback is installed by newDispatcher before the worker goroutine starts
// — logf is immutable for the dispatcher's lifetime — so capturing never
// races the loop that emits the warnings.
func captureDispatchLines(parent context.Context, publisher *Publisher,
	capacity int) (*Dispatcher, func() []string) {
	var mu sync.Mutex
	var lines []string
	d := newDispatcher(parent, publisher, capacity, func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	})
	return d, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func waitForDispatchSignal(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitForDispatchPosts(t *testing.T, g *gatedHost, n int, what string) []string {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if g.attempts() == n && len(g.posts()) == n {
			return g.posts()
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s: attempts=%d posts=%d", what, g.attempts(), len(g.posts()))
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func testPR(number int, head string) merge.PullRequest {
	return merge.PullRequest{Number: number, HeadSHA: head, HeadBranch: "cv/issue-6",
		BaseBranch: "main", URL: fmt.Sprintf("https://github.com/%s/pull/%d", testRepo, number)}
}

func testVerdict() *review.Verdict {
	return &review.Verdict{Decision: review.Approve, Summary: "approved by the dispatcher fixture"}
}

// TestDispatcherPostsAsynchronouslyInEnqueueOrder is the F2 core at the
// dispatcher level: while the first milestone POST is held open by GitHub,
// both Sink calls still return immediately, the queued merged milestone is
// not attempted behind the stall, and on release the milestones post exactly
// once in enqueue order (review before merged).
func TestDispatcherPostsAsynchronouslyInEnqueueOrder(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gated := newGatedHost()
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: gated}, 0)
	t.Cleanup(func() { _ = d.Close() })
	repo := testRepoConfig(false)

	start := time.Now()
	d.Review(ctx, repo, task, 1, 81, testPR(17, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), testVerdict())
	d.Merged(ctx, repo, task, testPR(17, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("enqueueing milestones waited %v for external I/O", elapsed)
	}
	// The review POST entered GitHub and is held there: one attempt, zero
	// completed bodies, the merged milestone still queued behind it.
	waitForDispatchSignal(t, gated.entered, "the review POST entering GitHub")
	if gated.attempts() != 1 || len(gated.posts()) != 0 {
		t.Fatalf("held review POST state: attempts=%d bodies=%d", gated.attempts(), len(gated.posts()))
	}
	gated.openTheGate()
	posts := waitForDispatchPosts(t, gated, 2, "review and merged milestones in order")
	if kind, key := markerKind(posts[0]); kind != "review" || key != "review/run=81" {
		t.Fatalf("first post = %s/%s, want review/run=81", kind, key)
	}
	if kind, key := markerKind(posts[1]); kind != "merged" ||
		key != "merge/pr=17:head=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("second post = %s/%s, want the merged milestone after the review", kind, key)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close after drain: %v", err)
	}
}

// TestDispatcherShedsOverflowWithSafeLoss exercises the closure queue behind
// a held POST: the overflowing reconcile closure is shed before any claim
// exists, the loss is one single-line warning carrying only the task identity
// and kind, and the durable milestones still post without duplication —
// review/merged never occupy (or shed from) the bounded closure queue.
func TestDispatcherShedsOverflowWithSafeLoss(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gated := newGatedHost()
	d, lines := captureDispatchLines(ctx, &Publisher{Store: db, GitHub: gated}, 1)
	t.Cleanup(func() { _ = d.Close() })
	repo := testRepoConfig(false)

	// The worker occupies itself with a held review POST. The merged
	// milestone is durable — it waits in SQLite, never in the bounded
	// closure queue — and the first reconcile closure fills that queue's
	// single slot.
	d.Review(ctx, repo, task, 1, 81, testPR(17, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), testVerdict())
	waitForDispatchSignal(t, gated.entered, "the review POST entering GitHub")
	d.Merged(ctx, repo, task, testPR(17, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	d.enqueue(task, kindReconcile, func(context.Context) {})
	if admitted := d.enqueue(task, kindReconcile, func(context.Context) {}); admitted {
		t.Fatal("overflow was admitted past the bounded queue")
	}
	gated.openTheGate()
	posts := waitForDispatchPosts(t, gated, 2, "the two durable milestones")
	if n := gated.attempts(); n != 2 {
		t.Fatalf("attempts = %d, want exactly the two durable milestones", n)
	}
	for _, body := range posts {
		if kind, _ := markerKind(body); kind == "reconcile" {
			t.Fatalf("the shed milestone was attempted anyway: %.200s", body)
		}
	}
	if kind, key := markerKind(posts[0]); kind != "review" || key != "review/run=81" {
		t.Fatalf("first post = %s/%s, want the held review before the durable merged", kind, key)
	}
	logged := lines()
	if len(logged) != 1 {
		t.Fatalf("shed warnings = %q, want exactly one safe loss line", logged)
	}
	if !strings.Contains(logged[0], task.ID) || !strings.Contains(logged[0], "reconcile") ||
		!strings.Contains(logged[0], "dropped") {
		t.Fatalf("safe loss line lacks the task, kind, or drop marker: %q", logged[0])
	}
	if strings.ContainsAny(logged[0], "\n\r") || strings.Contains(logged[0], "approved by") {
		t.Fatalf("safe loss line is not single-line and content-free: %q", logged[0])
	}
}

// TestDispatcherShutdownDrainsAndStopsAdmission covers the bounded shutdown:
// queued milestones are attempted before Shutdown returns, admission after
// shutdown sheds with an explicit log line, and Shutdown stays idempotent.
func TestDispatcherShutdownDrainsAndStopsAdmission(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	d, lines := captureDispatchLines(ctx, &Publisher{Store: db, GitHub: &recordingGitHub{}}, 0)
	repo := testRepoConfig(false)

	d.Review(ctx, repo, task, 1, 81, testPR(17, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), testVerdict())
	if err := d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown drained queue: %v", err)
	}
	drained := d.pub.GitHub.(*recordingGitHub)
	if drained.tries() != 1 || drained.posts() != 1 {
		t.Fatalf("drain attempted %d posts (%d bodies), want the queued review milestone",
			drained.tries(), drained.posts())
	}
	if kind, key := markerKind(drained.bodies[0]); kind != "review" || key != "review/run=81" {
		t.Fatalf("drained post = %s/%s, want review/run=81", kind, key)
	}
	if admitted := d.enqueue(task, kindReview, func(context.Context) {}); admitted {
		t.Fatal("admission accepted work after shutdown")
	}
	if err := d.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if drained.tries() != 1 {
		t.Fatalf("late milestone was attempted: %d", drained.tries())
	}
	logged := lines()
	if len(logged) != 1 || !strings.Contains(logged[0], "dropped") || !strings.Contains(logged[0], "shutting down") {
		t.Fatalf("late milestone loss was not logged explicitly: %q", logged)
	}
}

// TestDispatcherIgnoresCompletedTurnContext pins the daemon-lifetime rule:
// a milestone enqueued with an already-cancelled caller context must still
// post, because the side effect runs on the dispatcher's own context.
func TestDispatcherIgnoresCompletedTurnContext(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: &recordingGitHub{}}, 0)
	t.Cleanup(func() { _ = d.Close() })

	turn, cancel := context.WithCancel(context.Background())
	cancel()
	d.Review(turn, testRepoConfig(false), task, 1, 82, testPR(17, "cccccccccccccccccccccccccccccccccccccccc"), testVerdict())
	if err := d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	posted := d.pub.GitHub.(*recordingGitHub)
	if posted.tries() != 1 || posted.posts() != 1 {
		t.Fatalf("milestone posts=%d attempts=%d, want the one enqueued despite the cancelled caller context",
			posted.posts(), posted.tries())
	}
	if kind, key := markerKind(posted.bodies[0]); kind != "review" || key != "review/run=82" {
		t.Fatalf("post = %s/%s, want review/run=82", kind, key)
	}
}

// TestDispatcherPostTimeoutKeepsClaimWithoutRetry covers the timeout path:
// the publisher bounds the POST on the dispatcher's daemon context, the
// warning degrades to one redacted line with the claim kept, and the same
// milestone key is never attempted a second time.
func TestDispatcherPostTimeoutKeepsClaimWithoutRetry(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gated := &gatedHost{entered: make(chan struct{}, 16), release: make(chan struct{})}
	// release never opens; the POST only ever ends through ctx cancellation.
	publisher := &Publisher{Store: db, GitHub: gated, timeout: 200 * time.Millisecond}
	var pubMu sync.Mutex
	var pubWarnings []string
	publisher.logf = func(format string, args ...any) {
		pubMu.Lock()
		defer pubMu.Unlock()
		pubWarnings = append(pubWarnings, fmt.Sprintf(format, args...))
	}
	d := NewDispatcher(ctx, publisher, 0)
	t.Cleanup(func() { _ = d.Close() })
	repo := testRepoConfig(false)

	d.Review(ctx, repo, task, 1, 83, testPR(17, "dddddddddddddddddddddddddddddddddddddddd"), testVerdict())
	// Re-enqueue the identical milestone: the durable claim from the first
	// attempt must make this a silent no-op, not a second POST.
	d.Review(ctx, repo, task, 1, 83, testPR(17, "dddddddddddddddddddddddddddddddddddddddd"), testVerdict())
	if err := d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if gated.attempts() != 1 || len(gated.posts()) != 0 {
		t.Fatalf("attempts=%d bodies=%d, want exactly one timed-out POST and no retry",
			gated.attempts(), len(gated.posts()))
	}
	pubMu.Lock()
	warnings := append([]string(nil), pubWarnings...)
	pubMu.Unlock()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "post failed, claim kept") {
		t.Fatalf("timeout warnings = %q, want one 'post failed, claim kept' line", warnings)
	}
}

// TestDispatcherCloseIsBoundedWhenPostStalled covers the shutdown bound with
// durable rows: a POST still held open past the drain window makes Close
// return the deadline error in bounded time and cancels the dispatch context
// immediately; the cancelled in-flight POST keeps its durable claim and is
// never retried (even after GitHub would have let it through), while the
// never-attempted merged milestone is not dropped — it stays durably pending
// and a restarted dispatcher delivers it exactly once, in FIFO order, when
// the service recovers.
func TestDispatcherCloseIsBoundedWhenPostStalled(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gated := newGatedHost()
	publisher := &Publisher{Store: db, GitHub: gated}
	var pubMu sync.Mutex
	var pubWarnings []string
	publisher.logf = func(format string, args ...any) {
		pubMu.Lock()
		defer pubMu.Unlock()
		pubWarnings = append(pubWarnings, fmt.Sprintf(format, args...))
	}
	d := NewDispatcher(ctx, publisher, 1)
	d.closeLimit = 50 * time.Millisecond
	repo := testRepoConfig(false)

	d.Review(ctx, repo, task, 1, 84, testPR(17, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"), testVerdict())
	waitForDispatchSignal(t, gated.entered, "the review POST entering GitHub")
	d.Merged(ctx, repo, task, testPR(17, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"))
	start := time.Now()
	err := d.Close()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close error = %v, want the drain deadline", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close waited %v past its bound", elapsed)
	}
	// The expiry cancelled the dispatch context: the worker unwound in bounded
	// time and no further claim or POST may start.
	select {
	case <-d.done:
	case <-time.After(dispatchCancelDrainLimit + 2*time.Second):
		t.Fatal("the dispatch worker did not exit after the shutdown expiry")
	}
	if gated.attempts() != 1 || len(gated.posts()) != 0 {
		t.Fatalf("in-flight POST after expiry: attempts=%d bodies=%d, want one cancelled attempt and no body",
			gated.attempts(), len(gated.posts()))
	}
	pubMu.Lock()
	warnings := append([]string(nil), pubWarnings...)
	pubMu.Unlock()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "post failed, claim kept") {
		t.Fatalf("cancelled POST warnings = %q, want one 'post failed, claim kept' line", warnings)
	}
	// Even if GitHub later lets the held POST through, nothing retries.
	gated.openTheGate()
	time.Sleep(20 * time.Millisecond)
	if gated.attempts() != 1 || len(gated.posts()) != 0 {
		t.Fatalf("work was retried after the shutdown expiry: attempts=%d bodies=%d",
			gated.attempts(), len(gated.posts()))
	}

	// The merged milestone was never dropped: it stays durably pending —
	// minimal routing identity plus the final sanitized body, nothing else —
	// and the next daemon delivers it exactly once, after the cancelled
	// review attempt's kept claim has already retired that milestone key.
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending rows after bounded shutdown: %d, %v", len(pending), err)
	}
	if pending[0].Kind != "merged" || pending[0].MarkerKey != "merge/pr=17:head=eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" ||
		pending[0].TaskID != task.ID || pending[0].IssueNumber != task.IssueNumber {
		t.Fatalf("pending row lost routing evidence: %+v", pending[0])
	}
	if !strings.Contains(pending[0].Body, MarkerPrefix) || strings.Contains(pending[0].Body, "synthetic") {
		t.Fatalf("pending body is not the final bounded comment: %.200s", pending[0].Body)
	}
	recovered := NewDispatcher(ctx, publisher, 0)
	if err := recovered.Close(); err != nil {
		t.Fatalf("restarted dispatcher did not drain: %v", err)
	}
	if gated.attempts() != 2 || len(gated.posts()) != 1 {
		t.Fatalf("restart recovery: attempts=%d bodies=%d, want exactly one delivery for the pending merged milestone",
			gated.attempts(), len(gated.posts()))
	}
	if kind, key := markerKind(gated.posts()[0]); kind != "merged" ||
		key != "merge/pr=17:head=eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" {
		t.Fatalf("recovered post = %s/%s, want the pending merged milestone", kind, key)
	}
	if remaining, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(remaining) != 0 {
		t.Fatalf("delivered row was not retired: %d rows, %v", len(remaining), err)
	}
}

// TestDispatcherWithNilPublisherIsSafe documents the safety contract used by
// future wiring: a dispatcher over a nil publisher enqueues and drains as a
// no-op instead of panicking.
func TestDispatcherWithNilPublisherIsSafe(t *testing.T) {
	ctx, _, task := fixture(t, nil)
	d, lines := captureDispatchLines(ctx, nil, 0)
	d.Review(ctx, testRepoConfig(false), task, 1, 85, testPR(17, "ffffffffffffffffffffffffffffffffffffffff"), testVerdict())
	d.Reconcile(ctx, testRepoConfig(false), task, 7, store.Merging, errors.New("boom"))
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if logged := lines(); len(logged) != 0 {
		t.Fatalf("nil publisher logged: %q", logged)
	}
}

// TestDispatcherDurableQueueDeliversInInsertionOrderUnderSaturation is the
// dispatcher-level F6 core: with the first POST held open on GitHub, 65 more
// milestones and the merged milestone all persist durably (nothing sheds, no
// closure-queue involvement), each stored row carries only the final
// sanitized body and routing identity — never the raw verdict or the task's
// private reply and steering text — and on release every milestone posts
// exactly once in insertion order (all reviews, then the merged).
func TestDispatcherDurableQueueDeliversInInsertionOrderUnderSaturation(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = "private human reply text"
		task.Steering = []string{"secret steering note"}
		return nil
	})
	gated := newGatedHost()
	// The drain must never block on the test double's signal buffer, so it
	// holds every milestone's entry signal (same as the runner-level probe).
	gated.entered = make(chan struct{}, 128)
	d, lines := captureDispatchLines(ctx, &Publisher{Store: db, GitHub: gated}, 0)
	t.Cleanup(func() { _ = d.Close() })
	repo := testRepoConfig(false)
	pr := testPR(17, "dddddddddddddddddddddddddddddddddddddddd")
	verdict := &review.Verdict{Decision: review.Approve,
		Summary: "approved after reading secret steering note"}

	d.Review(ctx, repo, task, 1, 900, pr, verdict)
	waitForDispatchSignal(t, gated.entered, "the first review POST entering GitHub")
	for runID := int64(901); runID <= 964; runID++ {
		d.Review(ctx, repo, task, 1, runID, pr, verdict)
	}
	d.Merged(ctx, repo, task, pr)
	if logged := lines(); len(logged) != 0 {
		t.Fatalf("saturation must not shed durable milestones: %q", logged)
	}
	// 65 milestones wait durably (reviews 901-964 plus the merged one; the
	// held review's row is already claimed and retired). Each stored row
	// carries only the final sanitized comment and routing identity — the
	// private reply and the quoted steering note are redacted out of the
	// rendered body and never stored as raw fields.
	pending, err := db.PendingAuditDeliveries(ctx, 100)
	if err != nil || len(pending) != 65 {
		t.Fatalf("pending rows during the stall: %d, %v", len(pending), err)
	}
	for _, row := range pending {
		if strings.Contains(row.Body, "private human reply text") ||
			strings.Contains(row.Body, "secret steering note") {
			t.Fatalf("stored row leaks private text: %.200s", row.Body)
		}
		if row.Repo != repo.Repo || row.IssueNumber != task.IssueNumber || row.TaskID != task.ID {
			t.Fatalf("stored row lost routing identity: %+v", row)
		}
	}
	gated.openTheGate()
	posts := waitForDispatchPosts(t, gated, 66, "every durable milestone in order")
	for i, body := range posts[:65] {
		if kind, key := markerKind(body); kind != "review" || key != fmt.Sprintf("review/run=%d", 900+i) {
			t.Fatalf("post %d = %s/%s, want strict review FIFO", i, kind, key)
		}
	}
	if kind, _ := markerKind(posts[65]); kind != "merged" {
		t.Fatalf("last post = %s, want the merged milestone after every review", kind)
	}
	if !strings.Contains(posts[0], "[REDACTED]") {
		t.Fatalf("the quoted steering note was not redacted in the rendered body: %.200s", posts[0])
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close after drain: %v", err)
	}
}

// TestDispatcherDeliversPendingRowsLeftByAPreviousDaemon pins startup
// recovery: rows a previous daemon persisted but never attempted are picked
// up by the next dispatcher's first pass, posted verbatim in FIFO order,
// retired on delivery, and an already delivered key can never enqueue again.
func TestDispatcherDeliversPendingRowsLeftByAPreviousDaemon(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	repo := testRepoConfig(false)
	gated := &recordingGitHub{}
	seed := []struct{ kind, key string }{
		{kindReview, "review/run=71"},
		{kindMerged, "merge/pr=17:head=cccccccccccccccccccccccccccccccccccccccc"},
	}
	for _, milestone := range seed {
		_, inserted, err := db.EnqueueAuditDelivery(ctx, store.AuditDelivery{TaskID: task.ID,
			Repo: repo.Repo, IssueNumber: task.IssueNumber, Kind: milestone.kind,
			MarkerKey: milestone.key, Body: "final body for " + milestone.key})
		if err != nil || !inserted {
			t.Fatalf("seed %s: inserted=%v err=%v", milestone.key, inserted, err)
		}
	}

	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: gated}, 0)
	if err := d.Close(); err != nil {
		t.Fatalf("startup drain: %v", err)
	}
	if gated.tries() != 2 || gated.posts() != 2 {
		t.Fatalf("startup drain attempts=%d posts=%d, want both pending rows once", gated.tries(), gated.posts())
	}
	if !strings.Contains(gated.bodies[0], "final body for review/run=71") ||
		!strings.Contains(gated.bodies[1], "final body for merge/pr=17") {
		t.Fatalf("pending bodies were not posted verbatim in FIFO order: %q", gated.bodies)
	}
	if remaining, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(remaining) != 0 {
		t.Fatalf("delivered rows were not retired: %d rows, %v", len(remaining), err)
	}
	// The delivered key can never enqueue (or post) again.
	if _, inserted, err := db.EnqueueAuditDelivery(ctx, store.AuditDelivery{TaskID: task.ID,
		Repo: repo.Repo, IssueNumber: task.IssueNumber, Kind: kindReview,
		MarkerKey: "review/run=71", Body: "duplicate"}); err != nil || inserted {
		t.Fatalf("delivered key enqueued again: inserted=%v err=%v", inserted, err)
	}
	if gated.tries() != 2 {
		t.Fatalf("delivered milestone was attempted again: %d", gated.tries())
	}
}

// TestDeliverPendingRetriesTransientResolveAndRecovers pins the retention
// rule: a resolve failure that is not definitively unroutable (a local store
// hiccup, a shutdown cancellation) keeps the never-attempted row pending,
// never fires a blind POST, and the drain recovers on the backoff retry —
// exactly one POST, row retired.
func TestDeliverPendingRetriesTransientResolveAndRecovers(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	repo := testRepoConfig(false)
	gated := &recordingGitHub{}
	resolveCalls := 0
	firstResolveFailed := make(chan struct{}, 1)
	publisher := &Publisher{Store: db, GitHub: gated, Resolve: func(context.Context, string) (config.Repo, error) {
		resolveCalls++
		if resolveCalls == 1 {
			select {
			case firstResolveFailed <- struct{}{}:
			default:
			}
			return config.Repo{}, errors.New("resolve temporarily unavailable")
		}
		return repo, nil
	}}
	warnings, setWarnings := captureWarnings(t)
	setWarnings(publisher)
	d := NewDispatcher(ctx, publisher, 0)
	t.Cleanup(func() { _ = d.Close() })

	d.Merged(ctx, repo, task, testPR(17, "8888888888888888888888888888888888888888"))
	waitForDispatchSignal(t, firstResolveFailed, "the transient resolve failure")
	// The never-attempted row is retained for recovery; nothing was posted.
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("transient resolve failure lost the pending row: %d, %v", len(pending), err)
	}
	if gated.tries() != 0 {
		t.Fatalf("a failed resolve must never reach a POST: %d attempts", gated.tries())
	}
	if err := d.Close(); err != nil {
		t.Fatalf("drain after resolve recovery: %v", err)
	}
	if resolveCalls < 2 {
		t.Fatalf("resolve was not retried: %d calls", resolveCalls)
	}
	if gated.tries() != 1 || gated.posts() != 1 {
		t.Fatalf("recovery attempts=%d posts=%d, want exactly one delivery", gated.tries(), gated.posts())
	}
	if remaining, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(remaining) != 0 {
		t.Fatalf("delivered row was not retired: %d rows, %v", len(remaining), err)
	}
	logged := warnings()
	if len(logged) != 1 || !strings.Contains(logged[0], "resolve failed, pending row kept") {
		t.Fatalf("transient resolve warnings = %q, want exactly one retention line", logged)
	}
}

// TestDeliverPendingRetiresOnlyDefinitivelyUnroutableRows splits the resolve
// outcomes: an unknown repo (ErrNotFound from the production resolver) is
// definitive and retires the row without any POST or journal claim; a
// shutdown cancellation is transient and retains the row; and a retire whose
// DELETE fails returns the error so the caller backs off instead of
// hot-spinning on the same unroutable row.
func TestDeliverPendingRetiresOnlyDefinitivelyUnroutableRows(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	const key = "merge/pr=9:head=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	publisher := &Publisher{Store: db, GitHub: &recordingGitHub{},
		Resolve: func(context.Context, string) (config.Repo, error) {
			return config.Repo{}, store.ErrNotFound
		}}
	warnings, setWarnings := captureWarnings(t)
	setWarnings(publisher)

	_, inserted, err := db.EnqueueAuditDelivery(ctx, store.AuditDelivery{TaskID: task.ID,
		Repo: "gone/repo", IssueNumber: task.IssueNumber, Kind: kindMerged,
		MarkerKey: key, Body: "body for the unknown repo"})
	if err != nil || !inserted {
		t.Fatalf("seed: inserted=%v err=%v", inserted, err)
	}
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("seed scan: %d rows, %v", len(pending), err)
	}
	if err := publisher.DeliverPending(ctx, pending[0]); err != nil {
		t.Fatalf("definitive retire: %v", err)
	}
	if remaining, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(remaining) != 0 {
		t.Fatalf("unroutable row was not retired: %d rows, %v", len(remaining), err)
	}
	if claimed, err := db.AuditMarkerClaimed(ctx, task.ID, key); err != nil || claimed {
		t.Fatalf("a retired row must never claim the journal: claimed=%v err=%v", claimed, err)
	}
	logged := warnings()
	if len(logged) != 1 || !strings.Contains(logged[0], "retired unroutable") ||
		!strings.Contains(logged[0], "repo no longer configured") {
		t.Fatalf("unroutable warnings = %q", logged)
	}

	// A shutdown cancellation is transient: the row is retained and the
	// error surfaces, so a later attempt (this drain or the next daemon)
	// can still deliver it.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, inserted, err = db.EnqueueAuditDelivery(ctx, store.AuditDelivery{TaskID: task.ID,
		Repo: "gone/repo", IssueNumber: task.IssueNumber, Kind: kindMerged,
		MarkerKey: key, Body: "body for the unknown repo"})
	if err != nil || !inserted {
		t.Fatalf("reseed: inserted=%v err=%v", inserted, err)
	}
	pending, err = db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("reseed scan: %d rows, %v", len(pending), err)
	}
	if err := publisher.DeliverPending(cancelled, pending[0]); err == nil {
		t.Fatal("a cancelled resolve must report the retained row")
	}
	if remaining, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(remaining) != 1 {
		t.Fatalf("cancelled resolve dropped the pending row: %d rows, %v", len(remaining), err)
	}

	// A failed retire DELETE returns the error: the unroutable row stays and
	// immediate re-delivery would only hot-spin.
	malformed := store.AuditDelivery{ID: pending[0].ID, Kind: kindReview, MarkerKey: key}
	if err := publisher.DeliverPending(cancelled, malformed); err == nil {
		t.Fatal("a failed retire must surface its error")
	}
	if remaining, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(remaining) != 1 {
		t.Fatalf("failed retire dropped the pending row: %d rows, %v", len(remaining), err)
	}
}

// TestDeliverPendingRedactsPostFailureAgainstTaskEnvelope pins the durable
// failure-line privacy contract: a POST failure whose stderr echoes the
// task's private reply and steering text is redacted against the same
// envelope as the synchronous publisher (loaded from the task row at log
// time, never stored in the outbox), the claim is kept with no retry, and
// the once-only rule survives re-delivery attempts of the same row.
func TestDeliverPendingRedactsPostFailureAgainstTaskEnvelope(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = "private human reply text"
		task.Steering = []string{"secret steering note"}
		return nil
	})
	host := &recordingGitHub{err: errors.New(`gh: post failed on testorg/project#6; remote echoed "secret steering note" and "private human reply text"`)}
	publisher := &Publisher{Store: db, GitHub: host}
	warnings, setWarnings := captureWarnings(t)
	setWarnings(publisher)

	const key = "review/run=44"
	_, inserted, err := db.EnqueueAuditDelivery(ctx, store.AuditDelivery{TaskID: task.ID,
		Repo: task.Repo, IssueNumber: task.IssueNumber, Kind: kindReview,
		MarkerKey: key, Body: "sanitized body"})
	if err != nil || !inserted {
		t.Fatalf("seed: inserted=%v err=%v", inserted, err)
	}
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("seed scan: %d rows, %v", len(pending), err)
	}
	if err := publisher.DeliverPending(ctx, pending[0]); err != nil {
		t.Fatalf("post failure must not surface as an error: %v", err)
	}
	logged := warnings()
	if len(logged) != 1 || !strings.Contains(logged[0], "post failed, claim kept") {
		t.Fatalf("post failure warnings = %q", logged)
	}
	if !strings.Contains(logged[0], "[REDACTED]") {
		t.Fatalf("durable post failure was not redacted: %q", logged[0])
	}
	if strings.Contains(logged[0], "secret steering note") || strings.Contains(logged[0], "private human reply text") {
		t.Fatalf("durable post failure leaked private text: %q", logged[0])
	}
	if host.tries() != 1 {
		t.Fatalf("post attempts = %d, want the single failed attempt", host.tries())
	}
	if claimed, err := db.AuditMarkerClaimed(ctx, task.ID, key); err != nil || !claimed {
		t.Fatalf("the uncertain outcome must keep the claim: claimed=%v err=%v", claimed, err)
	}
	// Re-delivering the same row is a silent no-op: the journal owns the
	// milestone now, and nothing re-POSTs.
	if err := publisher.DeliverPending(ctx, pending[0]); err != nil {
		t.Fatalf("redelivery of an attempted row: %v", err)
	}
	if host.tries() != 1 || len(warnings()) != 1 {
		t.Fatalf("an attempted milestone was retried: attempts=%d warnings=%d", host.tries(), len(warnings()))
	}
}

// TestDeliverPendingWithholdsDetailsWhenEnvelopeUnavailable covers the safe
// fallback: when the task privacy envelope cannot be loaded locally, warning
// lines withhold the suspect cause entirely instead of printing unredacted
// detail, and the pending row is kept for recovery.
func TestDeliverPendingWithholdsDetailsWhenEnvelopeUnavailable(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	_, inserted, err := db.EnqueueAuditDelivery(ctx, store.AuditDelivery{TaskID: task.ID,
		Repo: task.Repo, IssueNumber: task.IssueNumber, Kind: kindReview,
		MarkerKey: "review/run=45", Body: "body"})
	if err != nil || !inserted {
		t.Fatalf("seed row: inserted=%v err=%v", inserted, err)
	}
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("seed scan: %d rows, %v", len(pending), err)
	}
	row := pending[0]
	// The envelope becomes unavailable exactly like a store teardown between
	// enqueue and delivery: the row survives on disk, the live handle is gone.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	host := &recordingGitHub{}
	publisher := &Publisher{Store: db, GitHub: host}
	warnings, setWarnings := captureWarnings(t)
	setWarnings(publisher)

	if err := publisher.DeliverPending(context.Background(), row); err == nil {
		t.Fatal("a failed claim must surface its error so the drain backs off")
	}
	logged := warnings()
	if len(logged) != 1 || !strings.Contains(logged[0], "claim failed, pending row kept") {
		t.Fatalf("claim failure warnings = %q", logged)
	}
	if !strings.Contains(logged[0], "details withheld") {
		t.Fatalf("unavailable envelope must withhold suspect details: %q", logged[0])
	}
	if strings.Contains(logged[0], "database is closed") {
		t.Fatalf("the raw store error leaked despite the unavailable envelope: %q", logged[0])
	}
	if host.tries() != 0 {
		t.Fatalf("a failed claim reached a POST: %d attempts", host.tries())
	}
}

// TestDispatcherRescansAfterLocalScanFailure proves the cancel-aware
// periodic rescan: while the local store keeps failing, the dispatcher keeps
// retrying the scan on its own backoff timer — no new milestone or wake
// required — and shutdown still stays bounded and clean.
func TestDispatcherRescansAfterLocalScanFailure(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "rescan.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	d, lines := captureDispatchLines(context.Background(), &Publisher{Store: db, GitHub: &recordingGitHub{}}, 0)
	time.Sleep(1200 * time.Millisecond)
	if err := d.Close(); err != nil {
		t.Fatalf("bounded shutdown over a persistently failing store: %v", err)
	}
	logged := lines()
	scanFailures := 0
	for _, line := range logged {
		if strings.Contains(line, "pending milestone scan failed") {
			scanFailures++
		}
	}
	if scanFailures < 2 {
		t.Fatalf("the dispatcher did not rescan after local failures: %d scan-failure lines in %q", scanFailures, logged)
	}
}

// markerKind extracts the milestone kind and key from a posted body.
func markerKind(body string) (kind, key string) {
	start := strings.LastIndex(body, MarkerPrefix)
	if start < 0 {
		return "", ""
	}
	for _, field := range strings.Fields(strings.TrimSuffix(body[start+len(MarkerPrefix):], "-->")) {
		if value, ok := strings.CutPrefix(field, "kind="); ok {
			kind = value
		}
		if value, ok := strings.CutPrefix(field, "key="); ok {
			key = value
		}
	}
	return kind, key
}
