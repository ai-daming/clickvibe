package audit

import (
	"context"
	"log"
	"strings"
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
// satisfies it with asynchronous dispatch for production wiring. The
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
	// dispatchQueueCapacity bounds the in-memory backlog of closure
	// milestones — reconcile pause notes and the unwired-publisher fallback.
	// Review and merged milestones never occupy it: they are durably queued
	// in SQLite, so nothing about their volume can shed them.
	dispatchQueueCapacity = 64

	// dispatchCloseLimit bounds the default Close drain window: enough for a
	// couple of worst-case publish timeouts, not enough to stall daemon
	// shutdown behind a wedged GitHub connection. Durable rows the window
	// does not reach stay pending in the store, recoverable by the next daemon.
	dispatchCloseLimit = 2 * publishTimeout

	// dispatchCancelDrainLimit bounds the brief unwind wait after a bounded
	// shutdown expiry cancels the dispatch context: a ctx-respecting POST
	// (the publisher's contract) unwinds in milliseconds.
	dispatchCancelDrainLimit = time.Second

	// storeHiccupPause bounds the worker's retry backoff for local SQLite
	// hiccups — a failed pending-row scan or claim. The failed row stays
	// pending for recovery, so the retry is safe (nothing was attempted) and
	// the pause keeps a persistently failing store from spinning the drain.
	storeHiccupPause = 250 * time.Millisecond

	// scanRetryLimit is how many times a failed pending-row scan is retried
	// before the worker waits for the next wake (SQLite contention almost
	// always resolves within its own busy timeout).
	scanRetryLimit = 1
)

// dispatchJob pairs a milestone with its delivery vehicle: either a durable
// pending row (review and merged milestones persist before any POST) or a
// run closure (the reconcile milestone, whose claim must re-verify the live
// attention at POST time, and the unwired no-op fallback).
type dispatchJob struct {
	task     store.Task
	kind     string
	delivery store.AuditDelivery
	run      func(context.Context)
}

// Dispatcher is the daemon-owned asynchronous front end for the audit side
// channel. It wraps a *Publisher so a stalled milestone POST can never delay
// a review→merge transition, confirmMerge's return, or a reconcile pause.
// One worker goroutine serves two sources, in this order, forever:
//
//  1. the durable pending queue — SQLite itself is the FIFO for review and
//     merged milestones. The worker checks the single oldest pending row at
//     startup and again after every POST, claims it atomically (the shared
//     attempt journal plus row retirement in one transaction) and issues the
//     one POST. No durable milestone is ever held in memory, so there are no
//     duplicates, nothing to shed, and rows enqueued during GitHub outages
//     or daemon shutdown survive for this process or the next one.
//  2. the bounded closure queue — reconcile pause notes only (plus the
//     unwired-publisher fallback). A reconcile claim must re-verify the live
//     attention at POST time, so it cannot be pre-persisted; the HITL
//     observer retries it every tick while its shared journal key is
//     unclaimed, which makes shedding on overflow safe and self-healing.
//
// Ordering: durable rows deliver in insertion (id) order, so a task whose
// review and merged milestones are both queued always posts review first —
// enqueue happens on the task's own lifecycle goroutine, which reaches the
// merge milestone only after persisting the review verdict.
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
// transaction. A persist error on a review/merged milestone falls back to
// the in-memory publisher attempt (still once-only through the journal)
// rather than losing the milestone to a store hiccup.
type Dispatcher struct {
	pub    *Publisher
	jobs   chan dispatchJob
	wake   chan struct{}
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc

	// closeLimit bounds the default Close drain window; tests shorten it.
	closeLimit time.Duration

	mu     sync.Mutex
	closed bool

	// logf receives one-line safe loss warnings; production defaults to the
	// standard logger and tests capture it. Immutable once the worker starts:
	// it is installed by newDispatcher before the loop goroutine exists.
	logf func(format string, args ...any)
}

// NewDispatcher starts the daemon-owned dispatch worker in the background.
// parent anchors the dispatcher's lifetime; it may not be nil. capacity ≤ 0
// selects dispatchQueueCapacity. The returned value is safe for concurrent
// Sink calls and must be shut down (Shutdown or Close) before the store is
// closed. Startup drains any durable rows a previous daemon left pending.
func NewDispatcher(parent context.Context, publisher *Publisher, capacity int) *Dispatcher {
	return newDispatcher(parent, publisher, capacity, nil)
}

// newDispatcher is the single construction point: it installs every field
// the worker loop reads — including the loss-warning sink, which tests
// capture — before the worker goroutine starts. The callback is immutable
// for the dispatcher's lifetime, so the loop never reads a field that is
// still being written (a nil logf keeps the standard-logger default).
func newDispatcher(parent context.Context, publisher *Publisher, capacity int,
	logf func(format string, args ...any)) *Dispatcher {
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
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
		ctx:        ctx,
		cancel:     cancel,
		closeLimit: dispatchCloseLimit,
		logf:       logf,
	}
	go d.loop()
	return d
}

