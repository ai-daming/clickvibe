package bridge

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func (s *Service) deliverLeadReply(ctx context.Context, st *nodeState, reply daemonclient.LeadReply) error {
	if reply.TaskID == "" || reply.TurnID <= 0 || reply.DecisionID <= 0 ||
		reply.Status == "" || strings.TrimSpace(reply.Text) == "" {
		return nil
	}
	binding, err := s.Store.BindingByDaemonTask(ctx, st.client.ID(), reply.TaskID)
	if isNotFound(err) || isConflict(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if binding.RootMessageID == "" || (!reply.AcceptedAt.IsZero() && reply.AcceptedAt.Before(binding.CreatedAt)) {
		return nil
	}
	route, ok := s.Config.Route(binding.Bot, binding.ChatID)
	if !ok || !strings.EqualFold(strings.TrimSpace(route.Repo), repoOfIssueKey(binding.IssueKey)) {
		return nil
	}
	owner, err := s.owner(route.Repo)
	if err != nil || owner.ID() != st.client.ID() {
		return nil
	}
	payload, err := encodePayload(store.OutboundPayload{Text: reply.Text, LeadReply: &store.LeadReplyTarget{
		IssueKey: binding.IssueKey, NodeID: binding.DaemonNodeID, TaskID: binding.TaskID,
	}})
	if err != nil {
		return err
	}
	encode := base64.RawURLEncoding.EncodeToString
	key := fmt.Sprintf("lead-reply:%s:%s:%d", encode([]byte(st.client.ID())), encode([]byte(reply.TaskID)), reply.DecisionID)
	_, err = s.Store.EnqueueOutbox(ctx, store.Outbox{
		Key: key, Bot: binding.Bot, ChatID: binding.ChatID,
		RootMessageID: binding.RootMessageID, ThreadID: binding.ThreadID, Payload: payload,
	})
	return err
}

// Recover public replies for existing bindings before the snapshot cursor
// advances. Task identity survives terminal transitions between snapshot and
// detail reads. A failed read or enqueue leaves the cursor unadvanced.
func (s *Service) recoverLeadReplies(ctx context.Context, st *nodeState, task *daemonclient.Task) error {
	if !validTask(task) || !s.ownedByThisNode(st, task) {
		return nil
	}
	binding, err := s.Store.BindingByIssue(ctx, task.IssueKey)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	route, err := s.boundRoute(binding, task)
	if err != nil || route == nil || binding.RootMessageID == "" ||
		!taskMatchesBinding(task, binding, *route, st.client.ID()) {
		return err
	}
	detail, err := st.client.Task(ctx, task.ID)
	if isMissingTask(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !taskMatchesBinding(&detail.Task, binding, *route, st.client.ID()) {
		return nil
	}
	for _, reply := range detail.LeadReplies {
		if reply.TaskID != task.ID || reply.AcceptedAt.IsZero() {
			continue
		}
		if err := s.deliverLeadReply(ctx, st, reply); err != nil {
			return err
		}
	}
	return nil
}
