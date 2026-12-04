package scheduler

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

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
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var running sync.WaitGroup
	defer running.Wait()
	finished := make(chan struct{}, 1)
	var sessionsMu sync.Mutex
	sessions := make(map[string]bool)
	for ctx.Err() == nil {
		repos, err := enabledRepos(ctx)
		if err == nil {
			for ctx.Err() == nil {
				var task store.Task
				var claimed bool
				sessionsMu.Lock()
				task, claimed, err = db.Claim(ctx, capacity, repos)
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
				sessionsMu.Unlock()
				running.Add(1)
				go func() {
					defer running.Done()
					err := execute(ctx, task)
					sessionsMu.Lock()
					// A parked controller normally consumes the re-claim itself.
					// Finalize under the same lock as Claim so a finishing
					// execution cannot reconcile a newly admitted execution.
					finishTask(ctx, db, task, err, sessions[task.ID])
					delete(sessions, task.ID)
					sessionsMu.Unlock()
					select {
					case finished <- struct{}{}:
					default:
					}
				}()
			}
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("scheduler: %v", err)
		}
		select {
		case <-ticker.C:
		case <-finished:
		case <-wake:
		case <-ctx.Done():
			return
		}
	}
}

func finishTask(ctx context.Context, db *store.Store, task store.Task, err error, reclaimed bool) {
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
