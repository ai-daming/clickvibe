package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// reply/steer/action kinds used inside durable action plans.
const (
	actReply           = "reply"
	actSteer           = "steer"
	actApproveMerge    = "approve_merge"
	actResume          = reconcile.Resume
	actResolveUnmerged = reconcile.ResolveUnmerged
	actCancel          = reconcile.Cancel
)

// handleBoundMessage dispatches one message inside a bound topic thread.
// It never mutates a task without a durable action plan and never writes to
// Feishu directly (everything goes through the outbox).
//
// Order of guards (design §7):
//  1. route / message-format checks;
//  2. route.Repo must match the binding issue-key repo (case-insensitive);
//  3. unassigned bindings get the 等待领单 hint BEFORE any owner dereference;
//  4. an immutable saved action plan is replayed verbatim BEFORE the current
//     Task read, so a redelivered message never re-derives its mutation from
//     changed task state;
//  5. the current task detail is validated against the binding (exact task
//     id, case-insensitive issue key and repo, bound DaemonNodeID) before any
//     write is attempted.
func (s *Service) handleBoundMessage(ctx context.Context, binding *store.Binding, msg Message) error {
	route, ok := s.Config.Route(binding.Bot, binding.ChatID)
	if !ok {
		// Configuration drift: the binding references a chat that is no
		// longer routed. Consume silently; the SSE side keeps notifying via
		// whichever route remains configured.
		s.logger().Warn("bound thread has no matching route; ignoring message",
			"bot", binding.Bot, "chat_id", binding.ChatID, "issue_key", binding.IssueKey)
		return nil
	}
	if msg.SenderOpenID != "" {
		if err := s.Store.EnqueueMessageReceipt(ctx, binding.Bot, binding.ChatID, msg.MessageID); err != nil {
			return fmt.Errorf("bound message receipt: %w", err)
		}
	}

	if msg.Unsupported || strings.TrimSpace(msg.Text) == "" {
		return s.enqueueHint(ctx, binding, msg, "暂不支持该消息格式，请用文字描述你的想法或问题。", "unsupported")
	}

	// The route's repo must be the repo named by the issue key; routing is
	// case-insensitive, so compare canonical lower-case keys.
	if issueRepo := repoOfIssueKey(binding.IssueKey); issueRepo == "" || issueRepo != strings.ToLower(strings.TrimSpace(route.Repo)) {
		s.logger().Warn("route repo does not match binding issue key; ignoring message",
			"route_repo", route.Repo, "issue_key", binding.IssueKey)
		return s.enqueueHint(ctx, binding, msg,
			"话题所属仓库与当前配置不一致，已忽略该消息，请联系管理员核对。", "repo-mismatch")
	}

	// Promoted binding whose task has not been picked up yet: acknowledge
	// gently, never mutate anything. Handled BEFORE the owner dereference.
	if binding.TaskID == "" {
		return s.enqueueHint(ctx, binding, msg,
			"任务正在等待领单，开始处理或有进展时会在本话题同步，请稍候。", "pending")
	}

	client, err := s.owner(route.Repo)
	if err != nil {
		s.logger().Error("cannot route bound message", "err", err, "issue_key", binding.IssueKey)
		return nil
	}
	// The bound daemon node must be the node this client talks to.
	if client.ID() != binding.DaemonNodeID {
		s.logger().Warn("owner client node does not match bound daemon node; ignoring message",
			"client_node", client.ID(), "bound_node", binding.DaemonNodeID, "issue_key", binding.IssueKey)
		return s.enqueueHint(ctx, binding, msg,
			"话题与任务状态暂时不一致，请稍后再试或联系管理员核对。", "node-mismatch")
	}

	// Immutable replay: a saved action plan for this exact message is resent
	// with the exact saved endpoint, body and idempotency key BEFORE the
	// current Task read, so changed task state can never switch an old reply
	// into a new steer/approval.
	replayed, err := s.replaySavedPlan(ctx, binding, msg, client)
	if err != nil || replayed {
		return err
	}

	detail, err := client.Task(ctx, binding.TaskID)
	if err != nil {
		var apiErr *daemonclient.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			// Permanent: the task is gone (deleted/never existed). Consume
			// with a clear hint instead of retrying forever.
			s.logger().Warn("bound task no longer exists", "task_id", binding.TaskID, "issue_key", binding.IssueKey)
			return s.enqueueHint(ctx, binding, msg,
				"该话题绑定的任务不存在或已被删除，无法继续处理新指令；如有需要请重新发起需求。", "task-missing")
		}
		return err // transient HTTP errors propagate for retry
	}
	// Validate the returned task against the binding and route before acting.
	if detail.ID != binding.TaskID ||
		!sameIssueKey(detail.IssueKey, binding.IssueKey) ||
		!strings.EqualFold(strings.TrimSpace(detail.Repo), strings.TrimSpace(route.Repo)) {
		s.logger().Warn("task detail does not match thread binding",
			"task_id", binding.TaskID, "issue_key", binding.IssueKey, "detail_issue", detail.IssueKey)
		return s.enqueueHint(ctx, binding, msg,
			"话题与任务状态暂时不一致，请稍后再试或联系管理员核对。", "mismatch")
	}

	switch detail.State {
	case stateRunning, stateReviewing:
		return s.handleRunningReply(ctx, binding, msg, client, detail)
	case stateNeedsInput:
		return s.handleNeedsInputReply(ctx, binding, msg, client, detail)
	case stateReadyMerge:
		return s.handleReadyToMergeReply(ctx, binding, route, msg, client, detail)
	case stateReconcile:
		return s.handleReconcileReply(ctx, binding, route, msg, client, detail)
	case stateQueued, stateWaitingDeps:
		return s.handleQueuedReply(ctx, binding, route, msg, client)
	default:
		return s.enqueueHint(ctx, binding, msg,
			"任务当前状态（"+stateLabel(detail.State)+"）不接受新的指令，请等待下一步进展通知。", "state")
	}
}

