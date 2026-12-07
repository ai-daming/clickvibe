package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/scheduler"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func shimRecords(runtimeDir string) ([]shim.Meta, error) {
	root, err := filepath.Abs(filepath.Join(runtimeDir, "shims"))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect runner directories: %w", err)
	}
	var records []shim.Meta
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		meta, err := shim.ReadMeta(dir)
		if errors.Is(err, os.ErrNotExist) {
			// A directory with no published identity never started a child.
			continue
		}
		if err != nil {
			return nil, err
		}
		if meta.Dir != dir || meta.ShimID != entry.Name() || meta.TaskID == "" {
			return nil, fmt.Errorf("runner directory %s does not match its published identity", dir)
		}
		records = append(records, meta)
	}
	return records, nil
}

type taskAdoption struct {
	task       store.Task
	reviewer   *shim.Meta
	reviewerCI bool
	actors     []shim.Meta
}

func eligibleRunners(ctx context.Context, db *store.Store, task store.Task, records []shim.Meta) (taskAdoption, error) {
	plan := taskAdoption{task: task}
	// Verified pre-turn retries leave journals for diagnostics, but an earlier
	// launch with the same run ID is not a candidate for offline replay.
	records = slices.DeleteFunc(slices.Clone(records), shim.IsRetiredHandshake)
	// CI handoffs may have successors and the old run may already be
	// terminal. Only the exact continuation can select those reviewers.
	for _, meta := range records {
		if task.PendingEffect != "" || (task.State != store.Cancelled && task.State != store.NeedsInput &&
			task.State != store.Running && task.State != store.Queued) {
			break
		}
		if meta.Role != "reviewer" || meta.ProtocolVersion != shim.ProtocolVersion ||
			meta.ShimPID <= 0 || meta.ShimStartTime == "" || meta.ChildStartTime == "" {
			continue
		}
		proven, err := runner.CommittedReviewerCIHandoff(ctx, db, task.ID, meta)
		if err != nil || !proven {
			continue
		}
		count := 0
		for _, record := range records {
			if record.Role == meta.Role && record.RunID == meta.RunID {
				count++
			}
		}
		if count != 1 || plan.reviewer != nil {
			return taskAdoption{task: task, reviewerCI: true}, fmt.Errorf("ambiguous detached Reviewer CI handoff for task %s", task.ID)
		}
		available, err := runnerAvailable(ctx, meta)
		if err != nil {
			return taskAdoption{task: task, reviewerCI: true}, err
		}
		if available {
			if err := authenticateReviewerRunner(ctx, meta); err != nil {
				return taskAdoption{task: task, reviewerCI: true}, err
			}
		}
		selected := meta
		plan.reviewer, plan.reviewerCI = &selected, true
	}
	if plan.reviewerCI {
		return plan, nil
	}
	if task.PendingEffect != "" || task.State == store.Reconcile || task.State == store.Merged || task.State == store.Cancelled {
		return plan, nil
	}
	if slices.ContainsFunc(records, func(meta shim.Meta) bool { return meta.Role == "reviewer" }) {
		runs, err := db.LegacyRuns(ctx, task.ID, true)
		if err != nil {
			return plan, err
		}
		for _, run := range runs {
			if run.Role != "reviewer" {
				continue
			}
			for _, meta := range records {
				if meta.Role != "reviewer" || meta.RunID != strconv.FormatInt(run.ID, 10) {
					continue
				}
				if run.PID != 0 && (run.PID != meta.ChildPID || run.ProcessStartTime != meta.ChildStartTime) {
					return plan, fmt.Errorf("Reviewer run %d and its Shim disagree about the child identity", run.ID)
				}
				available, err := runnerAvailable(ctx, meta)
				if err != nil {
					return plan, err
				}
				if !available {
					continue
				}
				if plan.reviewer != nil {
					return plan, fmt.Errorf("more than one Shim matches the active Reviewer run %d", run.ID)
				}
				selected := meta
				plan.reviewer = &selected
			}
		}
		if plan.reviewer != nil {
			return plan, nil
		}
	}
	if task.State != store.Running && task.State != store.NeedsInput && task.State != store.Queued {
		return plan, nil
	}
	actors, err := db.Actors(ctx, task.ID)
	if err != nil {
		return plan, err
	}
	for _, actor := range actors {
		if actor.State == store.ActorClosed {
			continue
		}
		var selected *shim.Meta
		for _, meta := range records {
			if meta.ActorID != actor.ID || meta.Role != actor.Role {
				continue
			}
			if actor.PID != 0 && actor.PID != meta.ChildPID {
				continue
			}
			if actor.ProcessStartTime != "" && actor.ProcessStartTime != meta.ChildStartTime {
				continue
			}
			if actor.PID == 0 {
				turn, err := db.ActiveActorTurn(ctx, task.ID, actor.ID)
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				if err != nil {
					return plan, err
				}
				if !hasTurnAnchor(meta, turn.ID) && meta.RunID != strconv.FormatInt(turn.ID, 10) {
					continue
				}
			}
			available, err := runnerAvailable(ctx, meta)
			if err != nil {
				return plan, err
			}
			if !available {
				continue
			}
			if selected != nil {
				return plan, fmt.Errorf("more than one Shim matches actor %s", actor.ID)
			}
			match := meta
			selected = &match
		}
		if selected != nil {
			plan.actors = append(plan.actors, *selected)
		}
	}
	return plan, nil
}

