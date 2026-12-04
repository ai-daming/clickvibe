package audit

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Sink is the narrow milestone surface lifecycle code may depend on: exactly
// the three publisher milestones. *Publisher satisfies it synchronously —
// the deterministic API for direct use and tests — while *Dispatcher
// satisfies it with bounded asynchronous dispatch for production wiring. The
// interface lives in this package so a later integration can hand the same
// production dispatch (the same *Dispatcher value) to the HITL poller
// without that poller depending on the runner.
type Sink interface {
	Review(ctx context.Context, repo config.Repo, task store.Task,
		round int, runID int64, pr merge.PullRequest, verdict *review.Verdict)
	Merged(ctx context.Context, repo config.Repo, task store.Task, pr merge.PullRequest)
	Reconcile(ctx context.Context, repo config.Repo, task store.Task,
		revision int64, phase string, cause error)
}

var (
	_ Sink = (*Publisher)(nil)
	_ Sink = (*Dispatcher)(nil)
)

const (
	// dispatchQueueCapacity bounds pending milestone jobs. Milestones are a
	// handful per task, so a full queue means GitHub writes have been stalled
	// across many consecutive lifecycle steps; shedding then loses only the
	// audit trail, never main state.
	dispatchQueueCapacity = 64

	// dispatchCloseLimit bounds the default Close drain window: enough for a
	// couple of worst-case publish timeouts, not enough to stall daemon
	// shutdown behind a wedged GitHub connection.
	dispatchCloseLimit = 2 * publishTimeout

	// dispatchCancelDrainLimit bounds the brief unwind wait after a bounded
	// shutdown expiry cancels the dispatch context: a ctx-respecting POST
	// (the publisher's contract) unwinds in milliseconds.
	dispatchCancelDrainLimit = time.Second
)

// dispatchJob pairs a milestone with the sanitized identity needed to log a
// safe loss line when the job must be dropped without running.
type dispatchJob struct {
	task store.Task
	kind string
	run  func(context.Context)
}

// Dispatcher is the daemon-owned asynchronous front end for the audit side
// channel. It wraps a *Publisher with one bounded FIFO queue served by a
// single worker goroutine, so a stalled milestone POST can never delay a
// review→merge transition, confirmMerge's return, or a reconcile pause.
//
// Ordering: the queue is FIFO and the worker is single, so a task whose
// review and merged milestones are both queued always posts review first —
// enqueue happens on the task's own lifecycle goroutine, which reaches the
// merge milestone only after enqueuing the review verdict.
//
// Lifetime: the incoming ctx is accepted for Sink compatibility and
// deliberately not inherited. Milestones run on the dispatcher's own
// daemon-lifetime context (detached from the completed turn's context), so a
// cancelled run cannot kill a POST GitHub may already have accepted; the
// publisher still bounds every POST with its own timeout, still claims the
// milestone durably before posting, and still never retries.
//
// Admission: enqueue never blocks on external I/O and is only called after
// the corresponding main-state persistence committed, never inside a SQLite
// transaction. When the queue is full (or shutdown has begun) the milestone
// is shed before any durable claim exists — the loss is total, safe, and
// logged as one redacted line.
type Dispatcher struct {
	pub    *Publisher
	jobs   chan dispatchJob
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc

	// closeLimit bounds the default Close drain window; tests shorten it.
	closeLimit time.Duration

	mu     sync.Mutex
	closed bool

	// logf receives one-line safe shed warnings; production defaults to the
	// standard logger and tests capture it.
	logf func(format string, args ...any)
}

// NewDispatcher starts the daemon-owned dispatch worker in the background.
// parent anchors the dispatcher's lifetime; it may not be nil. capacity ≤ 0
// selects dispatchQueueCapacity. The returned value is safe for concurrent
// Sink calls and must be shut down (Shutdown or Close) before the store is
// closed.
func NewDispatcher(parent context.Context, publisher *Publisher, capacity int) *Dispatcher {
	if capacity <= 0 {
		capacity = dispatchQueueCapacity
	}
	// Milestones are daemon side effects: WithoutCancel detaches them from
	// the caller's (possibly turn-scoped) context, and the cancel fires when
	// the worker loop has drained and exited (or a bounded shutdown expired),
	// releasing any POST still waiting on GitHub.
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	d := &Dispatcher{
		pub:        publisher,
		jobs:       make(chan dispatchJob, capacity),
		done:       make(chan struct{}),
		ctx:        ctx,
		cancel:     cancel,
		closeLimit: dispatchCloseLimit,
	}
	go d.loop()
	return d
}

