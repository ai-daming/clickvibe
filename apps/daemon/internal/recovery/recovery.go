package recovery

import (
	"context"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Startup reconciles tasks whose executing process belonged to an earlier daemon instance.
func Startup(ctx context.Context, db *store.Store) error {
	if err := db.ClearActiveClock(ctx); err != nil {
		return err
	}
	runs, err := db.LegacyRuns(ctx, "", true)
	if err != nil {
		return err
	}
	live := make(map[string]store.Run)
	for _, run := range runs {
		if IsLive(ctx, run) {
			live[run.TaskID] = run
			continue
		}
		if err := db.FinishRun(ctx, interrupted(run)); err != nil {
			return err
		}
	}

	if err := restoreActors(ctx, db); err != nil {
		return err
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil {
		return err
	}
	for _, task := range tasks {
		switch task.State {
		case store.Running, store.Reviewing, store.Merging:
			prompt := "The daemon stopped while this task was active. Check the worktree and GitHub before resuming."
			if task.PendingEffect != "" {
				prompt = fmt.Sprintf("The daemon stopped during %s. Check the remote result before resolving this task.", task.PendingEffect)
			}
			if run, ok := live[task.ID]; ok {
				role := run.Role
				if role == "" {
					role = run.Stage
				}
				prompt = fmt.Sprintf("Process %d from %s is still running. Wait for it to exit before resolving this task.", run.PID, role)
				if task.PendingEffect != "" {
					prompt += fmt.Sprintf(" Verify the result of %s on GitHub.", task.PendingEffect)
				}
			}
			channel := hitl.ControlAPI{Store: db}
			if err := channel.Notify(ctx, store.Attention{Kind: hitl.KindReconcileRequired, Prompt: prompt}, task); err != nil {
				return err
			}
		}
	}
	return nil
}

func CheckTask(ctx context.Context, tx *store.Tx, taskID string) error {
	runs, err := tx.LegacyActiveRuns(taskID)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if IsLive(ctx, run) {
			return fmt.Errorf("%w: prior process %d is still alive", store.ErrConflict, run.PID)
		}
		if err := tx.FinishRun(interrupted(run)); err != nil {
			return err
		}
	}
	actors, err := tx.Actors(taskID)
	if err != nil {
		return err
	}
	var stale bool
	for _, actor := range actors {
		if runner.ProcessAlive(ctx, actor.PID, actor.ProcessStartTime) {
			return fmt.Errorf("%w: prior actor process %d is still alive", store.ErrConflict, actor.PID)
		}
		stale = stale || actor.State == store.ActorRunning || actor.PID != 0
	}
	if !stale {
		return nil
	}
	task, err := tx.Task(taskID)
	if err != nil {
		return err
	}
	return restoreTaskActors(tx, task)
}

func interrupted(run store.Run) store.Run {
	run.Status = "interrupted"
	run.Summary = "Previous execution process is no longer running"
	return run
}

func IsLive(ctx context.Context, run store.Run) bool {
	if run.PID <= 0 || run.ProcessStartTime == "" {
		return false
	}
	marker, err := runner.ProcessMarker(ctx, run.PID)
	return err == nil && marker == run.ProcessStartTime
}
