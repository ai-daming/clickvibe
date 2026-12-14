package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// pollInbound is the single-context wrapper for direct callers/tests.
func (a *App) pollInbound(ctx context.Context) error { return a.pollInboundCtx(ctx, ctx) }

func (a *App) pollInboundCtx(drain, op context.Context) error {
	rows, err := a.readInbox(drain, inboxBatchLimit)
	if err != nil {
		return err
	}
	topics := make(inboxTopics)
	for _, row := range rows {
		topics.add(row)
	}
	blocked := make(map[string]bool)
	for _, row := range rows {
		if drain.Err() != nil {
			break
		}
		topic := topics.find(row.keys[0])
		if !blocked[topic] && !a.processInboxItem(op, row, false).acked {
			blocked[topic] = true
		}
	}
	return nil
}

// processInboxItem owns handling and the durable ack for one admission.
// Once handling succeeds, an ack retry can skip dispatch in this process.
func (a *App) processInboxItem(ctx context.Context, row inboxItem, handled bool) inboxResult {
	result := inboxResult{id: row.id, handled: handled}
	if !handled {
		if row.decodeErr != nil {
			a.logger().Error("undecodable inbound payload dropped", "bot", row.id.bot)
		} else if _, err := a.handleInbound(ctx, row.id.bot, row.msg, row.reserved); err != nil {
			a.logger().Error("inbound handling failed; kept pending", "bot", row.id.bot)
			return result
		}
		result.handled = true
	}

	// Both handled messages and unmatched chatter are complete.
	if err := a.Store.CompleteInbound(ctx, row.id.bot, row.id.event); err != nil && !errors.Is(err, store.ErrNotFound) {
		a.logger().Error("complete inbound failed", "bot", row.id.bot)
		return result
	}
	result.acked = true
	return result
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
func (a *App) handleInbound(ctx context.Context, bot string, msg feishu.Message, requireBinding bool) (bool, error) {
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
	if binding != nil && !requireBinding && a.RemoteIntake {
		handled, err := a.continueRemoteSpecInbound(ctx, bot, msg, binding, root, thread)
		if err != nil || handled {
			return handled, err
		}
	}
	if binding != nil || requireBinding {
		// Unsupported, MentionsOthers, HasAttachments and CreatedAt are
		// the exact root-integration DTO fields; ParentID carries the
		// Feishu quote target for the superseded-notice reply fence
		// (issue #440).
		consumed, err := a.Bridge.HandleMessage(ctx, bridge.Message{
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
			ParentID:       msg.ParentID,
		})
		if requireBinding && !consumed && err == nil {
			// Leave the row pending if its binding changed after admission.
			// Intake can run when a fresh scan admits it in a general slot.
			return false, fmt.Errorf("reserved inbox command binding: %w", store.ErrNotFound)
		}
		return consumed, err
	}

	route, ok := a.Config.Route(bot, msg.ChatID)
	if !ok {
		// The admission callback filters unconfigured chats already; a
		// config change mid-flight simply ignores the message.
		return true, nil
	}

	if a.RemoteIntake {
		return true, a.submitRemoteIntake(ctx, route, msg, root, thread)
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
