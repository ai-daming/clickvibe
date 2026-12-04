package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

const restartReason = "daemon restarted"

func restoreActors(ctx context.Context, db *store.Store) error {
	all, err := db.Actors(ctx, "")
	if err != nil {
		return err
	}
	tasks := make(map[string]bool)
	for _, actor := range all {
		tasks[actor.TaskID] = true
		if err := killOrphan(ctx, actor); err != nil {
			return err
		}
	}
	for id := range tasks {
		if err := db.Change(ctx, func(tx *store.Tx) error {
			task, err := tx.Task(id)
			if err != nil {
				return err
			}
			if err := restoreTaskActors(tx, task); err != nil {
				return err
			}
			if task.State != store.Running || task.PendingEffect != "" {
				return nil
			}
			lead, err := tx.Actor(id, store.LeadActorID(id))
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if lead.State != store.ActorClosed {
				pending, err := tx.PendingActorMessages(id, lead.ID)
				if err != nil {
					return err
				}
				if len(pending) == 0 {
					data := json.RawMessage(`{"message":"The daemon restarted. Check the Lead checkout and retained Worker results before proceeding."}`)
					if _, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: id, ToActorID: lead.ID, Kind: "system_nudge", Payload: data}); err != nil {
						return err
					}
				}
			}
			task.State, task.ResumeState = store.Queued, store.Running
			return tx.SaveTask(&task)
		}); err != nil {
			return err
		}
	}
	return nil
}

func killOrphan(ctx context.Context, actor store.Actor) error {
	live, err := sysproc.ProcessMatches(ctx, actor.PID, actor.ProcessStartTime)
	if err != nil {
		return fmt.Errorf("inspect previous actor %s: %w", actor.ID, err)
	}
	if !live {
		return nil
	}
	pid := actor.PID
	group, err := sysproc.ProcessGroup(pid)
	if errors.Is(err, sysproc.ErrProcessAbsent) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect previous actor %s: %w", actor.ID, err)
	}
	// Revalidate the identity immediately before signalling so a pid that
	// was reused between the first inspection and now is never killed.
	live, err = sysproc.ProcessMatches(ctx, pid, actor.ProcessStartTime)
	if err != nil {
		return fmt.Errorf("inspect previous actor %s: %w", actor.ID, err)
	}
	if !live {
		return nil
	}
	var signalErr error
	if group == pid {
		signalErr = sysproc.SignalGroup(pid, syscall.SIGKILL)
	} else {
		signalErr = sysproc.Signal(pid, syscall.SIGKILL)
	}
	if signalErr != nil && !errors.Is(signalErr, sysproc.ErrProcessAbsent) {
		return fmt.Errorf("stop previous actor %s: %w", actor.ID, signalErr)
	}
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		live, err := sysproc.ProcessMatches(wait, pid, actor.ProcessStartTime)
		if err != nil {
			return fmt.Errorf("inspect previous actor %s: %w", actor.ID, err)
		}
		if !live {
			break
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("previous actor %s did not exit: %w", actor.ID, wait.Err())
		case <-tick.C:
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if live, err := sysproc.ProcessMatches(context.WithoutCancel(ctx), pid, actor.ProcessStartTime); err != nil {
		return fmt.Errorf("inspect previous actor %s: %w", actor.ID, err)
	} else if live {
		return fmt.Errorf("previous actor %s did not exit", actor.ID)
	}
	return nil
}

func restoreTaskActors(tx *store.Tx, task store.Task) error {
	actors, err := tx.Actors(task.ID)
	if err != nil {
		return err
	}
	terminal := task.State == store.Cancelled || task.State == store.Merged
	type interruptedWorker struct {
		actor store.Actor
		turn  store.ActorTurn
	}
	var workers []interruptedWorker
	var leadID string
	for i, actor := range actors {
		if actor.State == store.ActorClosed {
			continue
		}
		if actor.Role == "lead" {
			leadID = actor.ID
		}
		actor.PID, actor.ProcessStartTime = 0, ""
		if actor.State == store.ActorRunning {
			turn, err := tx.ActiveActorTurn(task.ID, actor.ID)
			if err != nil {
				return err
			}
			actor.State = store.ActorFailed
			if actor.Role == "lead" {
				actor.State = store.ActorIdle
			}
			if terminal {
				actor.State = store.ActorClosed
			}
			turn.Status, turn.Summary, turn.LastAction = store.TurnFailed, restartReason, restartReason
			if err := tx.FinishActorTurn(&turn, actor); err != nil {
				return err
			}
			actor.LastSummary, actor.LastAction = turn.Summary, turn.LastAction
			if actor.Role == "worker" && !terminal {
				workers = append(workers, interruptedWorker{actor, turn})
			}
		} else {
			if terminal {
				actor.State = store.ActorClosed
			}
			if err := tx.SaveActor(&actor); err != nil {
				return err
			}
		}
		actors[i] = actor
	}
	if leadID == "" || len(workers) == 0 {
		return nil
	}
	snapshot := make([]map[string]any, 0, len(actors))
	for _, actor := range actors {
		if actor.Role == "worker" && actor.State != store.ActorClosed {
			snapshot = append(snapshot, map[string]any{"worker_id": actor.ID, "label": actor.Label,
				"state": actor.State, "elapsed_ms": 0, "last_action": actor.LastAction})
		}
	}
	for _, interrupted := range workers {
		actor, turn := interrupted.actor, interrupted.turn
		payload, err := json.Marshal(map[string]any{
			"worker_id": actor.ID, "label": actor.Label, "state": actor.State, "worktree_path": actor.WorktreePath,
			"changed_files": actor.ChangedFiles, "summary": turn.Summary, "log_path": turn.LogPath,
			"tokens_in": turn.TokensIn, "tokens_out": turn.TokensOut, "duration_ms": turn.DurationMS,
			"reason": restartReason, "workers": snapshot,
		})
		if err != nil {
			return err
		}
		if _, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: leadID, FromActorID: actor.ID, Kind: "worker_failed", Payload: payload,
		}); err != nil {
			return err
		}
	}
	return nil
}
