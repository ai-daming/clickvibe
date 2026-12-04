package audit

// Tests for the daemon-owned asynchronous dispatcher: a milestone POST held
// open on GitHub must never block the caller, queue order must survive the
// stall (review before merged), overflow must shed with an explicit safe
// loss line, shutdown must drain with a bound, and the durable
// claim-before-POST with no retries must hold on timeout paths.

import (
	"context"
	"errors"
	"fmt"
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

// captureDispatchLines captures the dispatcher's shed warnings.
func captureDispatchLines(d *Dispatcher) func() []string {
	var mu sync.Mutex
	var lines []string
	d.logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	return func() []string {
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

// TestDispatcherShedsOverflowWithSafeLoss fills the bounded queue behind a
// held POST: the overflowing milestone is shed before any claim exists, the
// loss is one single-line warning carrying only the task identity and kind,
// and the admitted milestones still post without duplication.
func TestDispatcherShedsOverflowWithSafeLoss(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gated := newGatedHost()
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: gated}, 1)
	lines := captureDispatchLines(d)
	t.Cleanup(func() { _ = d.Close() })
	repo := testRepoConfig(false)

	// The worker occupies itself with a held review POST; the next milestone
	// fills the single queue slot.
	d.Review(ctx, repo, task, 1, 81, testPR(17, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), testVerdict())
	waitForDispatchSignal(t, gated.entered, "the review POST entering GitHub")
	d.Merged(ctx, repo, task, testPR(17, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	if admitted := d.enqueue(task, kindReconcile, func(context.Context) {}); admitted {
		t.Fatal("overflow was admitted past the bounded queue")
	}
	gated.openTheGate()
	posts := waitForDispatchPosts(t, gated, 2, "the two admitted milestones")
	if n := gated.attempts(); n != 2 {
		t.Fatalf("attempts = %d, want exactly the two admitted milestones", n)
	}
	for _, body := range posts {
		if kind, _ := markerKind(body); kind == "reconcile" {
			t.Fatalf("the shed milestone was attempted anyway: %.200s", body)
		}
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
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: &recordingGitHub{}}, 0)
	lines := captureDispatchLines(d)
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

// TestDispatcherCloseIsBoundedWhenPostStalled covers the shutdown bound: a
// POST still held open past the drain window makes Close return the deadline
// error in bounded time, cancels the dispatch context immediately, and the
// worker then sheds the queued milestone (never claiming or POSTing it) and
// exits. The cancelled in-flight POST keeps its durable claim and is never
// retried, even after GitHub would have let it through.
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
	lines := captureDispatchLines(d)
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
	logged := lines()
	if len(logged) != 1 || !strings.Contains(logged[0], task.ID) ||
		!strings.Contains(logged[0], "merged") || !strings.Contains(logged[0], "dropped") {
		t.Fatalf("queued milestone loss was not logged safely: %q", logged)
	}
	// Even if GitHub later lets the held POST through, nothing retries.
	gated.openTheGate()
	time.Sleep(20 * time.Millisecond)
	if gated.attempts() != 1 || len(gated.posts()) != 0 {
		t.Fatalf("work was retried after the shutdown expiry: attempts=%d bodies=%d",
			gated.attempts(), len(gated.posts()))
	}
}

// TestDispatcherWithNilPublisherIsSafe documents the safety contract used by
// future wiring: a dispatcher over a nil publisher enqueues and drains as a
// no-op instead of panicking.
func TestDispatcherWithNilPublisherIsSafe(t *testing.T) {
	ctx, _, task := fixture(t, nil)
	d := NewDispatcher(ctx, nil, 0)
	lines := captureDispatchLines(d)
	d.Review(ctx, testRepoConfig(false), task, 1, 85, testPR(17, "ffffffffffffffffffffffffffffffffffffffff"), testVerdict())
	d.Reconcile(ctx, testRepoConfig(false), task, 7, store.Merging, errors.New("boom"))
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if logged := lines(); len(logged) != 0 {
		t.Fatalf("nil publisher logged: %q", logged)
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
