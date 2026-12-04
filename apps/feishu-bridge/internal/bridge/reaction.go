package bridge

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Root-topic reaction emoji keys (Feishu im/v1 emoji_type wire values from
// the official emoji catalog; the wait states use OneSecond to communicate
// waiting). The desired emoji is only recorded durably per bound issue;
// claiming and the remote Feishu write happen outside the SSE flow, so this
// feature never issues a Feishu write nor adds a remote read from the event
// path.
const (
	reactionInFlight = "StatusInFlight"
	reactionWait     = "OneSecond"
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
		return reactionWait, true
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
// task state observation. The reaction is a projection of normal ordered
// task observations: it runs from processTask (live task.updated frames,
// bootstrap and resync snapshot entries, deferred retries) and
// processExternalTask (external topic reservations) after their eligibility,
// ownership and revision checks pass, before notifications. Attention-only
// dispatches never advance this projection — their live detail can be ahead
// of the stream cursor, and letting them write would let an older queued
// task.updated frame overwrite a fresher observation. The write happens
// independently of the text/progress notification baselines: quiet routes,
// same-state replays and unchanged bound snapshot entries all refresh the
// desired emoji (the store collapses same-emoji writes to no-ops). A
// just-reserved external root (empty root message id) is staged by issue key
// until the root outbox item confirms it.
//
// The callers already validated task identity and revision freshness before
// dispatching here, so the desired emoji only ever moves forward with the
// ordered task.updated stream. Local storage failures are logged as warnings
// with single-line bounded diagnostics and never block the text/card/SSE
// flow — the next state observation re-synchronizes from the normal
// event/snapshot paths.
func (s *Service) syncRootReaction(ctx context.Context, task *daemonclient.Task) {
	emoji, ok := desiredRootReaction(task.State)
	if !ok {
		return
	}
	if err := s.Store.SetRootReactionDesired(ctx, task.IssueKey, emoji); err != nil {
		// Local persistence failures are rendered through the shared store
		// classifier: typed SQLite/store categories only, never the raw
		// error text — driver and trigger diagnostics can embed row details,
		// paths or arbitrary injected content. The SSE flow continues; the
		// next state observation re-synchronizes from the normal paths.
		s.logger().Warn("root reaction desired update failed; continuing",
			"issue_key", task.IssueKey, "task_id", task.ID, "state", task.State,
			"cause", store.RootReactionPersistenceCause(err))
	}
}