// loop serves durable rows first (strict FIFO by insertion id), then closure
// jobs, waking to re-check the durable queue whenever a new row is persisted.
// After an actual local scan error it arms one cancel-aware rescan so a
// stranded queue recovers even when no further milestone ever arrives —
// never a steady-state poll, and re-armed only while the error persists.
// Exiting (queue closed and drained, or cancelled by a bounded shutdown
// expiry) releases the daemon context and marks shutdown complete. Once the
// context is cancelled no new claim or POST may start: queued closure
// milestones are shed with one safe loss line, while durable milestones
// simply stay pending — recoverable by the next daemon — and are never
// touched again by this dispatcher.
func (d *Dispatcher) loop() {
	defer close(d.done)
	defer d.cancel()
	var rescan <-chan time.Time
	for {
		delivered, failed := d.deliverOldestPending()
		if delivered {
			rescan = nil // steady state: wake-driven only
			continue
		}
		if failed {
			timer := time.NewTimer(storeHiccupPause)
			rescan = timer.C
		} else {
			rescan = nil
		}
		select {
		case job, ok := <-d.jobs:
			if !ok {
				// Queue closed by Shutdown: finish the durable rows still
				// pending, then exit. Rows the deadline does not reach stay
				// in the store, recoverable by the next daemon.
				for d.ctx.Err() == nil {
					if more, _ := d.deliverOldestPending(); !more {
						break
					}
				}
				return
			}
			if d.ctx.Err() != nil {
				d.shed(job.task, job.kind, "dispatch cancelled while draining shutdown")
				continue
			}
			d.perform(job)
		case <-d.wake:
			// New durable row(s): the loop head re-checks the oldest one.
		case <-rescan:
			// Loop head re-checks the pending queue after the local-error
			// backoff; re-armed only while the error persists.
		}
	}
}

// deliverOldestPending delivers the single oldest pending durable row, if
// any — at startup (rows recovered from a previous daemon), after every
// enqueue wake, and after each POST (so delivery order is insertion order
// end to end). The scan never claims; the claim stays atomic with the POST
// in Publisher.DeliverPending, so a crash between scan and claim leaves the
// row recoverable. A local scan hiccup retries with a bounded, context-aware
// backoff; the failed result reports an error that exhausted those retries,
// so the loop arms one cancel-aware rescan instead of parking until a next
// wake that may never come. The delivered result asks the caller to
// immediately re-check for the next row.
func (d *Dispatcher) deliverOldestPending() (delivered, failed bool) {
	if d.ctx.Err() != nil || d.pub == nil || d.pub.Store == nil {
		return false, false
	}
	var rows []store.AuditDelivery
	var err error
	for attempt := 0; ; attempt++ {
		rows, err = d.pub.Store.PendingAuditDeliveries(d.ctx, 1)
		if err == nil {
			break
		}
		if d.ctx.Err() != nil || attempt >= scanRetryLimit {
			d.warnf("pending milestone scan failed: %s", logField(sanitizeCause(newRedactor("", nil), err)))
			return false, true
		}
		if !d.pause(storeHiccupPause) {
			return false, false
		}
	}
	if len(rows) == 0 {
		return false, false
	}
	d.perform(dispatchJob{task: store.Task{ID: rows[0].TaskID}, kind: rows[0].Kind, delivery: rows[0]})
	return true, false
}

// perform attempts one milestone exactly once. Closure milestones run as
// before; durable milestones claim atomically (pending→claimed, row retired)
// immediately before their single POST.
func (d *Dispatcher) perform(job dispatchJob) {
	if job.run != nil {
		job.run(d.ctx)
		return
	}
	if d.pub == nil {
		return
	}
	if err := d.pub.DeliverPending(d.ctx, job.delivery); err != nil {
		// The claim failed and the row stays pending for recovery; back off
		// briefly so a persistently failing store cannot spin the drain.
		d.pause(storeHiccupPause)
	}
}

// pause waits for the bounded backoff, reporting false if the dispatch
// context ended first.
func (d *Dispatcher) pause(within time.Duration) bool {
	timer := time.NewTimer(within)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-d.ctx.Done():
		return false
	}
}

// signalWake nudges the worker that durable rows are waiting. The channel
// holds one slot, so bursts coalesce: one wake always re-checks the oldest
// pending row, and the loop re-checks again after every POST anyway.
func (d *Dispatcher) signalWake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Review persists the review verdict milestone to the durable pending queue
// (the final sanitized body only) and wakes the worker; see Dispatcher. The
// durable claim dedupes: an already attempted or already pending milestone
// key is silently skipped, never posted twice.
func (d *Dispatcher) Review(_ context.Context, repo config.Repo, task store.Task,
	round int, runID int64, pr merge.PullRequest, verdict *review.Verdict) {
	if !d.wired() {
		d.enqueue(task, kindReview, func(daemon context.Context) {
			d.pub.Review(daemon, repo, task, round, runID, pr, verdict)
		})
		return
	}
	if verdict == nil {
		d.pub.warnf("task %s review round %d skipped: nil verdict", task.ID, round)
		return
	}
	if row, fallback := d.persist(repo, task, kindReview, func() (string, string) {
		return renderReview(repo, task, round, runID, pr, verdict, d.pub.taskEnvelope(d.ctx, task))
	}); fallback {
		// Persistence failed (a store hiccup): keep the in-memory attempt
		// path instead of losing the milestone — still once-only through the
		// journal at publish time.
		d.enqueue(task, kindReview, func(daemon context.Context) {
			d.pub.Review(daemon, repo, task, round, runID, pr, verdict)
		})
	} else if row.ID != 0 {
		d.signalWake()
	}
}

