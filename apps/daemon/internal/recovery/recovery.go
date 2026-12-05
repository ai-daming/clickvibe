package recovery

import (
	"context"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// processState classifies one recorded process identity. It is a package
// variable so tests can inject ambiguous inspection results.
var processState = func(ctx context.Context, pid int, marker string) (live, ambiguous bool) {
	return inspectProcess(ctx, pid, marker)
}

// Startup reconciles tasks whose executing process belonged to an earlier
// daemon instance. Task IDs listed in the optional attached maps already
// have a live driver in the new instance: their runs, actors, mailboxes and
// attention notes are retained untouched.
//
// Classification per unattached task:
//   - a live or identity-ambiguous prior process keeps all records intact
//     and moves the task to reconcile (it is never killed here);
//   - a confirmed-dead (or never-started) running/reviewing task without a
//     pending effect is requeued with its resume state preserved;
//   - merging or any pending effect goes to reconcile with the phase and
//     the interruption cause in the prompt.
func Startup(ctx context.Context, db *store.Store, attached ...map[string]bool) error {
	skip := make(map[string]bool)
	for _, ids := range attached {
		for id := range ids {
			skip[id] = true
		}
	}
	protected, err := reconcileRuns(ctx, db, skip)
	if err != nil {
		return err
	}
	actorProtected, err := restoreActors(ctx, db, skip, protected)
	if err != nil {
		return err
	}
	for id, reason := range actorProtected {
		protected[id] = reason
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if skip[task.ID] {
			continue
		}
		if err := settleTask(ctx, db, task, protected); err != nil {
			return err
		}
	}
	return nil
}

// reconcileRuns inspects every legacy run of a task the new instance has not
// attached. A live or identity-ambiguous process keeps its run intact and
// protects the task for reconcile; a confirmed dead run is marked
// interrupted. It returns a reason per protected task ID.
func reconcileRuns(ctx context.Context, db *store.Store, skip map[string]bool) (map[string]string, error) {
	runs, err := db.LegacyRuns(ctx, "", true)
	if err != nil {
		return nil, err
	}
	protected := make(map[string]string)
	for _, run := range runs {
		if skip[run.TaskID] {
			continue
		}
		live, ambiguous := processState(ctx, run.PID, run.ProcessStartTime)
		if live || ambiguous {
			role := run.Role
			if role == "" {
				role = run.Stage
			}
			if ambiguous {
				protected[run.TaskID] = fmt.Sprintf("Process %d from %s could not be verified.", run.PID, role)
			} else {
				protected[run.TaskID] = fmt.Sprintf("Process %d from %s is still running.", run.PID, role)
			}
			continue
		}
		if err := db.FinishRun(ctx, interrupted(run)); err != nil {
			return nil, err
		}
	}
	return protected, nil
}

// inspectProcess reports whether pid is alive and, separately, whether its
// identity could not be verified. A recorded pid without a marker is
// ambiguous unless the process is definitely absent (ErrProcessAbsent):
// recovery never signals or finalizes a potentially live unverified pid.
func inspectProcess(ctx context.Context, pid int, marker string) (live, ambiguous bool) {
	if pid <= 0 {
		return false, false
	}
	if marker == "" {
		_, err := sysproc.ProcessMarker(ctx, pid)
		if errors.Is(err, sysproc.ErrProcessAbsent) {
			return false, false
		}
		return false, true
	}
	ok, err := sysproc.ProcessMatches(ctx, pid, marker)
	if err != nil {
		return false, true
	}
	return ok, false
}

// stageDisplay names a task state in human-readable words for the cold
// startup prompt, keeping the raw state token for ops correlation; unknown
// states fall back verbatim.
func stageDisplay(state string) string {
	switch state {
	case store.Running:
		return "development (running)"
	case store.Reviewing:
		return "review (reviewing)"
	case store.Merging:
		return "merge delivery (merging)"
	}
	return state
}

// settleTask finalizes recovery for one unattached task after process
// inspection.
func settleTask(ctx context.Context, db *store.Store, task store.Task, protected map[string]string) error {
	reason, isProtected := protected[task.ID]
	channel := hitl.ControlAPI{Store: db}
	prompt := fmt.Sprintf("The daemon stopped during the %s stage.", stageDisplay(task.State))
	if task.PendingEffect != "" {
		prompt += " A durable operation was still pending."
	}
	switch {
	case isProtected:
		// A live or ambiguous prior process is still attached to the task;
		// its run and actor records stay intact. Waiting tasks already carry
		// a human attention, so only active work goes to reconcile. The
		// persisted reason stays diagnostic-only with the concrete process
		// blocker first: the channel renders the permitted recovery actions
		// and the known-merged phase wording from the shared policy, always
		// after the blocker.
		if !store.IsActive(task.State) {
			return nil
		}
		return channel.Notify(ctx, store.Attention{Kind: hitl.KindReconcileRequired, Prompt: prompt + " " + reason}, task)
	case (task.State == store.Merging || task.PendingEffect != "") && store.IsActive(task.State):
		// The outcome of an interrupted remote write is uncertain and the
		// persisted reason stays diagnostic-only: no raw effect marker and
		// no literal commands. The channel projects the permitted actions
		// from the durable journal per the shared policy, including the
		// known-merged inspection-only wording.
		return channel.Notify(ctx, store.Attention{Kind: hitl.KindReconcileRequired, Prompt: prompt}, task)
	case task.State == store.Running || task.State == store.Reviewing:
		// No side effect in flight and every prior process is confirmed
		// dead (or never started): requeue with the same resume state.
		return requeueTask(ctx, db, task)
	}
	return nil
}

// requeueTask requeues a dead, side-effect-free task preserving its resume
// state. Run interruption and mailbox evidence were already applied by
// reconcileRuns and restoreActors.
func requeueTask(ctx context.Context, db *store.Store, task store.Task) error {
	return db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != task.State || current.PendingEffect != "" {
			return nil
		}
		if current.ResumeState == "" {
			current.ResumeState = current.State
		}
		current.State = store.Queued
		return tx.SaveTask(&current)
	})
}

