package api

import (
	"context"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Read the same public projection used by SSE. The private decision plan and
// mailbox text are deliberately absent from this read.
func (s *server) taskConversation(ctx context.Context, task store.Task, attention *store.Attention) ([]store.AcceptedLeadReply, bool, error) {
	var replies []store.AcceptedLeadReply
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
		var err error
		replies, err = tx.AcceptedLeadReplies(task.ID)
		return err
	})
	return replies, canContinue, err
}