// Merged persists the merged milestone to the durable pending queue and
// wakes the worker; see Dispatcher and Review.
func (d *Dispatcher) Merged(_ context.Context, repo config.Repo, task store.Task, pr merge.PullRequest) {
	if !d.wired() {
		d.enqueue(task, kindMerged, func(daemon context.Context) {
			d.pub.Merged(daemon, repo, task, pr)
		})
		return
	}
	if row, fallback := d.persist(repo, task, kindMerged, func() (string, string) {
		return renderMerged(repo, pr)
	}); fallback {
		d.enqueue(task, kindMerged, func(daemon context.Context) {
			d.pub.Merged(daemon, repo, task, pr)
		})
	} else if row.ID != 0 {
		d.signalWake()
	}
}

// Reconcile enqueues the reconcile pause milestone; see Dispatcher. It stays
// memory-only by design: the claim must re-verify the live attention at POST
// time, and the HITL observer retries every tick while the shared journal
// key is unclaimed, so shedding on overflow is safe and retried elsewhere.
func (d *Dispatcher) Reconcile(_ context.Context, repo config.Repo, task store.Task,
	revision int64, phase string, cause error) {
	d.enqueue(task, kindReconcile, func(daemon context.Context) {
		d.pub.Reconcile(daemon, repo, task, revision, phase, cause)
	})
}

// wired reports whether the durable pending-delivery path exists. An
// unwired publisher (nil, or no store) keeps the original closure behavior:
// milestones enqueue as no-ops or direct publisher calls without persisting.
func (d *Dispatcher) wired() bool {
	return d.pub != nil && d.pub.Store != nil
}

// persist renders one review/merged milestone to its final sanitized body
// and records it durably before any POST. Only the bounded, already
// sanitized POST content and the minimal routing identity are stored — never
// the verdict structure, private replies, transcript, or credentials. The
// bool reports a persistence failure: the caller then falls back to the
// in-memory closure path. A zero row with no failure means the milestone key
// was already attempted or is already pending, so nothing is enqueued.
func (d *Dispatcher) persist(repo config.Repo, task store.Task, kind string,
	render func() (string, string)) (store.AuditDelivery, bool) {
	if task.ID == "" || task.IssueNumber <= 0 || strings.TrimSpace(repo.Repo) == "" {
		// The publisher's own gate logs the same identity warning at attempt
		// time; fall back so the message and behavior stay in one place.
		return store.AuditDelivery{}, true
	}
	body, key := render()
	delivery := store.AuditDelivery{
		TaskID: task.ID, Repo: repo.Repo, IssueNumber: task.IssueNumber,
		Kind: kind, MarkerKey: key, Body: d.pub.finalBody(task, kind, key, body),
	}
	id, inserted, err := d.pub.Store.EnqueueAuditDelivery(d.ctx, delivery)
	if err != nil {
		d.pub.warnf("task %s %s milestone not durably queued: %s", logField(task.ID), kind,
			sanitizeCause(newRedactor("", nil), err))
		return store.AuditDelivery{}, true
	}
	if !inserted {
		return store.AuditDelivery{}, false // already attempted or already pending
	}
	delivery.ID = id
	return delivery, false
}

// enqueue admits one closure milestone job without blocking the lifecycle:
// the send is non-blocking, so the caller never waits for external I/O. On
// overflow or shutdown the milestone is shed before any durable claim exists
// and the loss is logged; the return value reports admission for tests and
// future callers that want to branch on it.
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

// shed records one deliberately dropped closure milestone. Nothing was
// claimed or posted, so the loss is total and restart-safe: a restarted
// daemon may re-publish milestones that were never claimed. The line carries
// only the sanitized task identity and the internal kind — never milestone
// content.
func (d *Dispatcher) shed(task store.Task, kind, reason string) bool {
	d.warnf("task %s %s milestone dropped before any claim or post: %s",
		logField(task.ID), kind, reason)
	return false
}

// Shutdown stops admission and waits, bounded by ctx, until the closure
// queue and the durable pending rows have been attempted (drained until
// empty), so the store is not raced by an in-flight claim when the daemon
// closes it. Durable rows the bounded wait does not reach simply stay
// pending — recoverable by the next daemon — and never race the store close.
// When the bounded wait expires, the dispatch context is cancelled
// immediately: the in-flight POST fails fast (its durable claim is kept, per
// the publisher contract), remaining queued closure milestones are shed with
// one safe loss line each, and Shutdown gives the unwind one short bounded
// wait before returning ctx's error — process cleanup stays bounded and the
// store close is not held hostage.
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
