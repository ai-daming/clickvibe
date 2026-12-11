package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func (a *App) deliverAttention(ctx context.Context, item store.Outbox, client *feishu.Client, p store.OutboundPayload) {
	root := p.ReplyTo
	if root == "" {
		root = item.RootMessageID
	}
	if !item.Root && root == "" {
		a.logger().Error("attention delivery requires a bound topic", "key", item.Key)
		return
	}
	// A root attention row creates the issue's topic itself: both the card
	// and its text fallback post through the chat locator, the existing
	// route guard and binding recipient scoping already applied, and the
	// acknowledged receipt is atomically bound by CompleteOutbox. Replies on
	// an already bound topic keep the existing root lookup and thread reply.
	createRoot := item.Root

	// Pre-dispatch freshness gate (issue #440), scoped to replies in already
	// bound topics: root rows keep the external reservation flow exactly — a
	// reserved root is never left unresolvable. Eligibility keys on the
	// non-dispatching attention checkpoint rather than FirstAttemptAt,
	// because BeginOutbox stamps the attempt clock ahead of HTTP: a crash
	// between BeginOutbox and the dispatch checkpoint therefore still
	// re-verifies on restart, while journaled dispatching checkpoints keep
	// their park-and-reconcile protection from the sender's restart guard.
	if !createRoot && p.AttentionCard != nil && !p.AttentionDelivery.Dispatching() {
		verdict, cause := a.staleAttentionNotice(ctx, item)
		switch verdict {
		case attentionNoticeUndecided:
			// Indeterminate check on a known bound-task reply: never post.
			// The row stays pending under the existing retry deadline; the
			// bounded redacted cause is the only surfaced detail.
			a.logger().Warn("attention notice freshness check failed; kept pending", "key", item.Key, "cause", cause)
			return
		case attentionNoticeDeferred:
			// Transient non-waiting state with the exact attention still open:
			// the row stays pending for the restored wait and is never
			// cancelled on the state alone.
			a.logger().Info("attention notice deferred while the task is not waiting; kept pending", "key", item.Key, "cause", cause)
			return
		case attentionNoticeStale:
			if err := a.Store.CancelStaleAttentionNotice(ctx, item.Key, p.AttentionDelivery, p.AttentionNotBeforeMS); err != nil {
				a.logger().Error("stale attention notice cancellation failed; kept pending", "key", item.Key,
					"cause", store.RootReactionPersistenceCause(err))
				return
			}
			a.logger().Warn("stale attention notice cancelled before dispatch", "key", item.Key, "cause", cause)
			return
		}
	}

	if p.AttentionDelivery == store.AttentionCardPending {
		sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
		claimed := false
		var sent feishu.SentMessage
		var err error
		if createRoot {
			sent, err = client.SendAttentionCard(sendCtx, item.ChatID, item.Key, feishu.AttentionCardContent(*p.AttentionCard), p.MentionOpenIDs,
				a.attentionDispatchGate(item.Key, store.AttentionCardPending, store.AttentionCardDispatching, p.AttentionNotBeforeMS, &claimed))
		} else {
			sent, err = client.ReplyAttentionCard(sendCtx, root, item.Key, feishu.AttentionCardContent(*p.AttentionCard), p.MentionOpenIDs,
				a.attentionDispatchGate(item.Key, store.AttentionCardPending, store.AttentionCardDispatching, p.AttentionNotBeforeMS, &claimed))
		}
		cancel()
		if err == nil {
			a.completeAttentionDelivery(item, sent)
			return
		}
		from := store.AttentionCardPending
		switch {
		case errors.Is(err, feishu.ErrAttentionCardInvalid):
		case claimed && errors.Is(err, feishu.ErrAttentionCardRefused):
			from = store.AttentionCardDispatching
		default:
			a.handleAttentionFailure(item, store.AttentionCardDispatching, p.AttentionNotBeforeMS, claimed, err)
			return
		}

		// Commit the new mode even if the HTTP context expired after receipt.
		// If persistence fails after dispatch, the old marker blocks a replay.
		a.logger().Warn("attention card refused; selecting text fallback", "key", item.Key, "cause", err.Error())
		err = a.persistRootReactionOutcome(func(persistCtx context.Context) error {
			return a.Store.UpdateAttentionDelivery(persistCtx, item.Key, from, store.AttentionTextPending, p.AttentionNotBeforeMS)
		})
		if err != nil {
			a.logger().Error("persist attention text fallback failed", "key", item.Key, "cause", store.RootReactionPersistenceCause(err))
			return
		}
		p.AttentionDelivery = store.AttentionTextPending
	}

	if p.AttentionDelivery != store.AttentionTextPending {
		a.logger().Error("invalid attention delivery state", "key", item.Key)
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	claimed := false
	// Issue #440: the attention text is the primary message for fresh rows
	// and the fallback for refused legacy cards alike. Both keep the
	// distinct /text-fallback UUID derivation: it is stable across retries
	// and restarts for the same row (the delivered checkpoint cannot
	// distinguish a text-first row from a card that was refused, so the
	// UUID must never depend on it), and it never collides with the card's
	// own UUID.
	fallbackKey := item.Key + "/text-fallback"
	var sent feishu.SentMessage
	var err error
	if createRoot {
		sent, err = client.SendAttentionText(sendCtx, item.ChatID, fallbackKey, p.Text, p.MentionOpenIDs,
			a.attentionDispatchGate(item.Key, store.AttentionTextPending, store.AttentionTextDispatching, p.AttentionNotBeforeMS, &claimed))
	} else {
		sent, err = client.ReplyAttentionText(sendCtx, root, fallbackKey, p.Text, p.MentionOpenIDs,
			a.attentionDispatchGate(item.Key, store.AttentionTextPending, store.AttentionTextDispatching, p.AttentionNotBeforeMS, &claimed))
	}
	if err != nil {
		a.handleAttentionFailure(item, store.AttentionTextDispatching, p.AttentionNotBeforeMS, claimed, err)
		return
	}
	a.completeAttentionDelivery(item, sent)
}

// attentionFreshness is the verdict of the pre-dispatch notice check:
// fresh delivers, stale cancels locally, deferred keeps the row pending for
// a restored wait, and undecided keeps it pending after an indeterminate
// read.
type attentionFreshness int

const (
	attentionNoticeFresh attentionFreshness = iota
	attentionNoticeStale
	attentionNoticeDeferred
	attentionNoticeUndecided
)

// attentionFreshnessReadTimeout bounds the single pure detail read the
// freshness gate may spend before the send.
const attentionFreshnessReadTimeout = 2 * time.Second

// staleAttentionNotice re-verifies a never-dispatched attention notify row
// against the task's CURRENT open attention right before its first send
// (issue #440): a notice whose attention truly resolved or was superseded
// before it could post must not become a newly visible stale actionable
// prompt after a restart or backlog.
//
// Cancellation needs positive resolution/supersession evidence, never the
// task state alone: a Lead reply temporarily puts the task into queued or
// running while the SAME open attention id stays projected (SaveLeadWait
// restores the identical wait), so a non-waiting state with the exact
// notice attention still open DEFERS the row — it stays pending and
// delivers once when the wait restores (or parks at the existing retry
// deadline if it never does; posting into an active Lead dialogue would
// only add noise). Terminal states accept no further replies, so a
// projected attention cannot make the notice actionable there and the row
// cancels. The task being gone, a binding drifted off the row's topic, a
// missing, resolved or different attention all cancel too. A read failure,
// an unknown owner or an unassigned binding are undecided, never stale —
// the row stays pending and nothing is posted after an indeterminate check
// on a known bound-task reply. Identity and route fences already persisted
// on the binding and the outbox row scope the read to the bound task.
func (a *App) staleAttentionNotice(ctx context.Context, item store.Outbox) (attentionFreshness, string) {
	_, noticeKind, noticeID, decodable := bridge.AttentionNoticeIdentity(item.Key)
	if !decodable {
		// Foreign key shapes keep their existing behavior: no identity, no
		// check, no cancellation.
		return attentionNoticeFresh, ""
	}
	route, ok := a.Config.Route(item.Bot, item.ChatID)
	if !ok {
		// Unreachable via deliver's route guard; kept defensive so the gate
		// can never turn a routing problem into a silent cancellation.
		return attentionNoticeUndecided, "notice chat has no configured route"
	}
	owner, ok := a.Bridge.Owners[strings.ToLower(strings.TrimSpace(route.Repo))]
	if !ok || owner == nil {
		return attentionNoticeUndecided, "repository owner is not configured"
	}
	binding, err := a.Store.BindingByIssue(ctx, item.IssueKey)
	if errors.Is(err, store.ErrNotFound) {
		return attentionNoticeUndecided, "binding lookup unavailable"
	}
	if err != nil {
		return attentionNoticeUndecided, store.RootReactionPersistenceCause(err)
	}
	if binding.Bot != item.Bot || binding.ChatID != item.ChatID ||
		(binding.RootMessageID != "" && item.RootMessageID != "" && binding.RootMessageID != item.RootMessageID) {
		return attentionNoticeStale, "binding no longer matches the notice topic"
	}
	if binding.TaskID == "" || binding.DaemonNodeID != owner.ID() {
		// An unassigned binding or a daemon handover in flight: never cancel
		// on ownership drift, keep the row pending instead.
		return attentionNoticeUndecided, "bound task ownership is unsettled"
	}
	readCtx, cancel := context.WithTimeout(ctx, attentionFreshnessReadTimeout)
	defer cancel()
	detail, err := owner.Task(readCtx, binding.TaskID)
	if err != nil {
		var apiErr *daemonclient.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return attentionNoticeStale, "bound task no longer exists"
		}
		return attentionNoticeUndecided, owner.ErrorSummary(err)
	}
	if !bridge.TaskMatchesBinding(&detail.Task, binding, route, owner.ID()) {
		return attentionNoticeStale, "task detail does not match the binding"
	}
	current := detail.Attention
	if current == nil || current.Status != "open" {
		return attentionNoticeStale, "the projected attention is no longer open"
	}
	if current.ID != noticeID || current.Kind != noticeKind {
		return attentionNoticeStale, "a different attention superseded the notice"
	}
	if bridge.TaskStateTerminal(detail.State) {
		return attentionNoticeStale, "the task reached a terminal state"
	}
	if !bridge.RequiresAttention(detail.State) {
		// Transient non-waiting projection with the exact attention still
		// open: never cancel on the state alone — the same wait is restored,
		// and the row must stay deliverable. Defer instead of posting so the
		// notice lands with the restored wait rather than into the interim
		// dialogue; the existing retry deadline bounds the wait.
		return attentionNoticeDeferred, "task state " + detail.State + " with the same attention still open"
	}
	return attentionNoticeFresh, ""
}