// handleRunningReply steers running/reviewing tasks with any non-cancel
// text; /cancel is never treated as steering.
func (s *Service) handleRunningReply(ctx context.Context, binding *store.Binding,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if isCancelCommand(msg.Text) {
		return s.enqueueHint(ctx, binding, msg,
			"任务正在执行中，暂不能取消；如需调整方向，请直接发送修改意见。", "cancel-running")
	}
	cmd := daemonclient.Command{Text: msg.Text}
	_, err := s.dispatchAction(ctx, binding, msg, client, actSteer, cmd)
	return err
}

// handleNeedsInputReply forwards any member's answer to the open question.
// /cancel is only honored for queued/waiting_deps (requester/approver) and
// reconcile (approver), so it is never applied here. A needs_input state
// without the expected matching open attention gets a stale prompt: no
// fallback steering.
func (s *Service) handleNeedsInputReply(ctx context.Context, binding *store.Binding,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if isCancelCommand(msg.Text) {
		return s.enqueueHint(ctx, binding, msg,
			"当前状态不接受取消：/cancel 仅支持排队中的任务；如需修改方向，请直接回复问题内容。", "cancel-needsinput")
	}
	if !validAttention(detail.Attention, detail.ID, kindNeedsInput) {
		s.logger().Info("needs_input answer without matching open attention; consuming with stale prompt",
			"issue_key", binding.IssueKey)
		return s.enqueueStaleAttentionHint(ctx, binding, msg)
	}
	_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actReply)
	return err
}

