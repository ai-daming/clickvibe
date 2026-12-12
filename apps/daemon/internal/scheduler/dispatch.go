package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// Dispatch is the legacy entry point: admission wakes only on its internal
// ticker and task-completion signal. External failures finalize through the
// shared default schedule.
func Dispatch(ctx context.Context, db *store.Store, capacity int,
	enabledRepos func(context.Context) ([]string, error),
	execute func(context.Context, store.Task) error,
) {
	DispatchWithWake(ctx, db, capacity, enabledRepos, execute, nil)
}

// DispatchWithWake additionally accepts an optional buffered wake channel.
// A value on wake triggers an immediate admission pass (after successful
// control-API mutations or config reloads). Wake channels are buffered with
// capacity one and producers never block; a pending wake already guarantees
// the next pass observes current state, so wakes are never replayed or
// coalesced beyond the buffer.
func DispatchWithWake(ctx context.Context, db *store.Store, capacity int,
	enabledRepos func(context.Context) ([]string, error),
	execute func(context.Context, store.Task) error,
	wake <-chan struct{},
) {
	repoAdmissions := func(admissionCtx context.Context) ([]store.RepoAdmission, error) {
		repos, err := enabledRepos(admissionCtx)
		if err != nil {
			return nil, err
		}
		admissions := make([]store.RepoAdmission, len(repos))
		for i, repo := range repos {
			admissions[i] = store.RepoAdmission{Repo: repo}
		}
		return admissions, nil
	}
	DispatchOwned(ctx, ctx, db, capacity, repoAdmissions, execute, wake, nil, nil)
}

type Adopted struct {
	Task store.Task
	Done <-chan error
}

type claimOperation = func(admissionCtx context.Context, exclude store.ClaimExclusion) (store.Task, bool, error)

// DispatchOwned stops admitting work with admissionCtx while already-owned
// executions retain runCtx until the daemon has settled its remote writes.
// Adopted executions are registered before the first claim. repoAdmissions
// supplies the local effective repository configuration before each claim.
// externalBackoff spaces consecutive attempts on one parked external failure
// (issue #454); nil applies the shared default schedule.
func DispatchOwned(admissionCtx, runCtx context.Context, db *store.Store, capacity int,
	repoAdmissions func(context.Context) ([]store.RepoAdmission, error),
	execute func(context.Context, store.Task) error, wake <-chan struct{}, adopted []Adopted,
	externalBackoff func(attempt int) time.Duration,
) {
	dispatchOwned(admissionCtx, runCtx, db, execute, wake, adopted, externalBackoff,
		func(ctx context.Context) (claimOperation, error) {
			// The repository snapshot is resolved before the finalization lock
			// is taken; the captured snapshot feeds the legacy Store claim.
			repos, err := repoAdmissions(ctx)
			if err != nil {
				return nil, err
			}
			return func(admissionCtx context.Context, exclude store.ClaimExclusion) (store.Task, bool, error) {
				return db.ClaimReposExcluding(admissionCtx, capacity, repos, exclude)
			}, nil
		})
}

// DispatchOwnedWithClaim uses claim for each admission attempt. The scheduler
// holds its session lock while claim applies the supplied exclusions.
func DispatchOwnedWithClaim(admissionCtx, runCtx context.Context, db *store.Store,
	claim func(context.Context, store.ClaimExclusion) (store.Task, bool, error),
	execute func(context.Context, store.Task) error, wake <-chan struct{}, adopted []Adopted,
	externalBackoff func(attempt int) time.Duration,
) {
	dispatchOwned(admissionCtx, runCtx, db, execute, wake, adopted, externalBackoff,
		func(context.Context) (claimOperation, error) {
			return claim, nil
		})
}

