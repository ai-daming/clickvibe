package scheduler

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Dispatch is the legacy entry point: admission wakes only on its internal
// ticker and task-completion signal.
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
	DispatchOwned(ctx, ctx, db, capacity, enabledRepos, execute, wake, nil)
}

type Adopted struct {
	Task store.Task
	Done <-chan error
}

// DispatchOwned stops admitting work with admissionCtx while already-owned
// executions retain runCtx until the daemon has settled its remote writes.
// Adopted executions are registered before the first claim.
func DispatchOwned(admissionCtx, runCtx context.Context, db *store.Store, capacity int,
	enabledRepos func(context.Context) ([]string, error),
	execute func(context.Context, store.Task) error, wake <-chan struct{}, adopted []Adopted,
) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var running sync.WaitGroup
	defer running.Wait()
	finished := make(chan struct{}, 1)
	var sessionsMu sync.Mutex
	sessions := make(map[string]bool)
	// tracked maps every task with a live execution to the task revision
	// observed when the dispatch began tracking it; deferred holds the task
	// IDs whose committed Reviewer CI handoff deferred its teardown. Both are
	// only touched under sessionsMu, which the finalization shares with the
	// claim loop so no admission pass observes a torn state.
	tracked := make(map[string]int64)
	deferred := make(map[string]bool)
	track := func(task store.Task, run func() error) {
		running.Add(1)
		go func() {
			defer running.Done()
			err := run()
			sessionsMu.Lock()
			// A parked controller normally consumes the re-claim itself.
			// Finalization must share the Claim lock, and the deferred
			// marker recorded here outlives the session for the rest of the
			// dispatch lifetime so a durable successor never strands a slot.
			finishTask(admissionCtx, db, task, err, sessions[task.ID], deferred)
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
		sessions[execution.Task.ID] = false
		tracked[execution.Task.ID] = execution.Task.Revision
		sessionsMu.Unlock()
		track(execution.Task, func() error { return <-execution.Done })
	}
	for admissionCtx.Err() == nil {
		repos, err := enabledRepos(admissionCtx)
		if err == nil {
			for admissionCtx.Err() == nil {
				var task store.Task
				var claimed bool
				sessionsMu.Lock()
				task, claimed, err = db.ClaimExcluding(admissionCtx, capacity, repos, store.ClaimExclusion{
					Deferred: deferred,
					Tracked:  tracked,
				})
				if err != nil || !claimed {
					sessionsMu.Unlock()
					break
				}
				if _, live := sessions[task.ID]; live {
					sessions[task.ID] = true
					sessionsMu.Unlock()
					continue
				}
				sessions[task.ID] = false
				tracked[task.ID] = task.Revision
				sessionsMu.Unlock()
				track(task, func() error { return execute(runCtx, task) })
			}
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
	deferred map[string]bool) {
	if errors.Is(err, store.ErrDeferredReviewerCleanup) {
		// A committed detached Reviewer CI handoff deferred its verified
		// teardown: the route, sidecar, scratch and recovery run stay
		// committed, so the row is preserved untouched and the task is kept
		// out of this dispatch lifetime's admissions; only the restart
		// settle path recovers it.
		deferred[task.ID] = true
		log.Printf("task %s: %s. To recover the committed Reviewer CI handoff, restart the daemon to settle the deferred teardown.",
			task.ID, github.SummarizeDiagnostic(err.Error()))
		return
	}
	if ctx.Err() != nil {
		return
	}
	current, readErr := db.Task(ctx, task.ID)
	if readErr != nil {
		log.Printf("task %s status: %v", task.ID, readErr)
		return
	}
	switch current.State {
	case store.Running, store.Reviewing, store.Merging:
		if reclaimed && err == nil {
			_, queueErr := db.UpdateTask(ctx, task.ID, current.State, func(t *store.Task) error {
				t.State, t.ResumeState = store.Queued, current.State
				return nil
			})
			if queueErr != nil && !errors.Is(queueErr, store.ErrConflict) {
				log.Printf("task %s re-queue after claim: %v", task.ID, queueErr)
			}
			return
		}
		if err == nil {
			err = errors.New("execution returned before completing its active stage")
		}
		channel := hitl.ControlAPI{Store: db}
		attention := store.Attention{Kind: hitl.KindReconcileRequired, Prompt: err.Error()}
		if noteErr := channel.Notify(ctx, attention, current); noteErr != nil {
			log.Printf("task %s reconcile: %v", task.ID, noteErr)
		}
	}
	if err != nil {
		log.Printf("task %s: %v", task.ID, err)
	}
}