// handleReadyToMergeReply implements the anti-false-approval matrix:
//
//   - approval words alongside @mentions of others or attachments are
//     rework feedback (never an authoritative approval or slash command);
//   - exact standalone approval words from a merge_approver approve, but only
//     when the message carries a nonzero CreatedAt not older than the open
//     attention's CreatedAt (trusted-source freshness); older/missing
//     timestamps consume with a prompt and never approve;
//   - approval words from non-approvers get a reminder without any write;
//   - everything else is change feedback that replies (the Daemon queues the
//     task back for rework) acknowledged as 已安排返工.
func (s *Service) handleReadyToMergeReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	approval := isApprovalWord(msg.Text)
	if !approval || hasGuardDisqualifier(msg) {
		// Any other text (including mixed requests like “合并之前把按钮改蓝”,
		// bot+others mentions that merely look like approvals, and messages
		// carrying attachments) is rework feedback via /reply, never an
		// approval.
		if !validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
			s.logger().Info("ready_to_merge feedback without matching open attention; consuming with stale prompt",
				"issue_key", binding.IssueKey)
			return s.enqueueStaleAttentionHint(ctx, binding, msg)
		}
		applied, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actReply)
		if err != nil {
			return err
		}
		if applied {
			// The Daemon has queued the task back for rework; acknowledge
			// only in those terms.
			return s.enqueueHint(ctx, binding, msg, "已安排返工，任务将重新排队处理你的修改意见。", "rework")
		}
		return nil
	}
	if !isApprover(route, msg.SenderOpenID) {
		return s.enqueueHint(ctx, binding, msg, "已收到，最终合并需由项目管理员确认。", "not-approver")
	}
	// Entry-point guard: a valid short approver message must never
	// dereference a nil or non-open attention. Without the exact expected
	// open attention, consume with a prompt and never approve.
	if !validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
		s.logger().Info("approval word without matching open attention; consuming with stale prompt",
			"issue_key", binding.IssueKey)
		return s.enqueueStaleAttentionHint(ctx, binding, msg)
	}
	attention := detail.Attention
	// Trusted-source freshness: the approving message must carry a nonzero
	// CreatedAt at or after the current attention's CreatedAt, otherwise it
	// may be a redelivered/stale copy of an older message. Consume with a
	// prompt, never approve.
	if msg.CreatedAt.IsZero() || attention.CreatedAt.IsZero() || msg.CreatedAt.Before(attention.CreatedAt) {
		s.logger().Info("approval word with stale or missing timestamp; prompting instead of approving",
			"issue_key", binding.IssueKey, "msg_at", msg.CreatedAt, "attention_at", attention.CreatedAt)
		return s.enqueueHint(ctx, binding, msg,
			"这条确认可能不是针对当前合并请求的（时间戳较旧或缺失）。为防止误合并，本次未执行审批；请重新发送确认。", "stale-approval")
	}
	_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actApproveMerge)
	return err
}

// handleReconcileReply restricts reconcile commands to approvers. Slash
// commands cease to be authoritative when the message mentions others or
// carries attachments.
func (s *Service) handleReconcileReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	command := ""
	confirmed := false
	effect := reconcile.Parse(detail.PendingEffect)
	if !hasGuardDisqualifier(msg) {
		// Keep Feishu's case-insensitive /retry-merge spelling and send
		// the exact command the daemon validates against the journal.
		// Only outer whitespace is tolerated: punctuation, quotation
		// marks, inline code spans and sentences are never this command.
		if effect.Allows(reconcile.ResolveUnmerged) &&
			strings.EqualFold(strings.TrimSpace(msg.Text), reconcile.RetryMergeCommand) {
			msg.Text = reconcile.ResolveCommand
		}
		if action, conf, ok := effect.Interpret(msg.Text); ok {
			command, confirmed = action, conf
		}
	}
	if command == "" {
		return s.enqueueHint(ctx, binding, msg,
			"任务正在人工核对中。"+reconcileReplyInstructions(detail.PendingEffect), "reconcile-hint")
	}
	if !isApprover(route, msg.SenderOpenID) {
		return s.enqueueHint(ctx, binding, msg,
			"核对操作仅限项目管理员。"+reconcileReplyInstructions(detail.PendingEffect), "not-approver")
	}
	if !validAttention(detail.Attention, detail.ID, kindReconcile) {
		return s.enqueueStaleAttentionHint(ctx, binding, msg)
	}
	// Bind explicit recovery — and plain /resume on the journaled delivery
	// writes (push / create_pr / update_pr_body) — to the attention that was
	// open when the operator sent the command. Read-only merge resume, the
	// known-merged inspection phases and /cancel stay ungated.
	if confirmed || (command == reconcile.Resume && effect.Allows(reconcile.ResumeConfirm)) {
		attention := detail.Attention
		if msg.CreatedAt.IsZero() || attention.CreatedAt.IsZero() || msg.CreatedAt.Before(attention.CreatedAt) {
			s.logger().Info("recovery authorization with stale or missing timestamp; prompting instead of authorizing",
				"issue_key", binding.IssueKey, "msg_at", msg.CreatedAt, "attention_at", attention.CreatedAt)
			return s.enqueueHint(ctx, binding, msg,
				"这条恢复授权可能不是针对当前核对请求的（时间戳较旧或缺失）。为防止误授权，本次未执行；请重新发送命令。", "stale-confirm")
		}
	}
	_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, command)
	return err
}

