package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type workerIssueKey struct{}

type workerTurnDispatch struct {
	taskID, actorID string
	ids             []int64
	commandIDs      []int64
	// firstCommandID is the earliest formal MailboxWorkerCommand id in the
	// batch, or zero when the batch only carries talk.
	firstCommandID int64
	spawnAfter     int64
	handoff        <-chan struct{}
	issued         bool
	piTurnID       int64
	piBudget       time.Duration
}

// firstWorkerCommandID returns the earliest formal worker command id in the
// batch, or zero when the batch has none.
func firstWorkerCommandID(messages []store.ActorMessage) int64 {
	for _, message := range messages {
		if message.Kind == store.MailboxWorkerCommand {
			return message.ID
		}
	}
	return 0
}

var errWorkerDispatchHandoff = errors.New("Worker dispatch paused for daemon handoff")
var errWorkerDispatchSuperseded = errors.New("newer human input superseded queued Worker work. Reassess it and use a fresh cv-worker send or spawn if needed")
var errLegacyWorkerDispatch = errors.New("prior Worker delivery could not be verified. Inspect the Worker and use a fresh cv-worker send or spawn if needed")

// firstID is the first formal worker command in the batch, or the first
// possible row after a spawn's preflight. Zero skips the ordering test but
// still checks receipt and pending human input.
func checkWorkerDispatch(tx *store.Tx, taskID string, firstID int64) (int64, error) {
	latest, pending, err := tx.WorkerInputBoundary(taskID)
	switch {
	case err != nil:
		return 0, err
	case pending:
		return latest, errUndeliveredLeadInput
	case firstID > 0 && latest >= firstID:
		return latest, errWorkerDispatchSuperseded
	default:
		return latest, nil
	}
}

func (c *TaskController) prepareWorkerDispatch(rt *controllerActor, messages []store.ActorMessage) ([]store.ActorMessage, error) {
	if len(messages) == 0 {
		return nil, nil
	}
	var eligible []store.ActorMessage
	var gate error
	var summary string
	firstID := firstWorkerCommandID(messages)
	err := c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		var latest int64
		// Read the boundary once to filter obsolete formal commands.
		// The mailbox can deliver talk even when formal work is gated.
		latest, gate = checkWorkerDispatch(tx, c.task.ID, firstID)
		if gate != nil && !errors.Is(gate, errUndeliveredLeadInput) && !errors.Is(gate, errWorkerDispatchSuperseded) {
			return gate
		}
		var stale []int64
		var legacy bool
		for _, message := range messages {
			if message.Kind == store.MailboxTalk {
				eligible = append(eligible, message)
				continue
			}
			if message.ID < latest {
				stale = append(stale, message.ID)
			} else if message.Kind != store.MailboxWorkerCommand {
				// An older daemon could leave an already-sent command pending
				// if it exited before recording the acknowledgement.
				legacy = true
				stale = append(stale, message.ID)
			} else {
				eligible = append(eligible, message)
			}
		}
		if len(stale) == 0 {
			return nil
		}
		if err := tx.DropWorkerMessages(c.task.ID, rt.actor.ID, stale); err != nil {
			return err
		}
		actor, err := tx.Actor(c.task.ID, rt.actor.ID)
		if err != nil {
			return err
		}
		summary = errWorkerDispatchSuperseded.Error()
		if legacy {
			summary = errLegacyWorkerDispatch.Error()
		}
		actor.LastSummary = summary
		return tx.SaveActor(&actor)
	})
	if err != nil {
		return nil, workerDispatchError{phase: "Worker mailbox eligibility", cause: err}
	}
	if summary != "" {
		rt.actor.LastSummary = summary
	}
	if firstWorkerCommandID(eligible) > 0 && errors.Is(gate, errWorkerDispatchSuperseded) {
		// A new explicit command can be in the same scan as the stale rows.
		gate = nil
	}
	return eligible, gate
}

func workerDispatchDeferred(err error) bool {
	return errors.Is(err, errUndeliveredLeadInput) || errors.Is(err, errWorkerDispatchSuperseded) ||
		errors.Is(err, errStageDrain) || errors.Is(err, errWorkerDispatchHandoff)
}

type workerDispatchError struct {
	phase string
	cause error
}

