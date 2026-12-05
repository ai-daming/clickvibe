package app

import (
	"context"
	"errors"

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
	// This is a distinct message from the rejected card and has its own UUID.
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
