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

func Dispatch(ctx context.Context, db *store.Store, workers int,
	limitsFor func(context.Context) ([]store.RepoLimit, error),
	execute func(context.Context, store.Task) error,
) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var running sync.WaitGroup
	defer running.Wait()
	finished := make(chan struct{}, 1)
	lastCheckpoint := time.Now()
	for ctx.Err() == nil {
		if now := time.Now(); now.Sub(lastCheckpoint) >= 10*time.Second {
			lastCheckpoint = now
			if err := db.CheckpointActive(ctx, now); err != nil && ctx.Err() == nil {
				log.Printf("checkpoint active tasks: %v", err)
			}
		}
		limits, err := limitsFor(ctx)
		if err == nil {
			for ctx.Err() == nil {
				var task store.Task
				var claimed bool
				task, claimed, err = db.Claim(ctx, workers, limits)
				if err != nil || !claimed {
					break
				}
				running.Add(1)
				go func() {
					defer running.Done()
					runTask(ctx, db, task, execute)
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
		case <-ctx.Done():
			return
		}
	}
}

func runTask(ctx context.Context, db *store.Store, task store.Task, execute func(context.Context, store.Task) error) {
	err := execute(ctx, task)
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