func (e workerDispatchError) Error() string {
	return e.phase + ": " + summarizeExecutionError(github.RedactDiagnostic(e.cause.Error()))
}

func (e workerDispatchError) Unwrap() error { return e.cause }

func (c *TaskController) sendActorPrompt(ctx context.Context, driver SessionDriver, worker *workerTurnDispatch, send func(context.Context) error) error {
	if worker == nil {
		return send(ctx)
	}
	issue := func(ctx context.Context) error { return c.issueWorkerPrompt(ctx, driver, worker) }
	if worker.piTurnID != 0 {
		onQueued := func(ctx context.Context, queuedAt time.Time) error {
			err := c.config.Store.Change(ctx, func(tx *store.Tx) error {
				return tx.RecordActorTurnQueueStart(worker.taskID, worker.actorID, worker.piTurnID, queuedAt)
			})
			if err != nil {
				return workerDispatchError{phase: "Worker Pi slot wait", cause: err}
			}
			c.deliverUpdate(ctx, actorUpdate{
				id: worker.actorID, driver: driver, piTurnID: worker.piTurnID, queueStartedAt: queuedAt,
			})
			return nil
		}
		ctx = context.WithValue(ctx, piQueuedKey{}, onQueued)
	}
	switch driver.(type) {
	case *stdioDriver, *retryDriver:
		// The protocol driver checks after its handshake and any Pi slot
		// wait, immediately before the send can expose the prompt.
		ctx = context.WithValue(ctx, workerIssueKey{}, issue)
	default:
		if err := issue(ctx); err != nil {
			return err
		}
	}
	if err := send(ctx); err != nil {
		return workerDispatchError{phase: "Worker prompt send", cause: err}
	}
	return nil
}

func issueWorkerPrompt(ctx context.Context) error {
	issue, _ := ctx.Value(workerIssueKey{}).(func(context.Context) error)
	if issue == nil {
		return nil
	}
	return issue(ctx)
}

func (c *TaskController) issueWorkerPrompt(ctx context.Context, driver SessionDriver, worker *workerTurnDispatch) error {
	var startedAt, deadline time.Time
	if worker.piTurnID != 0 {
		startedAt, _ = ctx.Value(piAdmittedAtKey{}).(time.Time)
		deadline = startedAt.Add(worker.piBudget)
	}
	err := c.config.Store.Change(ctx, func(tx *store.Tx) error {
		if !startedAt.IsZero() {
			// The driver's merged context is cancellable by both the controller
			// and Abort. Check the controller signal directly too, as its merge
			// callback may not have run yet.
			if admission, _ := ctx.Value(piAdmissionKey{}).(context.Context); admission != nil && admission.Err() != nil {
				return fmt.Errorf("%w: %w", errPiAdmission, admission.Err())
			}
		}
		select {
		case <-worker.handoff:
			return errWorkerDispatchHandoff
		default:
		}
		task, err := tx.Task(worker.taskID)
		if err != nil {
			return err
		}
		if task.State != store.Running && task.State != store.NeedsInput {
			return store.ErrConflict
		}
		node, err := tx.NodeOverride()
		if err != nil {
			return err
		}
		if node.Draining && node.DrainMode == store.DrainStage {
			return errStageDrain
		}
		if worker.firstCommandID > 0 {
			if _, err := checkWorkerDispatch(tx, worker.taskID, worker.firstCommandID); err != nil {
				return err
			}
		}
		// This commit linearizes formal commands with human input and consumes the
		// mailbox batch before crossing into the driver. Recovery cannot
		// repeat a send whose acknowledgement may have been lost.
		if err := tx.DropWorkerMessages(worker.taskID, worker.actorID, worker.ids); err != nil {
			return err
		}
		if !startedAt.IsZero() {
			return tx.RecordActorTurnExecution(worker.taskID, worker.actorID, worker.piTurnID, startedAt, deadline)
		}
		return nil
	})
	if err != nil {
		return workerDispatchError{phase: "Worker prompt issue", cause: err}
	}
	worker.issued = true
	if !startedAt.IsZero() {
		c.deliverUpdate(ctx, actorUpdate{
			id: worker.actorID, driver: driver, piTurnID: worker.piTurnID,
			executionStartedAt: startedAt, executionDeadline: deadline,
		})
	}
	return nil
}