// loop drains the queue one milestone at a time. Exiting (queue closed and
// drained, or cancelled by a bounded shutdown expiry) releases the daemon
// context and marks shutdown complete. Once the context is cancelled no new
// claim or POST may start: every queued milestone is shed with one safe loss
// line instead.
func (d *Dispatcher) loop() {
	defer close(d.done)
	defer d.cancel()
	for job := range d.jobs {
		if d.ctx.Err() != nil {
			d.shed(job.task, job.kind, "dispatch cancelled while draining shutdown")
			continue
		}
		job.run(d.ctx)
	}
}

// Review enqueues the review verdict milestone; see Dispatcher.
func (d *Dispatcher) Review(_ context.Context, repo config.Repo, task store.Task,
	round int, runID int64, pr merge.PullRequest, verdict *review.Verdict) {
	d.enqueue(task, kindReview, func(daemon context.Context) {
		d.pub.Review(daemon, repo, task, round, runID, pr, verdict)
	})
}

// Merged enqueues the merged milestone; see Dispatcher.
func (d *Dispatcher) Merged(_ context.Context, repo config.Repo, task store.Task, pr merge.PullRequest) {
	d.enqueue(task, kindMerged, func(daemon context.Context) {
		d.pub.Merged(daemon, repo, task, pr)
	})
}

// Reconcile enqueues the reconcile pause milestone; see Dispatcher.
func (d *Dispatcher) Reconcile(_ context.Context, repo config.Repo, task store.Task,
	revision int64, phase string, cause error) {
	d.enqueue(task, kindReconcile, func(daemon context.Context) {
		d.pub.Reconcile(daemon, repo, task, revision, phase, cause)
	})
}

// enqueue admits one milestone job without blocking the lifecycle: the send
// is non-blocking, so the caller never waits for external I/O. On overflow
// or shutdown the milestone is shed before any durable claim exists and the
// loss is logged; the return value reports admission for tests and future
// callers that want to branch on it.
func (d *Dispatcher) enqueue(task store.Task, kind string, run func(context.Context)) bool {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return d.shed(task, kind, "dispatch is shutting down")
	}
	select {
	case d.jobs <- dispatchJob{task: task, kind: kind, run: run}:
		d.mu.Unlock()
		return true
	default:
		d.mu.Unlock()
		return d.shed(task, kind, "dispatch queue is full")
	}
}

// shed records one deliberately dropped milestone. Nothing was claimed or
// posted, so the loss is total and restart-safe: a restarted daemon may
// re-publish milestones that were never claimed. The line carries only the
// sanitized task identity and the internal kind — never milestone content.
func (d *Dispatcher) shed(task store.Task, kind, reason string) bool {
	d.warnf("task %s %s milestone dropped before any claim or post: %s",
		logField(task.ID), kind, reason)
	return false
}

// Shutdown stops admission and waits, bounded by ctx, until every queued
// milestone has been attempted, so the store is not raced by an in-flight
// claim when the daemon closes it. When the bounded wait expires, the
// dispatch context is cancelled immediately: the in-flight POST fails fast
// (its durable claim is kept, per the publisher contract), the worker sheds
// every remaining queued milestone with a safe loss line, and Shutdown gives
// the unwind one short bounded wait before returning ctx's error — process
// cleanup stays bounded and the store close is not held hostage.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.jobs)
	}
	d.mu.Unlock()
	select {
	case <-d.done:
		return nil
	case <-ctx.Done():
		d.cancel()
		relief, reliefCancel := context.WithTimeout(context.Background(), dispatchCancelDrainLimit)
		defer reliefCancel()
		select {
		case <-d.done:
		case <-relief.Done():
		}
		return ctx.Err()
	}
}

// Close is Shutdown with the bounded default drain window; it is idempotent.
func (d *Dispatcher) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), d.closeLimit)
	defer cancel()
	return d.Shutdown(ctx)
}

func (d *Dispatcher) warnf(format string, args ...any) {
	if d == nil {
		return
	}
	logf := d.logf
	if logf == nil {
		logf = log.Printf
	}
	logf("clickvibe audit dispatch: "+format, args...)
}
