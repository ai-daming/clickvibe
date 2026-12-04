package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// actionPlan is the durable, exact record of one Daemon mutation. It is
// persisted under the canonical store.ActionKey over (bot, message) BEFORE the call so
// that a crashed or redelivered message replays the identical endpoint and
// body with the identical Idempotency-Key — a needs_input answer must never
// turn into a steer after a crash.
type actionPlan struct {
	NodeID          string               `json:"node"`
	TaskID          string               `json:"task"`
	Kind            string               `json:"kind"`
	Key             string               `json:"key"`
	Command         daemonclient.Command `json:"command"`
	SourceMessageID string               `json:"source_message_id,omitempty"`
	// ReplyKind labels actReply plans ("answer" for a needs_input decision,
	// "rework" for a ready_to_merge send-back) so acknowledgements label a
	// re-queued task as continued work vs rework deterministically, including
	// on replay. Empty for every other kind.
	ReplyKind string `json:"reply_kind,omitempty"`
}

// reply kinds for actReply plans (see actionPlan.ReplyKind).
const (
	replyAnswer = "answer"
	replyRework = "rework"
)

// planAction loads the saved plan for this message or builds and saves a new
// one. SaveAction is first-write-wins, so concurrent deliveries converge on
// one plan.
func (s *Service) planAction(ctx context.Context, msg Message, binding *store.Binding,
	action string, cmd daemonclient.Command, replyKind string) (*actionPlan, error) {
	key := store.ActionKey(msg.Bot, msg.MessageID)
	raw, err := s.Store.LoadAction(ctx, key)
	if err == nil {
		var saved actionPlan
		if err := json.Unmarshal(raw, &saved); err != nil {
			return nil, fmt.Errorf("bridge: decode saved action plan %s: %w", key, err)
		}
		return &saved, nil
	}
	if !isNotFound(err) {
		return nil, err
	}
	plan := &actionPlan{
		NodeID:          binding.DaemonNodeID,
		TaskID:          binding.TaskID,
		Kind:            action,
		Key:             key,
		Command:         cmd,
		SourceMessageID: msg.MessageID,
		ReplyKind:       replyKind,
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return nil, fmt.Errorf("bridge: encode action plan: %w", err)
	}
	if err := s.Store.SaveAction(ctx, key, encoded); err != nil {
		return nil, err
	}
	return plan, nil
}

// encodePayload serializes an outbox payload.
func encodePayload(payload store.OutboundPayload) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("bridge: encode outbound payload: %w", err)
	}
	return encoded, nil
}

// outboxKey assembles a semantic, per-issue outbox idempotency key.
func outboxKey(parts ...string) string {
	return strings.Join(parts, ":")
}
