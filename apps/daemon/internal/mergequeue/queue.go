// Package mergequeue delivers independently reviewed Git changes through a
// persistent, per-target queue.
package mergequeue

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// ErrNeedsRepair identifies a change that could not be integrated or passed
// independently into the target. The caller can return it to development.
var ErrNeedsRepair = errors.New("change needs integration repair")

// ErrAuthorizationRevoked identifies a task whose local state no longer
// authorizes publishing the queued reviewed head.
var ErrAuthorizationRevoked = errors.New("task no longer authorizes the queued change")

// ErrApprovalRequired identifies a managed entry that has no exact human approval.
var ErrApprovalRequired = errors.New("merge queue requires approval of the reviewed head")

// ErrHostedChecksNotGreen returns just this managed entry to hosted CI.
// Only the runner for that task may poll, rerun jobs, or dispatch repairs.
var ErrHostedChecksNotGreen = errors.New("merge queue: GitHub CI is not green")

// ErrPublishWaiting reports that a recorded publish intent cannot be
// re-driven yet: a batch entry's authorizing task is parked on a durable
// external wait (issue #454). Nothing was written and the recorded intent
// stays pending; the lane stays protected from a second write until the
// scheduler claims the task from the wait — clearing the overlay — and the
// intent reconciles. The waitable class rides the error so every caller
// routes it through the shared runtime wait policy instead of producing a
// reconcile pause or a repair.
var ErrPublishWaiting = gitexec.WithFailureClass(
	errors.New("merge queue publish waits for the parked external wait to be claimed"),
	gitexec.FailureWaitable)

// PeerBlockedReplay marks a publish deferral whose blocker is another batch
// member's external wait: the deferred submitter observed no new external
// failure of its own, so a park taken on this error is a peer wait. It
// preserves the wrapped ErrPublishWaiting sentinel and its waitable class;
// read it with errors.As into an interface{ MergeQueuePeerWait() bool }.
type PeerBlockedReplay struct{ err error }

func (e *PeerBlockedReplay) Error() string { return e.err.Error() }
func (e *PeerBlockedReplay) Unwrap() error { return e.err }

// MergeQueuePeerWait reports that the deferral belongs to another task's
// wait, so the caller's park should record itself as a peer wait.
func (e *PeerBlockedReplay) MergeQueuePeerWait() bool { return true }

// errSettingsChurn reports that the hot check settings kept changing while a
// publish admission tried to compare and admit under one committed value.
// Nothing was written: the affected entries stay queued or pending and the
// caller can revisit them once the configuration settles.
var errSettingsChurn = errors.New("mergequeue: check settings kept changing during publish admission")

// maxStaleAdmissions bounds the publish admission comparisons when the hot
// check settings keep changing between a check and its publish.
const maxStaleAdmissions = 4

// advancementConflict marks an entry redirected to approval or hosted CI.
// Submit treats it as an internal queue advancement conflict: an unrelated
// submitter retries and the affected submitter's refreshed entry state
// decides its own outcome.
type advancementConflict struct{ err error }

func (e *advancementConflict) Error() string { return e.err.Error() }
func (e *advancementConflict) Unwrap() error { return e.err }

func isAdvancementConflict(err error) bool {
	var conflict *advancementConflict
	return errors.As(err, &conflict)
}

type Request struct {
	Lane, TaskID, Remote, Branch, Ref, Head, CheckCommand string
	BatchSize, ParallelChecks                             int
	Managed, RequireApproval                              bool
	Repo                                                  string
	FetchTimeout                                          time.Duration
}

type Result struct {
	Candidate string `json:"candidate"`
}

// Lane identifies a target without persisting its potentially credential-bearing URL.
func Lane(repo, branch, remote string) string {
	return fmt.Sprintf("%s:%s:%x", strings.ToLower(repo), branch, sha256.Sum256([]byte(remote)))
}

type repository interface {
	Prepare(context.Context, string, string, string, []GitChange, ...PrepareOptions) (*Candidate, error)
	Check(context.Context, *Candidate, string) error
	Verify(context.Context, string, []GitChange) error
	Publish(context.Context, string, string, *Candidate) error
	Inspect(context.Context, string, string, string, ...InspectOptions) (string, bool, error)
	validateBranchContext(context.Context, string) (string, error)
	validateChange(context.Context, GitChange, int) error
}

type repairError struct {
	reason       string
	diagnosticID string
}

func (e *repairError) Error() string { return ErrNeedsRepair.Error() + ": " + e.reason }
func (e *repairError) Unwrap() error { return ErrNeedsRepair }

// RepairDiagnosticID returns the index committed with the exact repair row
// matched by Submit. A missing index means the summary is the available evidence.
func RepairDiagnosticID(err error) string {
	var repair *repairError
	if errors.As(err, &repair) {
		return repair.diagnosticID
	}
	return ""
}