func hasTurnAnchor(meta shim.Meta, turnID int64) bool {
	id := strconv.FormatInt(turnID, 10)
	for _, anchor := range meta.TurnAnchors {
		if anchor.ID == id {
			return true
		}
	}
	return false
}

func runnerAvailable(ctx context.Context, meta shim.Meta) (bool, error) {
	if meta.ProtocolVersion != shim.ProtocolVersion {
		return false, fmt.Errorf("runner uses unsupported Shim protocol version %d", meta.ProtocolVersion)
	}
	if meta.ChildPID <= 0 || meta.StartedAt.IsZero() {
		return false, errors.New("previous Shim launch did not publish a complete child identity")
	}
	if exit, err := shim.ReadExit(meta.Dir); err == nil {
		if exit.FinishedAt.IsZero() {
			return false, errors.New("previous Shim has an incomplete exit record")
		}
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	shimLive, err := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime)
	if err != nil || shimLive {
		return shimLive, err
	}
	if meta.ChildStartTime == "" {
		return false, errors.New("previous child identity is unavailable and no exit record was published")
	}
	childLive, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime)
	if err != nil {
		return false, err
	}
	if childLive {
		return false, errors.New("previous child is still running and its Shim is unavailable")
	}
	return false, nil
}

// Authenticate before attaching the execution. Opening a new Shim lease
// after adoption would invalidate the adopted driver's lease.
func authenticateReviewerRunner(ctx context.Context, meta shim.Meta) error {
	shimLive, err := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime)
	if err != nil {
		return err
	}
	if !shimLive {
		childLive, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime)
		if err != nil {
			return err
		}
		if childLive {
			return fmt.Errorf("previous child of shim %s is still running and its Shim is unavailable", meta.ShimID)
		}
		return nil
	}
	client, err := shim.Attach(ctx, meta)
	if err != nil {
		return fmt.Errorf("authenticate live Shim %s: %w", meta.ShimID, err)
	}
	return client.Close()
}

type unattachedRunners map[string][]shim.Meta

// Unattached liveness accounts for unknown executions. It cannot prove
// that a committed Reviewer handoff finished cleaning up its resources.
func unattachedRunnerMayBeLive(ctx context.Context, meta *shim.Meta) bool {
	if exit, err := shim.ReadExit(meta.Dir); err == nil && !exit.FinishedAt.IsZero() &&
		!recovery.ProcessMayBeLive(ctx, meta.ChildPID, meta.ChildStartTime) {
		return false
	}
	if meta.ChildPID <= 0 {
		latest, err := shim.ReadMeta(meta.Dir)
		if errors.Is(err, os.ErrNotExist) {
			return false
		}
		if err != nil || latest.ShimID != meta.ShimID || latest.TaskID != meta.TaskID {
			return true
		}
		*meta = latest
	}
	return recovery.ProcessMayBeLive(ctx, meta.ChildPID, meta.ChildStartTime) ||
		recovery.ProcessMayBeLive(ctx, meta.ShimPID, meta.ShimStartTime)
}

func (runners unattachedRunners) refresh(ctx context.Context, db *store.Store) {
	count := 0
	for taskID, records := range runners {
		active := records[:0]
		for _, meta := range records {
			if unattachedRunnerMayBeLive(ctx, &meta) {
				active = append(active, meta)
			}
		}
		if len(active) == 0 {
			delete(runners, taskID)
		} else {
			runners[taskID] = active
			count += len(active)
		}
	}
	db.SetUnattachedRunnerCounts(count, len(runners))
}

