package api

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type taskLeadReply struct {
	store.LeadReplyEvent
	AcceptedAt time.Time `json:"accepted_at"`
}

// Read the same public projection used by SSE. The private decision plan and
// mailbox text are deliberately absent from this read.
func (s *server) taskConversation(ctx context.Context, task store.Task, attention *store.Attention) ([]taskLeadReply, bool, error) {
	var replies []taskLeadReply
	var canContinue bool
	err := s.store.Change(ctx, func(tx *store.Tx) error {
		if task.State == store.Queued && task.ResumeState == store.Running && task.PendingEffect == "" &&
			attention != nil && (attention.Kind == "needs_input" || attention.Kind == "ready_to_merge") {
			prior, err := tx.LatestLeadReply(task.ID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			canContinue = prior.AttentionID != nil && *prior.AttentionID == attention.ID
		}
		rows, err := tx.Query(`SELECT payload_json, created_at FROM api_events
			WHERE type='task.lead_reply' AND task_id=? ORDER BY id`, task.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		seen := make(map[int64]bool)
		for rows.Next() {
			var data string
			var created int64
			var reply taskLeadReply
			if err := rows.Scan(&data, &created); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(data), &reply.LeadReplyEvent); err != nil ||
				reply.TaskID != task.ID || reply.TurnID <= 0 || reply.DecisionID <= 0 || seen[reply.DecisionID] {
				continue
			}
			seen[reply.DecisionID] = true
			reply.AcceptedAt = time.Unix(0, created).UTC()
			replies = append(replies, reply)
		}
		return rows.Err()
	})
	return replies, canContinue, err
}