func CheckTask(ctx context.Context, tx *store.Tx, taskID string) error {
	runs, err := tx.LegacyActiveRuns(taskID)
	if err != nil {
		return err
	}
	for _, run := range runs {
		live, ambiguous := processState(ctx, run.PID, run.ProcessStartTime)
		if ambiguous {
			return fmt.Errorf("%w: prior process %d identity is ambiguous; inspect it manually before resuming", store.ErrConflict, run.PID)
		}
		if live {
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
		live, ambiguous := processState(ctx, actor.PID, actor.ProcessStartTime)
		if ambiguous {
			return fmt.Errorf("%w: prior actor process %d identity is ambiguous; inspect it manually before resuming", store.ErrConflict, actor.PID)
		}
		if live {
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

// IsLive reports whether the run's recorded process is alive with a
// matching identity. Inspection failures conservatively report not-live
// for this read-only maintenance helper; startup and CheckTask use
// processState so ambiguity fails closed instead.
func IsLive(ctx context.Context, run store.Run) bool {
	live, _ := inspectProcess(ctx, run.PID, run.ProcessStartTime)
	return live
}

// ProcessMayBeLive reports whether the recorded process is verified live or
// its identity could not be determined (live with a missing marker, or an
// inspection failure). Resource cleanup helpers must consult this
// conservative variant: a recorded pid whose liveness is unknown is never
// treated as absent, so its worktrees and run logs are kept until the
// process is proved gone. Only verified reads may use IsLive.
func ProcessMayBeLive(ctx context.Context, pid int, marker string) bool {
	live, ambiguous := inspectProcess(ctx, pid, marker)
	return live || ambiguous
}