func adoptRunners(ctx, runCtx context.Context, rt *service.Runtime, engine *runner.Engine, root string) ([]scheduler.Adopted, unattachedRunners, error) {
	db := rt.Repos.Store
	records, err := shimRecords(root)
	if err != nil {
		return nil, nil, err
	}
	unattached := make(unattachedRunners)
	for _, meta := range records {
		unattached[meta.TaskID] = append(unattached[meta.TaskID], meta)
	}
	var plans []taskAdoption
	skip := make(map[string]bool)
	for taskID, metas := range unattached {
		task, err := db.Task(ctx, taskID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		plan, err := eligibleRunners(ctx, db, task, metas)
		if err != nil {
			if plan.reviewerCI {
				cause := github.SummarizeDiagnostic(err.Error())
				db.HoldTask(taskID, cause)
				log.Printf("select detached Reviewer CI handoff for %s: %s. Inspect the runner records before restarting the daemon.",
					task.IssueKey, cause)
			} else if err := markAttachFailure(ctx, db, task, err); err != nil {
				return nil, nil, err
			}
			skip[taskID] = true
			continue
		}
		if plan.reviewer != nil || len(plan.actors) != 0 {
			skip[taskID] = true
			if plan.reviewerCI {
				// Only the verified Reviewer record can leave the global guard.
				siblings := slices.DeleteFunc(metas, func(meta shim.Meta) bool {
					return meta.ShimID == plan.reviewer.ShimID
				})
				unattached[taskID] = siblings
				if slices.ContainsFunc(siblings, func(sibling shim.Meta) bool {
					return unattachedRunnerMayBeLive(ctx, &sibling)
				}) {
					const cause = "another runner for the same task may still be live"
					db.HoldTask(taskID, cause)
					log.Printf("select detached Reviewer CI handoff for %s: %s. Inspect the runner records before restarting the daemon.", task.IssueKey, cause)
					continue
				}
				db.HoldTask(taskID, "committed detached Reviewer CI handoff cleanup pending startup settlement")
			}
			plans = append(plans, plan)
		}
	}
	if err := recovery.Startup(ctx, db, skip); err != nil {
		return nil, nil, err
	}
	type pending struct {
		execution scheduler.Adopted
		ready     <-chan error
		plan      taskAdoption
	}
	pendingPlans := make([]pending, 0, len(plans))
	for _, plan := range plans {
		ready, done := make(chan error, 1), make(chan error, 1)
		pendingPlans = append(pendingPlans, pending{
			execution: scheduler.Adopted{Task: plan.task, Done: done}, ready: ready, plan: plan,
		})
		go func() {
			defer close(done)
			var once sync.Once
			signalReady := func(err error) { once.Do(func() { ready <- err }) }
			runErr := rt.TrackExecution(func() error {
				if plan.reviewer != nil {
					return engine.ResumeReviewer(runCtx, plan.task, *plan.reviewer, signalReady)
				}
				return engine.ResumeActors(runCtx, plan.task, plan.actors, signalReady)
			})
			signalReady(runErr)
			done <- runErr
		}()
	}
	executions := make([]scheduler.Adopted, 0, len(plans))
	for _, plan := range pendingPlans {
		if !plan.plan.reviewerCI {
			executions = append(executions, plan.execution)
		}
	}
	for _, plan := range pendingPlans {
		select {
		case err := <-plan.ready:
			taskID := plan.execution.Task.ID
			if err == nil {
				if plan.plan.reviewerCI {
					current, err := db.Task(ctx, taskID)
					if err != nil {
						return executions, unattached, err
					}
					// Cleanup has finished. Only an executing successor
					// needs ownership registered with the dispatcher.
					if store.IsActive(current.State) {
						executions = append(executions, plan.execution)
					}
					continue
				}
				unattached[taskID] = slices.DeleteFunc(unattached[taskID], func(meta shim.Meta) bool {
					if plan.plan.reviewer != nil && meta.ShimID == plan.plan.reviewer.ShimID {
						return true
					}
					return slices.ContainsFunc(plan.plan.actors, func(actor shim.Meta) bool {
						return meta.ShimID == actor.ShimID
					})
				})
				continue
			}
			if plan.plan.reviewerCI {
				if errors.Is(err, runner.ErrUnverifiedReviewerAttachment) {
					unattached[taskID] = append(unattached[taskID], *plan.plan.reviewer)
				}
				cause := github.SummarizeDiagnostic(err.Error())
				db.HoldTask(taskID, cause)
				log.Printf("clean up detached Reviewer CI handoff for %s: %s. To recover, restart the daemon after the local cleanup blocker is cleared.",
					plan.execution.Task.IssueKey, cause)
				continue
			}
			if err := markAttachFailure(ctx, db, plan.execution.Task, err); err != nil {
				return executions, unattached, err
			}
		case <-ctx.Done():
			return executions, unattached, ctx.Err()
		}
	}
	unattached.refresh(ctx, db)
	if len(unattached) != 0 {
		log.Printf("scheduler claims paused: %d task(s) still have an unattached runner; inspect runner state or use explicit hard shutdown", len(unattached))
	}
	return executions, unattached, nil
}

func markAttachFailure(ctx context.Context, db *store.Store, task store.Task, cause error) error {
	current, err := db.Task(ctx, task.ID)
	if err != nil {
		return err
	}
	if current.State == store.Reconcile || current.State == store.Merged || current.State == store.Cancelled {
		return nil
	}
	if current.ResumeState == "" && current.State == store.Queued {
		return fmt.Errorf("task %s has no safe runner resume phase: %w", task.IssueKey, cause)
	}
	phase := current.State
	if current.ResumeState != "" && !store.IsActive(phase) {
		phase = current.ResumeState
	}
	if phase == store.NeedsInput {
		phase = store.Running
	}
	prompt := runner.HandoffFailure(phase, cause)
	return db.Change(ctx, func(tx *store.Tx) error {
		task, err := tx.Task(current.ID)
		if err != nil {
			return err
		}
		if task.State != current.State {
			return store.ErrConflict
		}
		task.State, task.ResumeState, task.ReconcileReason = store.Reconcile, phase, prompt
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		// The fresh pause evidence crosses SQLite atomically with the
		// attention: the privacy envelope loads inside this transaction from
		// the in-transaction task and reply history, and the bounded Safe
		// cause is bound to the reserved versioned immutable ref tied to the
		// attention revision. A privacy read failure fails closed without
		// aborting the transition; the stored prompt itself stays untrusted
		// metadata that both HITL modes never render as prose.
		refs := map[string]string{store.AttentionCauseRef: audit.BindPauseCause(ctx, tx, task, cause)}
		return tx.NewReconcileAttention(task, prompt, refs)
	})
}

// stopRunners is used only by the explicit hard-stop command. An unavailable
// control socket can still be cleaned up after checking the OS identity.
func stopRunners(ctx context.Context, root string) error {
	records, err := shimRecords(root)
	if err != nil {
		return err
	}
	var failures error
	for _, meta := range records {
		if err := stopRunner(ctx, meta); err != nil {
			failures = errors.Join(failures, fmt.Errorf("runner %s: %w", meta.ShimID, err))
		}
	}
	return failures
}

func stopRunner(ctx context.Context, meta shim.Meta) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := shim.ReadExit(meta.Dir); err == nil {
		return ackStoppedRunner(ctx, meta)
	}
	if meta.ChildPID <= 0 || strings.TrimSpace(meta.ChildStartTime) == "" {
		return errors.New("cannot verify child identity for hard stop")
	}
	live, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime)
	if err != nil {
		return err
	}
	if !live {
		return ackStoppedRunner(ctx, meta)
	}
	group, err := sysproc.ProcessGroup(meta.ChildPID)
	if errors.Is(err, sysproc.ErrProcessAbsent) {
		return nil
	}
	if err != nil {
		return err
	}
	if group != meta.ChildPID {
		return errors.New("recorded child is not the process group leader")
	}
	live, err = sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime)
	if err != nil || !live {
		return err
	}
	if err := sysproc.SignalGroup(group, syscall.SIGKILL); err != nil && !errors.Is(err, sysproc.ErrProcessAbsent) {
		return err
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		live, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime)
		if err != nil {
			return err
		}
		if !live {
			return ackStoppedRunner(ctx, meta)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func ackStoppedRunner(ctx context.Context, meta shim.Meta) error {
	live, err := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime)
	if err != nil || !live {
		return err
	}
	client, err := shim.Attach(ctx, meta)
	if err != nil {
		if live, checkErr := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime); !live && checkErr == nil {
			return nil
		}
		return err
	}
	defer client.Close()
	status, err := client.Status(ctx)
	if err != nil {
		return err
	}
	if !status.Exited {
		if _, err := client.Subscribe(ctx, status.LastSeq+1, func(shim.Frame) error { return nil }); err != nil {
			return err
		}
	}
	return client.AckExit(ctx)
}

func cleanupTerminalShims(ctx context.Context, root string, task store.Task) error {
	if task.State != store.Merged && task.State != store.Cancelled {
		return nil
	}
	records, err := shimRecords(root)
	if err != nil {
		return err
	}
	for _, meta := range records {
		if meta.TaskID != task.ID {
			continue
		}
		_, exitErr := shim.ReadExit(meta.Dir)
		if exitErr == nil {
			ackCtx, cancel := context.WithTimeout(ctx, time.Second)
			err := ackStoppedRunner(ackCtx, meta)
			cancel()
			if err != nil {
				return err
			}
		} else if available, err := runnerAvailable(ctx, meta); err != nil || available {
			return errors.Join(errors.New("runner is not ready for terminal cleanup"), err)
		}
		live, err := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime)
		if err != nil {
			return err
		}
		if live {
			return errors.New("terminal Shim is still closing")
		}
		if err := os.RemoveAll(meta.Dir); err != nil {
			return fmt.Errorf("remove terminal runner journal: %w", err)
		}
	}
	return nil
}
