package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// runInboxCtx stops polling as soon as the drain (admission) context is
// cancelled; already-started items finish on the operation context with
// their durable SQL ack.
func (a *App) runInboxCtx(drain, op context.Context) error {
	ticker := time.NewTicker(inboxPollInterval)
	defer ticker.Stop()
	for {
		// Stop before the first poll after cancellation.
		if drain.Err() != nil {
			return nil
		}
		if err := a.pollInboundCtx(drain, op); err != nil {
			return err
		}
		select {
		case <-drain.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// pollInbound is the single-context wrapper for direct callers/tests.
func (a *App) pollInbound(ctx context.Context) error { return a.pollInboundCtx(ctx, ctx) }

func (a *App) pollInboundCtx(drain, op context.Context) error {
	items, err := a.Store.PendingInbound(drain, inboxBatchLimit)
	if err != nil {
		if drain.Err() != nil {
			return nil
		}
		return fmt.Errorf("pending inbound: %w", err)
	}
	// Errors keep the failed item pending. Later items of the same topic
	// are skipped in this batch to preserve per-topic order, while
	// unrelated topics keep progressing. A topic is identified by its root
	// key and thread key SEPARATELY: Feishu fills RootID and ThreadID at
	// different times, so a concatenated key would not be stable for one
	// topic. When handling or acking fails, BOTH scoped nonempty keys are
	// blocked, so the next message sharing either alias waits.
	blocked := make(map[string]bool, len(items))
	for _, item := range items {
		// Drain gate between items: admitted items already delivered to
		// handling keep their operation context (and durable ack), but the
		// next not-yet-started item stays pending for the next process.
		if drain.Err() != nil {
			return nil
		}
		var msg feishu.Message
		if err := json.Unmarshal(item.Payload, &msg); err != nil {
			// A payload we can no longer decode can never succeed; park it
			// as complete so it cannot wedge the queue, and log loudly.
			a.logger().Error("undecodable inbound payload dropped", "bot", item.Bot)
			_ = a.Store.CompleteInbound(op, item.Bot, item.EventID)
			continue
		}
		rootKey, threadKey := inboxTopicKeys(item.Bot, msg)
		if (rootKey != "" && blocked[rootKey]) || (threadKey != "" && blocked[threadKey]) {
			continue
		}
		consumed, err := a.handleInbound(op, item.Bot, msg)
		if err != nil {
			if rootKey != "" {
				blocked[rootKey] = true
			}
			if threadKey != "" {
				blocked[threadKey] = true
			}
			a.logger().Error("inbound handling failed; kept pending", "bot", item.Bot)
			continue
		}
		if !consumed {
			// Nothing matched any rule (chat is configured but the message
			// is plain group chatter without @Bot): complete it silently.
			consumed = true
		}
		err = a.Store.CompleteInbound(op, item.Bot, item.EventID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			// Ack failure: block the topic aliases just like a handling
			// failure, so replies sharing this topic keep their order.
			if rootKey != "" {
				blocked[rootKey] = true
			}
			if threadKey != "" {
				blocked[threadKey] = true
			}
			a.logger().Error("complete inbound failed", "bot", item.Bot)
		}
	}
	return nil
}

// inboxTopicKeys returns the scoped per-topic ordering keys: a root key and
// a thread key. Either alias being present identifies the same topic, so a
// match on EITHER key means "same topic". For the original event without
// root/thread, the root key is the message id itself, so unthreaded intake
// chats stay ordered. Empty aliases yield empty keys, which never match.
func inboxTopicKeys(bot string, msg feishu.Message) (rootKey, threadKey string) {
	scope := bot + "\x00" + msg.ChatID + "\x00"
	root, thread := msg.RootID, msg.ThreadID
	if root == "" && thread == "" {
		root = msg.MessageID
	}
	if root != "" {
		rootKey = scope + "R\x00" + root
	}
	if thread != "" {
		threadKey = scope + "T\x00" + thread
	}
	return rootKey, threadKey
}

// handleInbound applies the routing priority: binding > active intake >
// explicit @Bot + allow_intake. It returns whether the message was consumed.
func (a *App) handleInbound(ctx context.Context, bot string, msg feishu.Message) (bool, error) {
	root, thread := msg.RootID, msg.ThreadID
	if root == "" && thread == "" {
		// Threaded-lookup fallback for unthreaded messages: the message id
		// is the stable root of its own intake conversation.
		root = msg.MessageID
	}

	binding, err := a.Store.BindingByThread(ctx, bot, msg.ChatID, root, thread)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, fmt.Errorf("binding lookup: %w", err)
	}
	if binding != nil {
		return a.Bridge.HandleMessage(ctx, bridge.Message{
			Bot:            bot,
			ChatID:         msg.ChatID,
			RootID:         root,
			ThreadID:       thread,
			MessageID:      msg.MessageID,
			SenderOpenID:   msg.SenderOpenID,
			Text:           msg.Text,
			Unsupported:    msg.Unsupported,
			MentionsOthers: msg.MentionsOthers,
			HasAttachments: len(msg.Resources) > 0,
			CreatedAt:      msg.CreatedAt,
		})
	}

	route, ok := a.Config.Route(bot, msg.ChatID)
	if !ok {
		// The admission callback filters unconfigured chats already; a
		// config change mid-flight simply ignores the message.
		return true, nil
	}

	// Active intake threads receive messages without @Bot.
	intake, err := a.Store.IntakeByThread(ctx, bot, msg.ChatID, root, thread)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		// New topics require an explicit @Bot and an intake-enabled route.
		if !msg.MentionedBot || !route.AllowIntake {
			return true, nil
		}
	default:
		return false, fmt.Errorf("intake lookup: %w", err)
	}
	if (intake == nil || intake.State == store.IntakeCollecting) && msg.SenderType != "app" && msg.SenderOpenID != "" {
		if err := a.Store.EnqueueMessageReceipt(ctx, bot, msg.ChatID, msg.MessageID); err != nil {
			return false, fmt.Errorf("intake receipt: %w", err)
		}
	}

	if err := a.Intake.Submit(ctx, route, msg); err != nil {
		return false, fmt.Errorf("intake submit: %w", err)
	}
	return true, nil
}