func dispatchOwned(admissionCtx, runCtx context.Context, db *store.Store,
	execute func(context.Context, store.Task) error, wake <-chan struct{}, adopted []Adopted,
	externalBackoff func(attempt int) time.Duration,
	prepareClaim func(admissionCtx context.Context) (claimOperation, error),
) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var running sync.WaitGroup
	defer running.Wait()
	finished := make(chan struct{}, 1)
	var sessionsMu sync.Mutex
	sessions := make(map[string]store.Task)
	// tracked maps every task with a live execution to the task revision
	// observed when the dispatch began tracking it. It is only touched under
	// sessionsMu, which the finalization shares with the claim loop so no
	// admission pass observes a torn state. A deferred committed Reviewer CI
	// handoff keeps its exclusion through the Store-owned synchronized task
	// hold instead, so the hold also covers startup recovery and outlives
	// this dispatch lifetime's session map.
	tracked := make(map[string]int64)
	track := func(task store.Task, run func() error) {
		running.Add(1)
		go func() {
			defer running.Done()
			err := run()
			sessionsMu.Lock()
			// A parked controller normally consumes the re-claim itself.
			// Finalization must share the Claim lock, and the hold recorded
			// on the Store during finalization is observed by every later
			// admission pass, so a durable successor never strands a slot.
			latestClaim := sessions[task.ID]
			finishTask(admissionCtx, db, latestClaim, err,
				latestClaim.ExecutionGeneration != task.ExecutionGeneration, externalBackoff)
			delete(sessions, task.ID)
			delete(tracked, task.ID)
			sessionsMu.Unlock()
			select {
			case finished <- struct{}{}:
			default:
			}
		}()
	}
	for _, execution := range adopted {
		sessionsMu.Lock()
		sessions[execution.Task.ID] = execution.Task
		tracked[execution.Task.ID] = execution.Task.Revision
		sessionsMu.Unlock()
		track(execution.Task, func() error { return <-execution.Done })
	}
	for admissionCtx.Err() == nil {
		claim, err := prepareClaim(admissionCtx)
		if err == nil && admissionCtx.Err() == nil {
			var task store.Task
			var claimed bool
			sessionsMu.Lock()
			task, claimed, err = claim(admissionCtx, store.ClaimExclusion{
				Tracked: tracked,
			})
			if claimed {
				if _, live := sessions[task.ID]; live {
					sessions[task.ID] = task
					sessionsMu.Unlock()
					continue
				}
				sessions[task.ID] = task
				tracked[task.ID] = task.Revision
				sessionsMu.Unlock()
				track(task, func() error { return execute(runCtx, task) })
				continue
			}
			sessionsMu.Unlock()
		}
		if err != nil && admissionCtx.Err() == nil {
			log.Printf("scheduler: %v", err)
		}
		select {
		case <-ticker.C:
		case <-finished:
		case <-wake:
		case <-admissionCtx.Done():
			return
		}
	}
}