type Queue struct {
	store                *store.Store
	git                  repository
	lanes                sync.Map // lane to channel semaphore
	checkSlots           chan struct{}
	LogRoot              string
	BeginPublish         func(context.Context) (context.Context, func(), error)
	BeforeManagedPublish func(context.Context, store.MergeQueueEntry) error

	// CurrentSettings serves the live hot settings of one repository: the
	// shared node-wide check limit and the repo's queue options (check
	// command, batch size, parallel checks). The repo is derived from the
	// lane's first colon segment; a repo key contains no colon. A nil
	// callback keeps the legacy static behavior driven by each Request —
	// the standalone git-deliver entry point never wires one.
	CurrentSettings func(repo string) (int, *config.GitMergeQueue)
	// LockHotSettings takes the shared service read guard that serializes
	// the final command comparison, the BeforeManagedPublish hook, and the
	// durable write admission against a config publication. Release it
	// before the Git write and its readback, so a committed settings change
	// can complete while the remote write is pending. No check and no
	// remote operation may run while the guard is held.
	LockHotSettings func() func()

	// gate coordinates live check admission below the shared node cap and
	// the per-lane cap; nil until first live use.
	mu   sync.Mutex
	gate *checkGate
}

// NotifySettingsChanged wakes every live check waiter after a committed
// configuration change. A raised cap admits pending demand — including
// speculative batches — immediately; a lowered cap simply stops new
// admissions until draining falls below both caps. The service must call it
// only after the new configuration is fully committed, so no waiter ever
// observes a partially applied change.
func (q *Queue) NotifySettingsChanged() {
	if q == nil {
		return
	}
	q.mu.Lock()
	gate := q.gate
	q.mu.Unlock()
	if gate != nil {
		gate.broadcast()
	}
}

// checkGate admits integration checks under live capacity settings: one
// shared node-wide cap and one cap per lane. Waiters re-read the caps on
// every wake, so a raise admits blocked demand and a lower admits only once
// draining falls below both caps.
type checkGate struct {
	mu    sync.Mutex
	total int            // running checks across the node
	lanes map[string]int // running checks per lane
	wake  chan struct{}  // closed on every release or settings change
}

func newCheckGate() *checkGate {
	return &checkGate{lanes: make(map[string]int), wake: make(chan struct{})}
}

func (g *checkGate) broadcast() {
	g.mu.Lock()
	close(g.wake)
	g.wake = make(chan struct{})
	g.mu.Unlock()
}

// acquire admits one check for the lane below both caps, re-reading the
// caps after every wake. The returned release func is idempotent.
func (g *checkGate) acquire(ctx context.Context, lane string, caps func() (int, int)) (func(), error) {
	for {
		nodeCap, laneCap := caps()
		g.mu.Lock()
		if g.total < nodeCap && g.lanes[lane] < laneCap {
			g.total++
			g.lanes[lane]++
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					g.total--
					g.lanes[lane]--
					g.mu.Unlock()
					g.broadcast()
				})
			}, nil
		}
		wake := g.wake
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wake:
		}
	}
}

// live reports whether this queue serves hot settings at all.
func (q *Queue) live() bool { return q != nil && q.CurrentSettings != nil }

func (q *Queue) liveGate() *checkGate {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.gate == nil {
		q.gate = newCheckGate()
	}
	return q.gate
}

// laneSettings resolves the live settings for a request's lane repo. The
// settings result is nil when the repo has no committed queue options, in
// which case every per-repo value falls back to the request's own.
func (q *Queue) laneSettings(req Request) (int, *config.GitMergeQueue) {
	if !q.live() {
		return 0, nil
	}
	repo, _, _ := strings.Cut(req.Lane, ":")
	return q.CurrentSettings(repo)
}

// batchSize is the group size for the next formed group; groups already
// formed keep the size they were formed with.
func (q *Queue) batchSize(req Request) int {
	if _, settings := q.laneSettings(req); settings != nil && settings.BatchSize >= 1 {
		return settings.BatchSize
	}
	return req.BatchSize
}

// parallelChecks is the per-lane check capacity.
func (q *Queue) parallelChecks(req Request) int {
	if _, settings := q.laneSettings(req); settings != nil && settings.ParallelChecks >= 1 {
		return settings.ParallelChecks
	}
	return req.ParallelChecks
}

// checkCommand is the command current for the next admitted check, or for a
// publish admission comparison.
func (q *Queue) checkCommand(req Request) string {
	if _, settings := q.laneSettings(req); settings != nil && strings.TrimSpace(settings.CheckCommand) != "" {
		return settings.CheckCommand
	}
	return req.CheckCommand
}

