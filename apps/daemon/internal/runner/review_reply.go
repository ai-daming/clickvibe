package runner

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// routeLeadReplyBeforeReview checks, inside one store transaction, whether a
// pending human reply or review handoff should route Reviewing back to Running
// before a fresh review round starts. It returns true only when the routing
// committed; the caller task pointer is refreshed after the change lands.
// No state is written when there is no unread natural reply.
func (e *Engine) routeLeadReplyBeforeReview(ctx context.Context, task *store.Task) (bool, error) {
	var current store.Task
	var routed bool
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != task.State {
			return store.ErrConflict
		}
		routed, err = tx.RoutePendingLeadReply(&current)
		if err != nil {
			return err
		}
		if !routed {
			return nil
		}
		return tx.SaveTask(&current)
	})
	if err != nil {
		return false, err
	}
	if routed {
		*task = current
	}
	return routed, nil
}

// holdReviewForLead is the commitTaskTx adjust callback for #350: after the
// proposed review outcome has been applied to the task, it briefly switches
// the state to Reviewing so RoutePendingLeadReply can redirect the task to
// Running (ResumeState=Reviewing) when an unread natural lead reply exists.
// When nothing routes, the proposed State and ResumeState are restored and
// the caller commits its outcome as usual. When routed, the actual transition
// stays on the task and the caller saves it while suppressing the proposed
// attention and review outbox.
func holdReviewForLead(tx *store.Tx, current *store.Task) (bool, error) {
	// An ordinary CHANGES_REQUIRED already hands the task to Lead as Running;
	// no intercept is needed and the existing audit is retained.
	if current.State == store.Running {
		return false, nil
	}
	proposedState := current.State
	proposedResume := current.ResumeState
	current.State = store.Reviewing
	routed, err := tx.RoutePendingLeadReply(current)
	if err != nil {
		return false, err
	}
	if !routed {
		current.State = proposedState
		current.ResumeState = proposedResume
		return false, nil
	}
	return true, nil
}