func (a *App) attentionDispatchGate(key string, from, to store.AttentionDelivery, notBeforeMS int64, claimed *bool) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := a.Store.UpdateAttentionDelivery(ctx, key, from, to, notBeforeMS); err != nil {
			return errors.New(store.RootReactionPersistenceCause(err))
		}
		*claimed = true
		return nil
	}
}

func (a *App) handleAttentionFailure(item store.Outbox, mode store.AttentionDelivery, notBeforeMS int64, claimed bool, err error) {
	if !claimed {
		a.logger().Warn("attention delivery failed before dispatch; kept pending", "key", item.Key, "delivery", mode, "cause", err.Error())
		return
	}
	var throttle *feishu.AttentionReplyThrottled
	if errors.As(err, &throttle) {
		persistErr := a.persistRootReactionOutcome(func(ctx context.Context) error {
			return a.Store.DeferAttentionDelivery(ctx, item.Key, mode, notBeforeMS, throttle.Delay)
		})
		if persistErr != nil {
			a.logger().Error("persist attention throttle failed; checkpoint retained", "key", item.Key, "delivery", mode,
				"cause", err.Error(), "persist_cause", store.RootReactionPersistenceCause(persistErr))
			return
		}
		a.logger().Warn("attention delivery deferred", "key", item.Key, "delivery", mode, "cause", err.Error())
		return
	}
	a.parkAttentionDelivery(item, mode, notBeforeMS, err.Error())
}

func (a *App) parkAttentionDelivery(item store.Outbox, mode store.AttentionDelivery, notBeforeMS int64, cause string) {
	err := a.persistRootReactionOutcome(func(ctx context.Context) error {
		return a.Store.ParkAttentionDelivery(ctx, item.Key, mode, notBeforeMS)
	})
	if err != nil {
		a.logger().Error("attention delivery parking failed", "key", item.Key, "delivery", mode,
			"cause", cause, "persist_cause", store.RootReactionPersistenceCause(err))
		return
	}
	a.logger().Warn("attention delivery parked for human verification", "key", item.Key, "delivery", mode, "cause", cause)
}

func (a *App) completeAttentionDelivery(item store.Outbox, sent feishu.SentMessage) {
	err := a.persistRootReactionOutcome(func(ctx context.Context) error {
		return a.Store.CompleteOutbox(ctx, item.Key, sent.MessageID, sent.ThreadID)
	})
	if err != nil {
		a.logger().Error("complete attention delivery failed", "key", item.Key, "cause", store.RootReactionPersistenceCause(err))
	}
}