// lockHot returns a no-op release when no service guard is wired.
func (q *Queue) lockHot() func() {
	if q.LockHotSettings == nil {
		return func() {}
	}
	return q.LockHotSettings()
}

// acquireCheck admits one integration check. Live mode admits below both
// the shared node cap and the lane's own cap and wakes on every release or
// settings change; legacy mode keeps the static node-wide semaphore.
func (q *Queue) acquireCheck(ctx context.Context, req Request) (func(), error) {
	if !q.live() {
		select {
		case q.checkSlots <- struct{}{}:
			return func() { <-q.checkSlots }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return q.liveGate().acquire(ctx, req.Lane, func() (int, int) {
		node, settings := q.laneSettings(req)
		laneCap := req.ParallelChecks
		if settings != nil && settings.ParallelChecks >= 1 {
			laneCap = settings.ParallelChecks
		}
		return max(1, node), max(1, laneCap)
	})
}

// resetCandidate restores a failed candidate's tracked state before a
// revalidation so the newer command runs on the exact prepared content.
// It is an optional repository capability.
func (q *Queue) resetCandidate(ctx context.Context, c *Candidate) error {
	if g, ok := q.git.(interface {
		resetCandidate(context.Context, *Candidate) error
	}); ok {
		return g.resetCandidate(ctx, c)
	}
	return nil
}

func New(s *store.Store, git Git, checkLimit int) *Queue {
	return &Queue{store: s, git: git, checkSlots: make(chan struct{}, max(1, checkLimit))}
}

// Submit durably queues one immutable reviewed change. Any submitter for the
// same target can advance the lane; only one is responsible for publication.
func (q *Queue) Submit(ctx context.Context, req Request) (Result, error) {
	if q == nil {
		return Result{}, errors.New("Git merge queue is not configured")
	}
	if req.Lane == "" || req.TaskID == "" || req.Remote == "" || req.Branch == "" ||
		req.Ref == "" || req.Head == "" || strings.TrimSpace(req.CheckCommand) == "" {
		return Result{}, errors.New("Git merge queue requires a target, change, reviewed head and check command")
	}
	if _, err := q.git.validateBranchContext(ctx, req.Branch); err != nil {
		return Result{}, err
	}
	if err := q.git.validateChange(ctx, GitChange{Ref: req.Ref, Head: req.Head}, 0); err != nil {
		return Result{}, err
	}
	if req.BatchSize < 1 || req.BatchSize > 128 || req.ParallelChecks < 1 || req.ParallelChecks > 32 {
		return Result{}, errors.New("Git merge queue batch size must be 1–128 and check concurrency 1–32")
	}
	if req.Managed {
		task, err := q.store.Task(ctx, req.TaskID)
		if err != nil {
			return Result{}, err
		}
		if task.EffectiveBaseBranch != "" &&
			(strings.TrimPrefix(req.Branch, "refs/heads/") != task.EffectiveBaseBranch ||
				req.Lane != Lane(task.Repo, task.EffectiveBaseBranch, req.Remote)) {
			return Result{}, errors.New("Git merge queue request does not match the task's bound target")
		}
		if req.RequireApproval && (task.ApprovedSHA != req.Head || task.ReviewedSHA != req.Head) {
			return Result{}, ErrApprovalRequired
		}
		lane, err := q.store.ManagedMergeQueueLane(ctx, req.TaskID, req.Head)
		if err != nil {
			return Result{}, err
		}
		if lane != "" && lane != req.Lane {
			return Result{}, fmt.Errorf("Git queue target changed after %s was queued; restore the prior Git remote and target branch to reconcile", req.TaskID)
		}
	}
	_, err := q.store.EnqueueMerge(ctx, store.MergeQueueEntry{
		Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: req.Managed,
	})
	if err != nil {
		return Result{}, err
	}

	value, _ := q.lanes.LoadOrStore(req.Lane, make(chan struct{}, 1))
	lane := value.(chan struct{})
	for {
		current, err := q.store.MergeQueueEntry(ctx, req.Lane, req.TaskID)
		if err != nil {
			return Result{}, err
		}
		if current.Ref != req.Ref || current.Head != req.Head || current.Managed != req.Managed {
			return Result{}, ErrChangeMoved
		}
		switch current.State {
		case store.MergeMerged:
			return Result{Candidate: current.Candidate}, nil
		case store.MergeRepair:
			if current.AuthorizationRevoked() {
				return Result{}, ErrAuthorizationRevoked
			}
			if message, ok := strings.CutPrefix(current.Reason, "head moved: "); ok {
				return Result{}, fmt.Errorf("%w: %s", ErrChangeMoved, message)
			}
			return Result{}, &repairError{reason: current.Reason, diagnosticID: current.DiagnosticID}
		}
		if current.Managed {
			parked, waiting, err := q.entryHold(ctx, current)
			if err != nil {
				return Result{}, err
			}
			if parked {
				// The task is parked on this exact head awaiting a human
				// approval decision: its row stays queued at the original
				// sequence and is skipped as eligible work. Report the
				// approval requirement so the submitter stops cleanly —
				// only the approval resumes delivery, and a genuine
				// revocation still surfaces as repair through pruning.
				return Result{}, ErrApprovalRequired
			}
			if waiting {
				// The task is parked on a durable external wait for this
				// exact head: no submitter may drive its entry until the
				// scheduler claims it and clears the overlay. Stop cleanly
				// instead of spinning on an ineligible entry.
				return Result{}, fmt.Errorf("%w: task %s parks on an external wait for %s",
					ErrPublishWaiting, current.TaskID, current.Head)
			}
		}

		select {
		case lane <- struct{}{}:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
		err = q.advance(ctx, req)
		<-lane
		switch {
		case errors.Is(err, ErrPublishUnknown), errors.Is(err, ErrTargetMissing), errors.Is(err, ErrPublishWaiting):
			return Result{}, err
		case errors.Is(err, ErrBaseMoved), errors.Is(err, store.ErrConflict), isAdvancementConflict(err):
			// An internal queue advancement conflict — including a publish
			// gate that routed a batch entry to its ready-to-merge state —
			// is not this submitter's failure: refresh on the next pass,
			// where the lane advances past the routed entry.
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		case err != nil:
			return Result{}, err
		}
	}
}

func (q *Queue) advance(ctx context.Context, req Request) error {
	pending, err := q.store.MergeQueueEntries(ctx, req.Lane, store.MergePublishing, 0)
	if err != nil {
		return err
	}
	if len(pending) != 0 {
		return q.reconcile(ctx, req, pending)
	}
	if err := q.store.PruneMergeQueue(ctx, req.Lane); err != nil {
		return err
	}
	// The scheduling window uses the live hot settings; execution reads are
	// serialized at publish admission instead. Only eligible entries join the
	// batch: a managed entry parked on its exact-head ready_to_merge task
	// holds its row without authorizing work and cannot block the window.
	ready, err := q.store.MergeQueueEligibleEntries(ctx, req.Lane, q.batchSize(req)*q.parallelChecks(req))
	if err != nil || len(ready) == 0 {
		return err
	}
	if req.RequireApproval {
		approved := ready[:0]
		for _, entry := range ready {
			ok, err := q.entryApproved(ctx, entry)
			if err != nil {
				return err
			}
			if ok {
				approved = append(approved, entry)
			}
		}
		ready = approved
		if len(ready) == 0 {
			return ErrApprovalRequired
		}
	}
	base, _, err := q.inspect(ctx, req, "")
	if err != nil {
		return err
	}
	if base == "" {
		return missingTarget(req.Branch)
	}
	return q.process(ctx, req, base, ready)
}

func (q *Queue) reconcile(ctx context.Context, req Request, batch []store.MergeQueueEntry) error {
	base, head := batch[0].Base, batch[0].Candidate
	tip, contains, err := q.inspect(ctx, req, head)
	if err != nil {
		return fmt.Errorf("%w: inspect previously attempted publish: %w", ErrPublishUnknown, err)
	}
	if contains {
		return q.store.SetMergeQueueState(ctx, batch, store.MergePublishing, store.MergeMerged, base, head, "")
	}
	if tip == "" {
		return fmt.Errorf("%w: %w", ErrPublishUnknown, missingTarget(req.Branch))
	}
	if tip != base {
		return q.store.SetMergeQueueState(ctx, batch, store.MergePublishing, store.MergeQueued, base, head, "")
	}
	// The expected old tip is still current. Rebuild and retest the exact
	// journaled candidate and repeat only its conditional update. If the
	// earlier push arrives late, the two attempts converge on the same SHA.
	// The final authorization is re-classified in one read transaction, and
	// again under the hot guard inside publish: a task parked on a durable
	// external wait defers the replay with its intent pending — the lane
	// stays protected from a second write until it is claimed again — and a
	// lost authorization is an unknown publish, never a push.
	waiting, revoked, err := q.store.AuthorizeMergeQueuePublish(ctx, batch)
	if err != nil {
		return err
	}
	if len(revoked) > 0 {
		return fmt.Errorf("%w: task %s no longer authorizes the pending candidate", ErrPublishUnknown, revoked[0])
	}
	if len(waiting) > 0 {
		// The submitter is blocked by another member's external wait: mark
		// the deferral as peer-blocked so the caller's park records itself
		// as a peer wait instead of a new external failure.
		return &PeerBlockedReplay{fmt.Errorf("%w: task %s parks on an external wait for %s; the recorded publish stays pending until the task is claimed again",
			ErrPublishWaiting, waiting[0], head)}
	}
	outcome := q.prepare(ctx, req, base, batch)
	if outcome.candidate != nil {
		defer outcome.candidate.Close()
	}
	if outcome.err != nil {
		// The replay re-ran the check under the command current at its
		// admission; a committed change while it ran means the failure is
		// stale. Revalidate the rebuilt candidate before any routing. A
		// failed changed check after this verified non-landing then routes
		// through the ordinary repair path with its diagnostics; anything
		// else stays an uncertain rebuild for reconciliation.
		outcome = q.revalidatedOutcome(ctx, req, outcome)
		if outcome.err != nil {
			if isRepairCause(outcome.err) {
				if err := q.store.SetMergeQueueState(ctx, batch, store.MergePublishing, store.MergeQueued, base, head, ""); err != nil {
					return err
				}
				return q.handleFailedCheck(ctx, req, base, batch, outcome.err)
			}
			return fmt.Errorf("%w: rebuild previously attempted candidate: %w", ErrPublishUnknown, outcome.err)
		}
	}
	if outcome.candidate.Head != head {
		return fmt.Errorf("%w: rebuilt candidate %s differs from the journaled candidate %s", ErrPublishUnknown, outcome.candidate.Head, head)
	}
	return q.publish(ctx, req, batch, outcome.candidate, false, outcome.command)
}

// isRepairCause reports whether a cause belongs to the permanent,
// change-owned failures that route a batch to repair.
func isRepairCause(err error) bool {
	return errors.Is(err, ErrMergeConflict) || errors.Is(err, ErrChangeMoved) ||
		errors.Is(err, ErrCheckFailed) || errors.Is(err, ErrInvalidChange)
}

type checkResult struct {
	candidate *Candidate
	err       error
	command   string // check command this candidate was validated with
}

func changesOf(entries []store.MergeQueueEntry) []GitChange {
	changes := make([]GitChange, 0, len(entries))
	for _, entry := range entries {
		changes = append(changes, GitChange{Ref: entry.Ref, Head: entry.Head})
	}
	return changes
}

func (q *Queue) prepare(ctx context.Context, req Request, base string, prefix []store.MergeQueueEntry) checkResult {
	release, err := q.acquireCheck(ctx, req)
	if err != nil {
		return checkResult{err: err}
	}
	defer release()

	ctx, stop := context.WithTimeout(ctx, candidateCheckTimeout)
	defer stop()
	// The command is read at admission, so a check that waited for capacity
	// starts under the command current when its turn comes.
	command := q.checkCommand(req)
	candidate, err := q.git.Prepare(ctx, req.Remote, req.Branch, base, changesOf(prefix), PrepareOptions{Repo: req.Repo})
	if err == nil {
		err = q.git.Check(ctx, candidate, command)
	}
	return checkResult{candidate: candidate, err: err, command: command}
}

// Validate ordered prefixes in parallel. A later result is eligible to
// publish only after the checked prefix ahead of it has been published.
// Each group takes the batch size current when it is formed; groups already
// formed keep their size. Groups beyond the first are speculative demand:
// their checks wait for live capacity and start when a raise or a release
// wakes them.
func (q *Queue) process(ctx context.Context, req Request, base string, ready []store.MergeQueueEntry) error {
	checkCtx, stopChecks := context.WithCancel(ctx)
	batches := make([]<-chan checkResult, 0, q.parallelChecks(req))
	sizes := make([]int, 0, cap(batches))
	for start := 0; ; {
		end := min(start+q.batchSize(req), len(ready))
		sizes = append(sizes, end-start)
		result := make(chan checkResult, 1)
		batches = append(batches, result)
		go func(prefix []store.MergeQueueEntry) {
			result <- q.prepare(checkCtx, req, base, prefix)
		}(ready[:end])
		if end == len(ready) {
			break
		}
		start = end
	}
	consumed := 0
	defer func() {
		stopChecks()
		for _, result := range batches[consumed:] {
			outcome := <-result
			if outcome.candidate != nil {
				_ = outcome.candidate.Close()
			}
		}
	}()

	previous := base
	for start, index := 0, 0; index < len(batches); index++ {
		end := start + sizes[index]
		outcome := <-batches[index]
		consumed++
		current := ready[start:end]
		if outcome.err != nil {
			stopChecks()
			// A failed check recorded under an obsolete command cannot
			// force repair: revalidate the exact prepared candidate under
			// the command current now before assigning responsibility.
			outcome = q.revalidatedOutcome(ctx, req, outcome)
			if outcome.err != nil {
				if outcome.candidate != nil {
					_ = outcome.candidate.Close()
				}
				if errors.Is(outcome.err, errCheckProxy) {
					// Proxy failures leave the current batch queued, including
					// when an earlier prefix has already landed.
					return q.handleFailedCheck(ctx, req, previous, current, outcome.err)
				}
				if start > 0 {
					// A cumulative prefix may have failed on a source ref
					// that has since landed. Test only these entries on the
					// published tip before assigning responsibility.
					outcome = q.prepare(ctx, req, previous, current)
					if outcome.candidate != nil {
						defer outcome.candidate.Close()
					}
					if outcome.err == nil {
						outcome.err = q.publish(ctx, req, current, outcome.candidate, true, outcome.command)
						if outcome.err == nil {
							return nil
						}
					}
				}
				return q.handleFailedCheck(ctx, req, previous, current, outcome.err)
			}
		}

		next := outcome.candidate.Head
		outcome.candidate.Base = previous
		err := q.publish(ctx, req, current, outcome.candidate, true, outcome.command)
		_ = outcome.candidate.Close()
		if errors.Is(err, ErrChangeMoved) {
			stopChecks()
			return q.handleFailedCheck(ctx, req, previous, current, err)
		}
		if errors.Is(err, ErrCheckFailed) {
			// The stale-check revalidation inside publish failed under the
			// command current now: route as an ordinary failed check.
			stopChecks()
			return q.handleFailedCheck(ctx, req, previous, current, err)
		}
		if err != nil {
			return err
		}
		previous, start = next, end
	}
	return nil
}

func (q *Queue) handleFailedCheck(ctx context.Context, req Request, base string, batch []store.MergeQueueEntry, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case isRepairCause(cause):
	default:
		return cause
	}
	if len(batch) == 1 {
		reason := cause.Error()
		if errors.Is(cause, ErrChangeMoved) {
			reason = "head moved: " + reason
		}
		entry := batch[0]
		var check *checkFailure
		if q.LogRoot != "" && entry.Managed && errors.As(cause, &check) && check.tail != "" {
			var id string
			err := q.store.RecordMergeQueueCheckFailure(ctx, entry, reason, func() string {
				var err error
				id, err = runlog.WriteMergeCheckDiagnostic(q.LogRoot, entry.TaskID, check.tail)
				if err != nil {
					logCheckDiagnosticError("persist", err)
				}
				return id
			})
			if err != nil && id != "" {
				if removeErr := runlog.DiscardMergeCheckDiagnostic(q.LogRoot, entry.TaskID, id); removeErr != nil {
					logCheckDiagnosticError("discard uncommitted", removeErr)
				}
			}
			return err
		}
		return q.store.SetMergeQueueState(ctx, batch, store.MergeQueued, store.MergeRepair, "", "", reason)
	}

	// Probe the earliest half against the currently published tip. If it is
	// clean, land it and re-evaluate the remaining changes on that actual tip.
	// The failure may be an interaction between otherwise good changes.
	left := batch[:len(batch)/2]
	outcome := q.prepare(ctx, req, base, left)
	if outcome.candidate != nil {
		defer outcome.candidate.Close()
	}
	if outcome.err != nil {
		// A committed settings change while this check ran means the failure
		// is stale: revalidate the exact candidate before assigning repair.
		outcome = q.revalidatedOutcome(ctx, req, outcome)
		if outcome.err != nil {
			return q.handleFailedCheck(ctx, req, base, left, outcome.err)
		}
	}
	err := q.publish(ctx, req, left, outcome.candidate, true, outcome.command)
	if errors.Is(err, ErrChangeMoved) || errors.Is(err, ErrCheckFailed) {
		return q.handleFailedCheck(ctx, req, base, left, err)
	}
	return err
}

func (q *Queue) publish(ctx context.Context, req Request, entries []store.MergeQueueEntry, candidate *Candidate, claim bool, checkCommand string) error {
	// checkCommand is the command the candidate was last validated with;
	// admission compares it against the command current under the guard.
	verifyCtx, stopVerify := context.WithTimeout(ctx, publishRefReadTimeout)
	err := q.git.Verify(verifyCtx, req.Remote, changesOf(entries))
	stopVerify()
	if err != nil {
		if !claim {
			return fmt.Errorf("%w: verify source of previously attempted publish: %w", ErrPublishUnknown, err)
		}
		return err
	}
	readCtx := ctx
	releasePublish := func() {}
	if q.BeginPublish != nil {
		publishCtx, leave, err := q.BeginPublish(ctx)
		if err != nil {
			return err
		}
		releasePublish = sync.OnceFunc(leave)
		defer releasePublish()
		ctx = publishCtx
	}
	base, head := candidate.Base, candidate.Head
	if req.RequireApproval {
		for _, entry := range entries {
			approved, err := q.entryApproved(ctx, entry)
			if err != nil {
				return err
			}
			if !approved {
				if !claim {
					return fmt.Errorf("%w: %w", ErrPublishUnknown, ErrApprovalRequired)
				}
				return store.ErrConflict
			}
		}
	}
	// Admission serializes the final command comparison, the managed review
	// hook, and the durable write claim against a config publication. The
	// guard is always released before the remote write and its readback, so
	// a committed settings change can complete while the push is pending. A
	// comparison mismatch means the recorded check is stale: the guard is
	// dropped, the exact publish candidate is revalidated under the command
	// current now, the source refs are re-verified because the re-run
	// materially delays the write, and admission retries.
	for attempt := 0; ; attempt++ {
		release := q.lockHot()
		live := q.checkCommand(req)
		if live == checkCommand {
			err := q.admitPublish(ctx, entries, candidate, claim)
			release()
			if err != nil {
				return err
			}
			break
		}
		release()
		if attempt+1 >= maxStaleAdmissions {
			if !claim {
				return fmt.Errorf("%w: %w", ErrPublishUnknown, errSettingsChurn)
			}
			return errSettingsChurn
		}
		checkCtx, stopCheck := context.WithTimeout(ctx, candidateCheckTimeout)
		checkErr := q.git.Check(checkCtx, candidate, live)
		stopCheck()
		if checkErr != nil {
			if !claim {
				return fmt.Errorf("%w: revalidate recorded publish under the current command: %w", ErrPublishUnknown, checkErr)
			}
			return checkErr
		}
		verifyCtx, stopVerify := context.WithTimeout(ctx, publishRefReadTimeout)
		verr := q.git.Verify(verifyCtx, req.Remote, changesOf(entries))
		stopVerify()
		if verr != nil {
			if !claim {
				return fmt.Errorf("%w: verify source of previously attempted publish: %w", ErrPublishUnknown, verr)
			}
			return verr
		}
		checkCommand = live
	}
	publishCtx, stopPublish := context.WithTimeout(ctx, publishTimeout)
	err = q.git.Publish(publishCtx, req.Remote, req.Branch, candidate)
	stopPublish()
	// A canceled read leaves the durable publishing intent for reconciliation.
	// End the write barrier before starting the potentially long readback.
	releasePublish()
	ctx = readCtx
	if err != nil {
		if !claim && (errors.Is(err, ErrTargetMissing) || errors.Is(err, ErrBaseMoved)) {
			return fmt.Errorf("%w: %w", ErrPublishUnknown, err)
		}
		if errors.Is(err, ErrBaseMoved) || errors.Is(err, ErrTargetMissing) {
			if stateErr := q.store.SetMergeQueueState(ctx, entries, store.MergePublishing, store.MergeQueued, base, head, ""); stateErr != nil {
				return stateErr
			}
		}
		if !errors.Is(err, ErrPublishUnknown) {
			return err
		}
		// A lost acknowledgement may still be resolved by a read in this
		// same turn. The journal remains pending unless Git confirms it.
		tip, contains, inspectErr := q.inspect(ctx, req, head)
		if inspectErr == nil && tip == "" {
			return fmt.Errorf("%w: %w", err, missingTarget(req.Branch))
		}
		if !contains || inspectErr != nil {
			return errors.Join(err, inspectErr)
		}
		return q.store.SetMergeQueueState(ctx, entries, store.MergePublishing, store.MergeMerged, base, head, "")
	}
	tip, contains, err := q.inspect(ctx, req, head)
	if err != nil {
		return fmt.Errorf("%w: verify published Git candidate: %w", ErrPublishUnknown, err)
	}
	if tip == "" {
		return fmt.Errorf("%w: %w", ErrPublishUnknown, missingTarget(req.Branch))
	}
	if !contains {
		return fmt.Errorf("%w: target %s does not contain checked candidate %s", ErrPublishUnknown, tip, head)
	}
	return q.store.SetMergeQueueState(ctx, entries, store.MergePublishing, store.MergeMerged, base, head, "")
}

func (q *Queue) inspect(ctx context.Context, req Request, candidate string) (string, bool, error) {
	return q.git.Inspect(ctx, req.Remote, req.Branch, candidate, InspectOptions{
		Repo: req.Repo, FetchTimeout: req.FetchTimeout,
	})
}

// admitPublish runs the managed review hook for every entry and, on a fresh
// claim, durably admits the write by recording the publishing intent with
// the exact base and candidate proof. It must run under the hot settings
// guard. A gate refusal that routed an entry to its ready-to-merge state is
// returned as an advancement conflict: on a fresh claim nothing was written,
// and a pending intent releases its journal first so the lane can advance
// past the routed entry.
func (q *Queue) admitPublish(ctx context.Context, entries []store.MergeQueueEntry, candidate *Candidate, claim bool) error {
	if q.BeforeManagedPublish != nil {
		for _, entry := range entries {
			if !entry.Managed {
				continue
			}
			entry.Base = candidate.Base
			err := q.BeforeManagedPublish(ctx, entry)
			if err == nil {
				continue
			}
			if errors.Is(err, ErrHostedChecksNotGreen) || errors.Is(err, ErrApprovalRequired) {
				// A replay reaches admission only after Git proved the intent
				// absent. Release the batch before retiring a single entry.
				if !claim {
					if qerr := q.store.SetMergeQueueState(ctx, entries, store.MergePublishing, store.MergeQueued, candidate.Base, candidate.Head, ""); qerr != nil {
						return qerr
					}
				}
				if errors.Is(err, ErrHostedChecksNotGreen) {
					if qerr := q.store.ReturnMergeQueueToReview(ctx, entry); qerr != nil {
						return qerr
					}
				}
				return &advancementConflict{err}
			}
			if !claim {
				// Keep the hook failure's chain: its typed external class
				// rides the error and must stay readable by the wait policy.
				return fmt.Errorf("%w: revalidate recorded publish: %w", ErrPublishUnknown, err)
			}
			return err
		}
	}
	if claim {
		return q.store.SetMergeQueueState(ctx, entries, store.MergeQueued, store.MergePublishing, candidate.Base, candidate.Head, "")
	}
	// A replayed write re-checks the recorded batch's authorization in one
	// read transaction as its final gate, under the hot settings guard and
	// immediately before the remote write: a task parked on a durable
	// external wait defers the write with its recorded intent pending, and a
	// lost authorization is an unknown publish, never a push.
	waiting, revoked, err := q.store.AuthorizeMergeQueuePublish(ctx, entries)
	if err != nil {
		return err
	}
	if len(revoked) > 0 {
		return fmt.Errorf("%w: task %s no longer authorizes the pending candidate", ErrPublishUnknown, revoked[0])
	}
	if len(waiting) > 0 {
		return &PeerBlockedReplay{fmt.Errorf("%w: task %s parks on an external wait for %s; the recorded publish stays pending until the task is claimed again",
			ErrPublishWaiting, waiting[0], candidate.Head)}
	}
	return nil
}

// revalidatedOutcome resolves a failed check result against the command
// current now. A failure recorded under an obsolete command cannot force
// repair: the exact prepared candidate is restored and revalidated under
// the live command. Passing leaves the outcome publishable; a fresh failure
// or a non-check failure is returned unchanged for ordinary routing.
func (q *Queue) revalidatedOutcome(ctx context.Context, req Request, outcome checkResult) checkResult {
	var failure *checkFailure
	live := q.checkCommand(req)
	if outcome.candidate == nil || !errors.As(outcome.err, &failure) || live == outcome.command {
		return outcome
	}
	if err := q.resetCandidate(ctx, outcome.candidate); err != nil {
		return checkResult{candidate: outcome.candidate, err: err, command: outcome.command}
	}
	checkCtx, stop := context.WithTimeout(ctx, candidateCheckTimeout)
	defer stop()
	if err := q.git.Check(checkCtx, outcome.candidate, live); err != nil {
		return checkResult{candidate: outcome.candidate, err: err, command: live}
	}
	return checkResult{candidate: outcome.candidate, command: live}
}

func (q *Queue) entryApproved(ctx context.Context, entry store.MergeQueueEntry) (bool, error) {
	if !entry.Managed {
		return true, nil
	}
	task, err := q.store.Task(ctx, entry.TaskID)
	if err != nil {
		return false, err
	}
	return task.ApprovedSHA == entry.Head && task.ReviewedSHA == entry.Head, nil
}

// entryHold reports whether the entry's managed task currently holds its
// queued row without authorizing work: parked on the entry's exact head
// awaiting a human approval decision, or parked on a durable external wait
// for that head. A missing task row is neither — pruning decides that
// outcome.
func (q *Queue) entryHold(ctx context.Context, entry store.MergeQueueEntry) (approval, waiting bool, err error) {
	task, err := q.store.Task(ctx, entry.TaskID)
	if errors.Is(err, store.ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	approval = task.State == store.ReadyToMerge && task.ReviewedSHA == entry.Head
	waiting = task.State == store.Queued && task.ResumeState == store.Merging &&
		task.ExternalWait != nil && task.ReviewedSHA == entry.Head
	return approval, waiting, nil
}

func logCheckDiagnosticError(phase string, err error) {
	// Local paths are unnecessary to explain a write failure and may carry
	// operator data. The operations here use fixed names and OS error causes.
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	log.Printf("mergequeue: %s check diagnostic: %s", phase, github.SummarizeDiagnostic(err.Error()))
}
