package app

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// listenBot subscribes one bot's WebSocket stream. ctx is the app's
// admission context: cancelling it stops the SDK run (which itself waits
// for shutdown) so no new events are accepted after drain. The receive
// callback is deliberately minimal: reject self/app/unconfigured traffic,
// normalize, durably admit, return. No Feishu send, no agent, no daemon
// call happens here, so callback latency stays tiny even under reconnect
// storms.
func (a *App) listenBot(ctx context.Context, name string) error {
	client := a.Bots[name]
	if client == nil {
		return fmt.Errorf("feishu client for bot %q is missing", name)
	}
	bot, ok := a.Config.Bots[name]
	if !ok {
		return fmt.Errorf("bot %q is not configured", name)
	}
	return client.Listen(ctx, a.onMessage(name, bot))
}

// onMessage builds the admission callback for one bot.
func (a *App) onMessage(name string, bot config.Bot) func(context.Context, feishu.Message) error {
	return func(ctx context.Context, msg feishu.Message) error {
		// Drain gate: the SDK dispatch context derives from the admission
		// context. Once drained, an in-flight configured event must NOT be
		// admitted (and therefore never success-acked); the returned error
		// surfaces to the SDK as an unhandled event. Whether Feishu actually
		// redelivers it after restart is outside this process's control and
		// is not guaranteed here.
		if err := ctx.Err(); err != nil {
			return err
		}
		// Strict anti-self-loop: never process the bot's own messages or
		// any app-sent message.
		if msg.SenderType == "app" || msg.SenderOpenID == bot.OpenID {
			return nil
		}
		if msg.EventID == "" || msg.MessageID == "" || msg.ChatID == "" {
			return nil
		}
		// Only configured bots in configured chats are ever admitted
		// (exact bot+chat match; Feishu IDs are opaque, casing counts).
		if _, ok := a.Config.Route(name, msg.ChatID); !ok {
			return nil
		}
		payload, err := json.Marshal(msg)
		if err != nil {
			return fmt.Errorf("normalize message: %w", err)
		}
		// Durable dedup + payload admission; the inbox loop owns routing.
		admitted, err := a.Store.AdmitInbound(ctx, store.Inbound{
			Bot:       name,
			EventID:   msg.EventID,
			MessageID: msg.MessageID,
			Payload:   payload,
		})
		if err != nil {
			return err
		}
		if !admitted {
			a.logger().Debug("duplicate event ignored", "bot", name)
			return nil
		}
		// Issue #417: durable topic-timeline evidence for the incoming
		// message. It lives outside inbound_events (whose payload is erased
		// at completion) so it survives inbox completion and retries. The
		// normalized Feishu CreateTime rides along as the comparable
		// authoritative creation fact (issue #417 review); a row without
		// it keeps the local admission instant only. A recording failure
		// never fails admission — the message still processes; the
		// timeline just misses this one observation.
		if msg.RootID != "" || msg.ThreadID != "" {
			if err := a.Store.RecordTopicMessage(ctx, store.TopicMessage{
				Bot: name, ChatID: msg.ChatID,
				RootID: msg.RootID, ThreadID: msg.ThreadID,
				MessageID: msg.MessageID, Source: "inbound", CreatedAt: time.Now(),
				RemoteCreatedAt: msg.CreatedAt,
			}); err != nil && ctx.Err() == nil {
				a.logger().Warn("topic timeline admission failed", "bot", name,
					"cause", store.RootReactionPersistenceCause(err))
			}
		}
		return nil
	}
}