// handleQueuedReply supports /cancel from the requester or approvers while
// the task is queued/waiting_deps; the Daemon explicitly rejects attention
// id / revision for these states, so the command is sent bare. A /cancel
// that mentions others or carries attachments is not authoritative.
func (s *Service) handleQueuedReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client) error {
	if !isCancelCommand(msg.Text) || hasGuardDisqualifier(msg) {
		return s.enqueueHint(ctx, binding, msg,
			"任务尚未开始执行，如需撤回可回复 /cancel。", "queued-hint")
	}
	if !s.canCancel(binding, route, msg) {
		return s.cancelDenied(ctx, binding, msg)
	}
	_, err := s.dispatchAction(ctx, binding, msg, client, actCancel, daemonclient.Command{})
	return err
}

func (s *Service) canCancel(binding *store.Binding, route config.Route, msg Message) bool {
	return isApprover(route, msg.SenderOpenID) ||
		(binding.RequesterOpenID != "" && msg.SenderOpenID == binding.RequesterOpenID)
}

func (s *Service) cancelDenied(ctx context.Context, binding *store.Binding, msg Message) error {
	return s.enqueueHint(ctx, binding, msg,
		"只有需求提出人或项目管理员可以取消该任务。", "cancel-denied")
}

// mergeVerificationHint names the known-merged verification phase for the
// Feishu surfaces; the shared policy decides which actions it permits.
const mergeVerificationHint = "PR 已合并，正在核对合并提交。"

// hasGuardDisqualifier reports whether the message context disqualifies
// approval words and authoritative slash commands: @mentioning others in
// addition to the bot, or carrying attachments, means the text is contextual
// discussion, never a guarded action.
func hasGuardDisqualifier(msg Message) bool {
	return msg.MentionsOthers || msg.HasAttachments
}

// validAttention reports whether detail carries the exact expected open
// attention: same task, same kind, open status, positive id and revision.
func validAttention(a *daemonclient.Attention, taskID, kind string) bool {
	return a != nil && a.ID > 0 && a.Revision > 0 && a.TaskID == taskID && a.Kind == kind && a.Status == "open"
}

// repoOfIssueKey returns the lower-case owner/repo part of an issue key.
func repoOfIssueKey(issueKey string) string {
	repo, _, _ := strings.Cut(strings.TrimSpace(issueKey), "#")
	return strings.ToLower(strings.TrimSpace(repo))
}

// sameIssueKey compares two issue keys case-insensitively.
func sameIssueKey(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// replaySavedPlan loads the immutable saved action for this message and, if
// present, validates it against the current binding (node, task, source
// scope, canonical key) and replays it verbatim. It never re-derives the
// mutation from the current task state: a saved reply is never switched to a
// steer or approval. Returns (true, nil) when the message is consumed by the
// replay path (including validated-but-dropped plans, which are consumed
// with a warning to keep the plan immutable).
func (s *Service) replaySavedPlan(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client) (bool, error) {
	key := store.ActionKey(msg.Bot, msg.MessageID)
	raw, err := s.Store.LoadAction(ctx, key)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var plan actionPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return false, fmt.Errorf("bridge: decode saved action plan %s: %w", key, err)
	}
	if plan.Key != key || plan.NodeID != binding.DaemonNodeID || plan.TaskID != binding.TaskID ||
		plan.SourceMessageID != msg.MessageID {
		s.logger().Warn("saved action plan does not match current binding/source scope; dropping",
			"key", key, "plan_task", plan.TaskID, "binding_task", binding.TaskID, "issue_key", binding.IssueKey)
		return true, nil
	}
	_, err = s.runPlan(ctx, binding, msg, client, &plan)
	return true, err
}

// dispatchAttentionAction sends an action bound to the task's open attention
// using the attention's own revision (the Daemon compares the attention
// revision, not the task revision). Returns whether the Daemon accepted the
// mutation.
func (s *Service) dispatchAttentionAction(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, detail daemonclient.TaskDetail, action string) (bool, error) {
	attention := detail.Attention
	if attention == nil {
		return false, fmt.Errorf("bridge: action %s requires an open attention (task %s)", action, detail.ID)
	}
	cmd := daemonclient.Command{
		Text:        msg.Text,
		AttentionID: attention.ID,
		Revision:    attention.Revision,
	}
	if action == actCancel {
		cmd.Text = ""
	}
	return s.dispatchAction(ctx, binding, msg, client, action, cmd)
}

