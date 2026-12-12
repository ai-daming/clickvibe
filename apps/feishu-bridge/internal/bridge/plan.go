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
// persisted under the canonical store.ActionKey over (bot, message) before
// dispatch. Only plans saved under the attempt journal protocol can be
// proven unsent by an absent attempt marker.
type actionPlan struct {
	JournalVersion  json.RawMessage      `json:"journal_version,omitempty"`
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
	// AttentionKind preserves the reply phase if recovery runs after the task changes.
	AttentionKind string `json:"attention_kind,omitempty"`
	// WaitCancel marks the wait-specific cancel of issue #455: a cancel
	// whose authority comes from the confirmed parked-wait state instead of
	// an attention CAS. Only such plans may dispatch without a positive
	// attention id/revision, and each dispatch re-verifies the live task is
	// still parked before its single POST.
	WaitCancel bool `json:"wait_cancel,omitempty"`
}

// actionJournalVersion is the encoded version of the pre-POST attempt journal.
const actionJournalVersion = "1"

// Reply kinds for actReply plans.
const (
	replyAnswer     = "answer"
	replyRework     = "rework"
	replyDiscussion = "discussion"
)

// planAction loads the saved plan for this message or builds and saves a new
// one. SaveAction is first-write-wins, so concurrent deliveries converge on
// one plan.
func (s *Service) planAction(ctx context.Context, msg Message, binding *store.Binding,
	action string, cmd daemonclient.Command, replyKind, attentionKind string, waitCancel bool) (*actionPlan, error) {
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
		JournalVersion:  json.RawMessage(actionJournalVersion),
		NodeID:          binding.DaemonNodeID,
		TaskID:          binding.TaskID,
		Kind:            action,
		Key:             key,
		Command:         cmd,
		SourceMessageID: msg.MessageID,
		ReplyKind:       replyKind,
		AttentionKind:   attentionKind,
		WaitCancel:      waitCancel,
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