func finishTask(ctx context.Context, db *store.Store, task store.Task, err error, reclaimed bool,
	externalBackoff func(attempt int) time.Duration) {
	if errors.Is(err, store.ErrDeferredReviewerCleanup) {
		// A committed detached Reviewer CI handoff deferred its verified
		// teardown: the route, sidecar, scratch and recovery run stay
		// committed, so the row is preserved untouched and the Store-owned
		// synchronized task hold keeps exactly this task out of admissions
		// (including slot counts and merge priority) until the restart settle
		// path verifies the cleanup. The hold reason keeps its trailing
		// cause whatever the managed path lengths ahead of it are.
		// Unrelated tasks stay claimable.
		cause := github.SummarizeCause(err.Error())
		db.HoldTask(task.ID, cause)
		log.Printf("task %s: %s. To recover the committed Reviewer CI handoff, restart the daemon to settle the deferred teardown.",
			task.ID, cause)
		return
	}
	if errors.Is(err, store.ErrConflict) {
		return
	}
	var persistence store.PausePersistenceError
	if errors.As(err, &persistence) {
		// The typed error carries only its owner execution's generation, so a
		// newer claim or ABA round trip already outlives the hold.
		db.HoldFailedFinalization(task.ID, persistence.ExecutionGeneration)
		log.Printf("task %s: %s. Restore local storage and restart the daemon to reconcile the recorded state.", task.ID, persistence.Diagnostic)
		return
	}
	// An effect error can advance the finalization snapshot only from the
	// claim registered under sessionsMu, including a parked reclaim.
	generation := task.ExecutionGeneration
	var effect store.EffectExecutionError
	if errors.As(err, &effect) {
		if effect.TaskID != task.ID || effect.ClaimGeneration != task.ExecutionGeneration {
			return
		}
		generation = effect.EffectGeneration
	}
	if ctx.Err() != nil {
		return
	}
	diagnosticText := func() string {
		if err == nil {
			return "execution returned before completing its active stage"
		}
		if label, ok := store.StorageDiagnostic(err); ok {
			return label
		}
		return github.SummarizeDiagnostic(err.Error())
	}
	operation := "read task for finalization"
	var prompt string
	finalizeErr := db.Change(ctx, func(tx *store.Tx) error {
		current, readErr := tx.Task(task.ID)
		if readErr != nil {
			return readErr
		}
		// Check ownership and pause in the same transaction. A scheduler
		// reclaim updates the registered claim for the existing controller
		// under sessionsMu; a claim outside that session leaves it stale.
		if !store.IsActive(current.State) || current.ExecutionGeneration != generation {
			return nil
		}
		if reclaimed && err == nil && current.PendingEffect == "" {
			operation = "persist re-queue after claim"
			current.State, current.ResumeState = store.Queued, current.State
			return tx.SaveTask(&current)
		}
		// A classed external failure that escaped the runner gate waits here
		// under the same ownership check instead of pausing for a human: the
		// shared policy derives the park, the revision and execution-generation
		// guard applies inside the primitive, and no attention row is produced.
		// Deterministic failures and causes without external evidence fall
		// through to the existing reconcile pause.
		if err != nil {
			prompt = ""
			if park, ok := hitl.ExternalWaitPark(current, err, diagnosticText(),
				hitl.FailureScope{Repo: current.Repo}, externalBackoff, time.Now().UTC()); ok {
				operation = "persist external wait park"
				_, parkErr := tx.ParkExternalWait(current, park)
				return parkErr
			}
		}
		operation = "persist reconcile pause"
		prompt = fmt.Sprintf("Execution paused during the %s stage: %s", current.State, diagnosticText())
		attention := store.Attention{Kind: hitl.KindReconcileRequired, Prompt: prompt}
		var produce func(*store.Tx, store.Task) (string, error)
		// Only typed CLI diagnostics, context diagnostics, and causes that
		// carry their own external failure class (gitexec.FailureClassOf) have
		// fresh outbound evidence; the class rides the durable pause cause.
		_, classified := gitexec.FailureClassOf(err)
		var diagnostic github.Diagnostic
		if errors.As(err, &diagnostic) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || classified {
			bind := hitl.ReconcileCauseEvidence(err)
			produce = func(tx *store.Tx, current store.Task) (string, error) { return bind(ctx, tx, current, attention) }
		}
		return tx.SetAttention(current, store.Reconcile, attention.Kind, prompt, produce)
	})
	if finalizeErr != nil {
		if errors.Is(finalizeErr, store.ErrConflict) || errors.Is(finalizeErr, store.ErrNotFound) || ctx.Err() != nil {
			return
		}
		db.HoldFailedFinalization(task.ID, generation)
		log.Printf("task %s %s stage: %s. %s: %s. Restore local storage and restart the daemon to reconcile the recorded state.",
			task.ID, task.State, diagnosticText(), operation, store.FinalizationDiagnostic(finalizeErr))
		return
	}
	if prompt != "" {
		log.Printf("task %s: %s", task.ID, prompt)
	}
}
