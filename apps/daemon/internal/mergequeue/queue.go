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

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// ErrNeedsRepair identifies a change that could not be integrated or passed
// independently into the target. The caller can return it to development.
var ErrNeedsRepair = errors.New("change needs integration repair")

// ErrAuthorizationRevoked identifies a task whose local state no longer
// authorizes publishing the queued reviewed head.
var ErrAuthorizationRevoked = errors.New("task no longer authorizes the queued change")

// ErrApprovalRequired identifies a managed entry that has no exact human approval.
var ErrApprovalRequired = errors.New("merge queue requires approval of the reviewed head")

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

		select {
		case lane <- struct{}{}:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
		err = q.advance(ctx, req)
		<-lane
		switch {
		case errors.Is(err, ErrPublishUnknown), errors.Is(err, ErrTargetMissing):
			return Result{}, err
		case errors.Is(err, ErrBaseMoved), errors.Is(err, store.ErrConflict):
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
	ready, err := q.store.MergeQueueEntries(ctx, req.Lane, store.MergeQueued, req.BatchSize*req.ParallelChecks)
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
	for _, entry := range batch {
		if !entry.Managed {
			continue
		}
		task, taskErr := q.store.Task(ctx, entry.TaskID)
		if taskErr != nil || (task.State != store.Merging &&
			!(task.State == store.Queued && task.ResumeState == store.Merging)) || task.ReviewedSHA != entry.Head {
			return fmt.Errorf("%w: task %s no longer authorizes the pending candidate", ErrPublishUnknown, entry.TaskID)
		}
	}
	outcome := q.prepare(ctx, req, base, batch)
	if outcome.candidate != nil {
		defer outcome.candidate.Close()
	}
	if outcome.err != nil {
		return fmt.Errorf("%w: rebuild previously attempted candidate: %w", ErrPublishUnknown, outcome.err)
	}
	if outcome.candidate.Head != head {
		return fmt.Errorf("%w: rebuilt candidate %s differs from the journaled candidate %s", ErrPublishUnknown, outcome.candidate.Head, head)
	}
	return q.publish(ctx, req, batch, outcome.candidate, false)
}

type checkResult struct {
	candidate *Candidate
	err       error
}

func changesOf(entries []store.MergeQueueEntry) []GitChange {
	changes := make([]GitChange, 0, len(entries))
	for _, entry := range entries {
		changes = append(changes, GitChange{Ref: entry.Ref, Head: entry.Head})
	}
	return changes
}

func (q *Queue) prepare(ctx context.Context, req Request, base string, prefix []store.MergeQueueEntry) checkResult {
	select {
	case q.checkSlots <- struct{}{}:
		defer func() { <-q.checkSlots }()
	case <-ctx.Done():
		return checkResult{err: ctx.Err()}
	}

	ctx, stop := context.WithTimeout(ctx, candidateCheckTimeout)
	defer stop()
	candidate, err := q.git.Prepare(ctx, req.Remote, req.Branch, base, changesOf(prefix), PrepareOptions{Repo: req.Repo})
	if err == nil {
		err = q.git.Check(ctx, candidate, req.CheckCommand)
	}
	return checkResult{candidate: candidate, err: err}
}

// Validate ordered prefixes in parallel. A later result is eligible to
// publish only after the checked prefix ahead of it has been published.
func (q *Queue) process(ctx context.Context, req Request, base string, ready []store.MergeQueueEntry) error {
	checkCtx, stopChecks := context.WithCancel(ctx)
	batches := make([]<-chan checkResult, 0, req.ParallelChecks)
	for end := req.BatchSize; ; end += req.BatchSize {
		end = min(end, len(ready))
		result := make(chan checkResult, 1)
		batches = append(batches, result)
		go func(prefix []store.MergeQueueEntry) {
			result <- q.prepare(checkCtx, req, base, prefix)
		}(ready[:end])
		if end == len(ready) {
			break
		}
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
		end := min(start+req.BatchSize, len(ready))
		outcome := <-batches[index]
		consumed++
		current := ready[start:end]
		if outcome.err != nil {
			if outcome.candidate != nil {
				_ = outcome.candidate.Close()
			}
			stopChecks()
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
					outcome.err = q.publish(ctx, req, current, outcome.candidate, true)
					if outcome.err == nil {
						return nil
					}
				}
			}
			return q.handleFailedCheck(ctx, req, previous, current, outcome.err)
		}

		next := outcome.candidate.Head
		outcome.candidate.Base = previous
		err := q.publish(ctx, req, current, outcome.candidate, true)
		_ = outcome.candidate.Close()
		if errors.Is(err, ErrChangeMoved) {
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
	case errors.Is(cause, ErrMergeConflict), errors.Is(cause, ErrChangeMoved), errors.Is(cause, ErrCheckFailed), errors.Is(cause, ErrInvalidChange):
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
		return q.handleFailedCheck(ctx, req, base, left, outcome.err)
	}
	err := q.publish(ctx, req, left, outcome.candidate, true)
	if errors.Is(err, ErrChangeMoved) {
		return q.handleFailedCheck(ctx, req, base, left, err)
	}
	return err
}

func (q *Queue) publish(ctx context.Context, req Request, entries []store.MergeQueueEntry, candidate *Candidate, claim bool) error {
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
	if q.BeforeManagedPublish != nil {
		for _, entry := range entries {
			if entry.Managed {
				entry.Base = base
				if err := q.BeforeManagedPublish(ctx, entry); err != nil {
					if !claim {
						return fmt.Errorf("%w: revalidate recorded publish: %v", ErrPublishUnknown, err)
					}
					return err
				}
			}
		}
	}
	if claim {
		if err := q.store.SetMergeQueueState(ctx, entries, store.MergeQueued, store.MergePublishing, base, head, ""); err != nil {
			return err
		}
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

func logCheckDiagnosticError(phase string, err error) {
	// Local paths are unnecessary to explain a write failure and may carry
	// operator data. The operations here use fixed names and OS error causes.
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	log.Printf("mergequeue: %s check diagnostic: %s", phase, github.SummarizeDiagnostic(err.Error()))
}