// dispatchAction persists a durable action plan first and then executes it.
// On duplicate inbound retries the exact saved plan is resent with the same
// idempotency key, never recomputed from changed task state. Returns whether
// the Daemon accepted the mutation (false on acknowledged 409 races).
func (s *Service) dispatchAction(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, action string, cmd daemonclient.Command) (bool, error) {
	plan, err := s.planAction(ctx, msg, binding, action, cmd)
	if err != nil {
		return false, err
	}
	return s.runPlan(ctx, binding, msg, client, plan)
}

// runPlan validates the plan against the current binding and performs one
// mutation. 409 conflicts (concurrent CAS) are acknowledged with stale-state
// guidance and never rebased; transient errors propagate for retry. Returns
// whether the Daemon accepted the mutation.
func (s *Service) runPlan(ctx context.Context, binding *store.Binding, msg Message, client *daemonclient.Client, plan *actionPlan) (bool, error) {
	if plan.NodeID != binding.DaemonNodeID || plan.TaskID != binding.TaskID || plan.NodeID != client.ID() {
		s.logger().Warn("saved action plan does not match current binding; dropping",
			"plan_task", plan.TaskID, "binding_task", binding.TaskID, "issue_key", binding.IssueKey)
		return false, nil
	}
	var err error
	switch plan.Kind {
	case actReply:
		err = client.Reply(ctx, plan.TaskID, plan.Key, plan.Command)
	case actSteer:
		err = client.Steer(ctx, plan.TaskID, plan.Key, plan.Command)
	default:
		err = client.Action(ctx, plan.TaskID, plan.Kind, plan.Key, plan.Command)
	}
	if err == nil {
		if plan.Kind == actResume || plan.Kind == actResolveUnmerged {
			return true, s.enqueueHint(ctx, binding, msg, "已接受恢复指令，任务将核对当前状态后处理。", "resume-accepted")
		}
		return true, nil
	}
	var apiErr *daemonclient.Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
		s.logger().Info("action lost a concurrent CAS race; acknowledging without rebase",
			"task_id", plan.TaskID, "key", plan.Key)
		return false, s.enqueueStaleHint(ctx, binding, plan.SourceMessageID)
	}
	return false, err
}

// enqueueStaleAttentionHint tells the group that the prompt they answered has
// already been resolved or superseded; the message is consumed and nothing
// is forwarded to the Daemon.
func (s *Service) enqueueStaleAttentionHint(ctx context.Context, binding *store.Binding, msg Message) error {
	return s.enqueueHint(ctx, binding, msg,
		"这个提问已被其他人处理或已过期，请查看最新进展后再回复。", "stale-attention")
}

// enqueueHint queues a plain thread reply in the outbox.
func (s *Service) enqueueHint(ctx context.Context, binding *store.Binding, msg Message, text, tag string) error {
	return s.enqueueOutbound(ctx, binding, store.OutboundPayload{Text: text, MentionOpenIDs: mentionList(msg.SenderOpenID)},
		outboxKey("hint", binding.IssueKey, tag, msg.MessageID))
}

// enqueueStaleHint tells the group that their instruction lost a race.
func (s *Service) enqueueStaleHint(ctx context.Context, binding *store.Binding, messageID string) error {
	return s.enqueueOutbound(ctx, binding, store.OutboundPayload{Text: "这条指令没能生效：任务状态刚被其他人或系统更新，请查看最新进展后再试。"},
		outboxKey("hint", binding.IssueKey, "stale", messageID))
}

// enqueueOutbound routes a hint to the bound topic's root message.
func (s *Service) enqueueOutbound(ctx context.Context, binding *store.Binding,
	payload store.OutboundPayload, key string) error {
	encoded, err := encodePayload(payload)
	if err != nil {
		return err
	}
	item := store.Outbox{
		Key:           key,
		Bot:           binding.Bot,
		ChatID:        binding.ChatID,
		ThreadID:      binding.ThreadID,
		RootMessageID: binding.RootMessageID,
		IssueKey:      binding.IssueKey,
		Payload:       encoded,
	}
	queued, err := s.Store.EnqueueOutbox(ctx, item)
	if err != nil {
		return err
	}
	if !queued {
		s.logger().Debug("outbox key already queued", "key", key)
	}
	return nil
}

// isApprover reports whether the sender may approve merges or run
// reconcile/cancel privileged actions.
func isApprover(route config.Route, senderOpenID string) bool {
	if senderOpenID == "" {
		return false
	}
	for _, id := range route.MergeApprovers {
		if id != "" && id == senderOpenID {
			return true
		}
	}
	return false
}

func isNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }
