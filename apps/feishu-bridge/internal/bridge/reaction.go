package bridge

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
)

// Root-topic reaction emoji keys (Feishu im/v1 emoji_type wire values). The
// desired emoji is only recorded durably per bound issue; claiming and the
// remote Feishu write happen outside the SSE flow, so this feature never
// issues a Feishu write nor adds a remote read from the event path.
const (
	reactionInFlight = "StatusInFlight"
	reactionEyes     = "EYES"
	reactionError    = "ERROR"
	reactionDone     = "DONE"
)

// desiredRootReaction maps one daemon task state to the root-topic reaction
// it should display. ok=false (unknown states) leaves the current desired
// reaction untouched; the empty emoji (cancelled) removes the bot's own
// reaction without ever touching anyone else's.
func desiredRootReaction(state string) (emoji string, ok bool) {
	switch state {
	case stateWaitingDeps, stateQueued, stateRunning, stateReviewing, stateMerging:
		return reactionInFlight, true
	case stateNeedsInput, stateReadyMerge:
		return reactionEyes, true
	case stateReconcile:
		return reactionError, true
	case stateMerged:
		return reactionDone, true
	case stateCancelled:
		return "", true
	default:
		return "", false
	}
}

// syncRootReaction records the desired root-topic reaction for one bound
// task state observation. It runs through the shared notifyIndexedTask seam
// on every observation — live task.updated frames, bootstrap and resync
// snapshot entries, attention dispatches reusing their fresh task detail,
// external topic reservations and deferred retries — independently of the
// text/progress notification baselines: quiet routes, same-state replays and
// unchanged bound snapshot entries all refresh the desired emoji (the store
// collapses same-emoji writes to no-ops). A just-reserved external root
// (empty root message id) is staged by issue key until the root outbox item
// confirms it.
//
// The write is authoritative for the route/owner/task-checked binding: the
// callers resolve the owning route and binding and validate task identity
// and revision freshness (observeRevision; attention dispatch fetches live
// detail) before dispatching here, so a stale observation can never revert a
// newer desired reaction. Local storage failures are logged as warnings and
// never block the text/card/SSE flow — the next state observation
// re-synchronizes from the normal event/snapshot paths.
func (s *Service) syncRootReaction(ctx context.Context, task *daemonclient.Task) {
	emoji, ok := desiredRootReaction(task.State)
	if !ok {
		return
	}
	if err := s.Store.SetRootReactionDesired(ctx, task.IssueKey, emoji); err != nil {
		s.logger().Warn("root reaction desired update failed; continuing",
			"issue_key", task.IssueKey, "task_id", task.ID, "state", task.State, "err", err)
	}
}
