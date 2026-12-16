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

// restoreActors inspects and restores actor records for every task the new
// instance has not attached and that is not already protected by a live or
// ambiguous legacy run. All actors of a task are inspected before anything
// is cleaned, so one ambiguous process preserves the whole task's records.
// ambiguous process preserves the whole task's records. A positively
// identified live actor of an executing task, or of any task with a pending
// effect (remote write still uncertain), keeps its records intact and the
// task goes to reconcile; a positively identified live orphan of a
// non-executing task without a pending effect receives the baseline cleanup.
// A task with mixed ambiguous and live actors reports the ambiguous sample.
func restoreActors(ctx context.Context, db *store.Store, skip map[string]bool, protected map[string]string) (map[string]string, error) {
	all, err := db.Actors(ctx, "")
	if err != nil {
		return nil, err
	}
	byTask := make(map[string][]store.Actor)
	order := make([]string, 0, len(all))
	for _, actor := range all {
		if _, seen := byTask[actor.TaskID]; !seen {
			order = append(order, actor.TaskID)
		}
		byTask[actor.TaskID] = append(byTask[actor.TaskID], actor)
	}
	extra := make(map[string]string)
	for _, taskID := range order {
		if skip[taskID] || protected[taskID] != "" {
			continue
		}
		task, err := db.Task(ctx, taskID)
		if err != nil {
			return nil, err
		}
		var sampleAmbiguous, sampleLive store.Actor
		ambiguous, live := false, false
		for _, actor := range byTask[taskID] {
			actorLive, actorAmbiguous := processState(ctx, actor.PID, actor.ProcessStartTime)
			ambiguous = ambiguous || actorAmbiguous
			live = live || actorLive
			if actorAmbiguous && sampleAmbiguous.ID == "" {
				sampleAmbiguous = actor
			}
			if actorLive && sampleLive.ID == "" {
				sampleLive = actor
			}
		}
		switch {
		case ambiguous:
			sample := sampleAmbiguous
			if sample.ID == "" {
				sample = sampleLive
			}
			extra[taskID] = fmt.Sprintf("Process %d for actor %s could not be verified. Inspect it manually before resolving this task.", sample.PID, sample.ID)
		case live && (store.IsActive(task.State) || task.PendingEffect != ""):
			// A positively identified live actor belongs to a still-running
			// driver of active work, or to a task with an uncertain remote
			// write: leave it and its records intact.
			sample := sampleLive
			if sample.ID == "" {
				sample = sampleAmbiguous
			}
			extra[taskID] = fmt.Sprintf("Process %d for actor %s is still running. Wait for it to exit before resolving this task.", sample.PID, sample.ID)
		case live:
			// Positively identified live orphans of a non-executing task
			// without a pending effect get the baseline cleanup.
			for _, actor := range byTask[taskID] {
				if err := killOrphan(ctx, actor); err != nil {
					return nil, err
				}
			}
		}
		if extra[taskID] != "" {
			continue
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			task, err := tx.Task(taskID)
			if err != nil {
				return err
			}
			if err := restoreTaskActors(tx, task); err != nil {
				return err
			}
			if task.State != store.Running || task.PendingEffect != "" {
				return nil
			}
			lead, err := tx.Actor(taskID, store.LeadActorID(taskID))
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if lead.State != store.ActorClosed {
				pending, err := tx.PendingActorMessages(taskID, lead.ID)
				if err != nil {
					return err
				}
				if len(pending) == 0 {
					// A synthetic message would supersede the accepted action as new input.
					accepted, err := tx.HasPendingLeadDecision(taskID)
					if err != nil {
						return err
					}
					if !accepted {
						data := json.RawMessage(`{"message":"The daemon restarted. Check the Lead checkout and retained Worker results before proceeding."}`)
						if _, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: taskID, ToActorID: lead.ID, Kind: "system_nudge", Payload: data}); err != nil {
							return err
						}
					}
				}
			}
			task.State, task.ResumeState = store.Queued, store.Running
			return tx.SaveTask(&task)
		}); err != nil {
			return nil, err
		}
	}
	return extra, nil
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
