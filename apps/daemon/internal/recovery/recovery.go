package recovery

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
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
//   - approved Git queue entries are requeued to reconcile through Git;
//   - legacy merging or any pending effect goes to reconcile with the phase
//     and the interruption cause in the prompt.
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

// processFactShape recognizes only the daemon's own anchored process-fact
// sentences — the run inspection wording in this file and the actor
// restoration wording in actors.go. The pid and the trailing status phrase
// are author-generated daemon vocabulary with a fixed anchored format; the
// middle label is captured only to be classified, never echoed.
var processFactShape = regexp.MustCompile(
	`(?s)\AProcess ([0-9]{1,9}) (from|for actor) (.*) (is still running|could not be verified)\.(?: Wait for it to exit before resolving this task\.| Inspect it manually before resolving this task\.)?\z`)

// knownRunLabels is the closed vocabulary of legacy role and stage labels
// the daemon itself writes into run records. Only an exact match renders in
// the outbound blocker, mapped to its fixed literal; every other stored
// label — actor IDs, unknown or identifier-shaped legacy roles, paths,
// multiline text — falls back to the generic wording with the pid and the
// actual liveness/ambiguity fact kept.
var knownRunLabels = map[string]string{
	"lead":     "lead",
	"worker":   "worker",
	"reviewer": "reviewer",
	"review":   "reviewer",
	"merge":    "merger",
	"merger":   "merger",
}

// outboundBlocker projects one local process blocker onto the fixed
// outbound vocabulary: the daemon-authored pid and status phrase, plus a
// label that is either an exact known legacy role/stage literal or the
// generic "a prior process" fallback. Actor IDs are discarded outright, and
// no captured text is ever echoed, so arbitrary historical role, stage,
// path or multiline strings cannot ride a comment to GitHub while the
// actual pid and liveness/ambiguity fact stay outbound. Text that is not
// one of the daemon's own fact sentences never renders outbound at all
// (the blocker stays local-only).
func outboundBlocker(reason string) string {
	m := processFactShape.FindStringSubmatch(strings.TrimSpace(reason))
	if m == nil {
		return ""
	}
	if m[2] == "from" {
		if known, ok := knownRunLabels[m[3]]; ok {
			return "Process " + m[1] + " from " + known + " " + m[4] + "."
		}
	}
	return "Prior process " + m[1] + " " + m[4] + "."
}

// outboundStageLabel names the paused execution stage for outbound
// rendering: fixed human vocabulary only. A state outside the known
// execution stages falls back to the generic execution label instead of
// echoing an unknown raw state token.
func outboundStageLabel(state string) string {
	switch state {
	case store.Running:
		return "development"
	case store.Reviewing:
		return "review"
	case store.Merging:
		return "merge delivery"
	}
	return "execution"
}

// startupCauseText assembles the fresh startup pause facts for the outbound
// envelope: the daemon restart, the pending durable-operation fact, and the
// allowlisted live process blocker where one exists. Every dynamic value
// passes an explicit allowlist; the local prompt keeps its richer,
// diagnostic-only wording (including the raw state token for ops
// correlation) and never renders outbound itself.
func startupCauseText(task store.Task, blocker string) string {
	text := "The daemon stopped during the " + outboundStageLabel(task.State) + " stage."
	if task.PendingEffect != "" {
		text += " A durable operation was still pending."
	}
	if blocker != "" {
		text += " " + blocker
	}
	return text
}

// settleTask finalizes recovery for one unattached task after process
// inspection.
func settleTask(ctx context.Context, db *store.Store, task store.Task, protected map[string]string) error {
	reason, isProtected := protected[task.ID]
	if !isProtected && task.State == store.Merging && task.PendingEffect == "" && task.ReviewedSHA != "" {
		lane, err := db.ManagedMergeQueueLane(ctx, task.ID, task.ReviewedSHA)
		if err != nil {
			return fmt.Errorf("find interrupted Git merge queue entry: %w", err)
		}
		if lane != "" {
			return requeueTask(ctx, db, task)
		}
	}
	// The fresh startup producer binds the sanitized outbound facts to the
	// reserved versioned ref inside the pause transaction (explicit fresh
	// provenance, judged through the audit privacy envelope); the local
	// prompt stays diagnostic-only and never renders outbound.
	channel := hitl.ControlAPI{Store: db, ProduceReconcileEvidence: hitl.ReconcileCauseEvidence(
		audit.FreshCause{Detail: startupCauseText(task, outboundBlocker(reason))})}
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
		if current.ResumeState == "" || current.State == store.Merging {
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
