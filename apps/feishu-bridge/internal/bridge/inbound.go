package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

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
	// actRetryNow advances one externally waiting task's next attempt to
	// now (issue #455). The daemon treats it like every other task action:
	// any authenticated caller, no recovery authorization, durable
	// idempotency — so every group member's plain text may submit it once.
	actRetryNow = "retry_now"
	// actContinue starts the next round of a merged partial delivery
	// (issue #478). Same authorization class as every other task action:
	// any authenticated caller, durable idempotency; the daemon refuses
	// every other state with the typed continue_unavailable conflict.
	actContinue = "continue"
)

// handleBoundMessage dispatches one message inside a bound topic thread.
// It never mutates a task without a durable action plan and never writes to
// Feishu directly (everything goes through the outbox).
//
// Order of guards (design §7):
//  1. route / message-format checks;
//  2. route.Repo must match the binding issue-key repo (case-insensitive);
//  3. unassigned bindings get the 等待领单 hint BEFORE any owner dereference;
//  4. a saved action is recovered BEFORE the current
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

	// Recover a saved action before reading the current task.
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
	if !taskMatchesBinding(&detail.Task, binding, route, client.ID()) {
		s.logger().Warn("task detail does not match thread binding",
			"task_id", binding.TaskID, "issue_key", binding.IssueKey, "detail_issue", detail.IssueKey)
		return s.enqueueHint(ctx, binding, msg,
			"话题与任务状态暂时不一致，请稍后再试或联系管理员核对。", "mismatch")
	}

	if fields := strings.Fields(msg.Text); len(fields) > 0 && strings.EqualFold(fields[0], approvalPathsCommand) {
		return s.replyApprovalPaths(ctx, binding, msg, client, detail, fields[1:])
	}

	switch detail.State {
	case stateRunning, stateReviewing:
		return s.handleRunningReply(ctx, binding, route, msg, client, detail)
	case stateNeedsInput:
		return s.handleNeedsInputReply(ctx, binding, route, msg, client, detail)
	case stateReadyMerge:
		return s.handleReadyToMergeReply(ctx, binding, route, msg, client, detail)
	case stateReconcile:
		return s.handleReconcileReply(ctx, binding, route, msg, client, detail)
	case stateQueued, stateWaitingDeps:
		if detail.State == stateQueued && detail.ExternalWait != nil {
			// Confirmed external wait (issue #455): progress state with its
			// own reply contract, distinct from the ordinary queued phase.
			return s.handleExternalWaitReply(ctx, binding, route, msg, client, detail)
		}
		if detail.State == stateQueued && detail.LeadConversation && detail.PendingEffect == "" &&
			(validStateAttention(detail.Attention, detail.ID, stateNeedsInput) || validAttention(detail.Attention, detail.ID, kindReadyToMerge)) {
			if _, _, command := slashAttempt(msg.Text); !command && !strings.HasPrefix(strings.TrimSpace(msg.Text), "/") {
				if stale, err := s.staleAttentionReply(ctx, binding, msg, &detail); err != nil {
					return err
				} else if stale {
					return s.fenceStaleAttentionReply(ctx, binding, route, msg, &detail)
				}
				_, err := s.dispatchAction(ctx, binding, msg, client, actReply, daemonclient.Command{
					Text: msg.Text, AttentionID: detail.Attention.ID, Revision: detail.Attention.Revision,
				}, replyDiscussion, detail.Attention.Kind)
				return err
			}
		}
		return s.handleQueuedReply(ctx, binding, route, msg, detail)
	default:
		if detail.State == stateMerged && detail.PartialDelivery != nil {
			// Issue #478: the exact /continue literal starts the next round
			// through the shared durable action plumbing (one idempotent
			// POST per message, replay collapses onto the recorded
			// outcome). Guard disqualifiers keep a contextual mention or
			// attachment from mutating; every other text — including
			// malformed /continue forms — gets the terminal-state hint.
			if isContinueCommand(msg.Text) && !hasGuardDisqualifier(msg) {
				_, err := s.dispatchAction(ctx, binding, msg, client, actContinue, daemonclient.Command{}, "", "")
				return err
			}
			return s.enqueueHint(ctx, binding, msg, mergedPartialStateHint, "state")
		}
		return s.enqueueHint(ctx, binding, msg,
			"任务当前状态（"+s.recoveryDiagnostic(stateLabel(detail.State), 40)+"）不接受新的指令，请等待下一步进展通知。", "state")
	}
}

// mergedPartialStateHint is the terminal-state hint of a merged task
// carrying a partial-delivery record (issue #478): the round is over, the
// source Issue still tracks the remaining work, and the exact /continue
// command is the one action that can start the next round. It never claims
// the requirement is finished.
const mergedPartialStateHint = "任务当前状态（已合并，部分交付）不接受其他指令：本轮已结束，剩余验收事项仍由来源 Issue 跟踪；如需开始下一轮，请回复 /continue。"

// handleRunningReply routes discussion and explicit steering to the active task.
func (s *Service) handleRunningReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if isCancelCommand(msg.Text) {
		return s.enqueueRecovery(ctx, binding, route, msg, &detail,
			"任务正在执行中，暂不能取消。", "cancel-running")
	}
	if payload, ok := slashPayload(msg.Text, "/steer"); ok {
		_, err := s.dispatchAction(ctx, binding, msg, client, actSteer, daemonclient.Command{Text: payload}, "", "")
		return err
	}
	if cmd, _, attempt := slashAttempt(msg.Text); attempt {
		// Misplaced or malformed slash attempts receive deterministic guidance.
		if cmd == "/cancel" {
			return s.enqueueRecovery(ctx, binding, route, msg, &detail,
				"任务正在执行中，暂不能取消。", "cancel-running")
		}
		return s.enqueueRecovery(ctx, binding, route, msg, &detail, slashRejection, "slash-invalid")
	}
	_, err := s.dispatchAction(ctx, binding, msg, client, actReply, daemonclient.Command{Text: msg.Text}, replyDiscussion, "")
	return err
}

// handleNeedsInputReply routes both ordinary text and explicit replies to
// the current open attention. A leading slash requires an explicit reply command.
func (s *Service) handleNeedsInputReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if isCancelCommand(msg.Text) {
		return s.enqueueRecovery(ctx, binding, route, msg, &detail,
			"当前阶段不接受取消。", "cancel-needsinput")
	}
	if !validStateAttention(detail.Attention, detail.ID, detail.State) {
		s.logger().Info("needs_input answer without matching open attention; consuming with stale prompt",
			"issue_key", binding.IssueKey)
		return s.enqueueStaleAttentionHint(ctx, binding, route, msg, &detail)
	}
	payload := msg.Text
	if p, ok := slashPayload(msg.Text, "/reply"); ok {
		payload = p
	} else if cmd, _, attempt := slashAttempt(msg.Text); attempt || strings.HasPrefix(strings.TrimSpace(msg.Text), "/") {
		if cmd == "/cancel" {
			return s.enqueueRecovery(ctx, binding, route, msg, &detail,
				"当前阶段不接受取消。", "cancel-needsinput")
		}
		return s.enqueueRecovery(ctx, binding, route, msg, &detail, slashRejection, "slash-invalid")
	}
	// A quoted stale notice never answers the newer attention — ordinary
	// answers and explicit /reply alike; an unquoted reply must additionally
	// be provably fresh to act on the current attention (issue #440). The
	// Daemon-side attention CAS stays the binding authority for what passes
	// this fence.
	stale, err := s.staleAttentionReply(ctx, binding, msg, &detail)
	if err != nil {
		return err
	}
	if stale {
		return s.fenceStaleAttentionReply(ctx, binding, route, msg, &detail)
	}
	_, err = s.dispatchAttentionAction(ctx, binding, msg, client, detail, actReply, payload)
	return err
}

// handleReadyToMergeReply preserves explicit approvals and sends other valid
// discussion to the Lead against the current approval attention.
func (s *Service) handleReadyToMergeReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if isApprovalWord(msg.Text) {
		if hasGuardDisqualifier(msg) && !strings.HasPrefix(strings.TrimSpace(msg.Text), "/") {
			return s.enqueueRecovery(ctx, binding, route, msg, &detail,
				"任务正在等待合并确认，进展会在本话题同步。", "phase-guidance")
		}
		if !hasGuardDisqualifier(msg) {
			return s.approveReadyToMerge(ctx, binding, route, msg, client, detail)
		}
	}
	if payload, ok := slashPayload(msg.Text, "/reply"); ok {
		if !validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
			s.logger().Info("ready_to_merge rework command without matching open attention; consuming with stale prompt",
				"issue_key", binding.IssueKey)
			return s.enqueueStaleAttentionHint(ctx, binding, route, msg, &detail)
		}
		if stale, err := s.staleAttentionReply(ctx, binding, msg, &detail); err != nil {
			return err
		} else if stale {
			return s.fenceStaleAttentionReply(ctx, binding, route, msg, &detail)
		}
		_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actReply, payload)
		return err
	}
	if _, _, attempt := slashAttempt(msg.Text); attempt {
		// Including "/approve some text" and disqualified approval words:
		// deterministic guidance pointing at the exact confirmation form.
		return s.enqueueRecovery(ctx, binding, route, msg, &detail, slashRejection, "slash-invalid")
	}
	if !validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
		s.logger().Info("ready_to_merge feedback without matching open attention; consuming with stale prompt",
			"issue_key", binding.IssueKey)
		return s.enqueueStaleAttentionHint(ctx, binding, route, msg, &detail)
	}
	if stale, err := s.staleAttentionReply(ctx, binding, msg, &detail); err != nil {
		return err
	} else if stale {
		return s.fenceStaleAttentionReply(ctx, binding, route, msg, &detail)
	}
	_, err := s.dispatchAction(ctx, binding, msg, client, actReply, daemonclient.Command{
		Text: msg.Text, AttentionID: detail.Attention.ID, Revision: detail.Attention.Revision,
	}, replyDiscussion, "")
	return err
}

// approveReadyToMerge is the deterministic approval path for exact
// standalone approval words. Every guard below must pass before the
// approve_merge write; each failure consumes with an honest prompt.
func (s *Service) approveReadyToMerge(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if !isApprover(route, msg.SenderOpenID) {
		return s.enqueueHint(ctx, binding, msg, "已收到，最终合并需由项目管理员确认。", "not-approver")
	}
	// Entry-point guard: a valid short approver message must never
	// dereference a nil or non-open attention. Without the exact expected
	// open attention, consume with a prompt and never approve.
	if !validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
		s.logger().Info("approval word without matching open attention; consuming with stale prompt",
			"issue_key", binding.IssueKey)
		return s.enqueueStaleAttentionHint(ctx, binding, route, msg, &detail)
	}
	// A quoted approval names an older approval request: even a fresh
	// timestamp never lets it authorize the current one (issue #440). The
	// timestamp freshness gate below keeps its own notice for unquoted
	// approvals, so both authorization gates stay distinguishable.
	if quoted, err := s.quotedSupersededNotice(ctx, binding, msg, &detail); err != nil {
		return err
	} else if quoted {
		return s.fenceStaleAttentionReply(ctx, binding, route, msg, &detail)
	}
	if approvalStale(msg, detail.Attention) {
		s.logger().Info("approval word with stale or missing timestamp; prompting instead of approving",
			"issue_key", binding.IssueKey, "msg_at", msg.CreatedAt, "attention_at", detail.Attention.CreatedAt)
		return s.enqueueRecovery(ctx, binding, route, msg, &detail, staleApprovalNotice, "stale-approval")
	}
	_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actApproveMerge, msg.Text)
	return err
}

// handleReconcileReply interprets exact commands against the journal on the
// raw message. Feishu's case-insensitive /retry-merge spelling is wired to
// the canonical /resolve-unmerged the daemon validates. Explicit recovery —
// and plain /resume on the journaled delivery writes — requires a fresh
// trusted timestamp.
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
	if command != "" {
		if !isApprover(route, msg.SenderOpenID) {
			return s.enqueueRecovery(ctx, binding, route, msg, &detail,
				"核对操作仅限项目管理员。", "not-approver")
		}
		if !validAttention(detail.Attention, detail.ID, kindReconcile) {
			return s.enqueueStaleAttentionHint(ctx, binding, route, msg, &detail)
		}
		// A recovery command quoted to a superseded reconcile notice never
		// authorizes the current journal: the attention CAS would otherwise
		// bind an authorization to an attention its sender never saw
		// (issue #440). Unquoted commands keep the existing freshness gate.
		if quoted, err := s.quotedSupersededNotice(ctx, binding, msg, &detail); err != nil {
			return err
		} else if quoted {
			return s.fenceStaleAttentionReply(ctx, binding, route, msg, &detail)
		}
		// Bind explicit recovery — and plain /resume on the journaled delivery
		// writes (push / create_pr / update_pr_body) — to the attention that
		// was open when the operator sent the command (trusted-source
		// freshness). Read-only merge resume, the known-merged inspection
		// phases and /cancel stay ungated.
		if confirmed || (command == reconcile.Resume && effect.Allows(reconcile.ResumeConfirm)) {
			if approvalStale(msg, detail.Attention) {
				s.logger().Info("recovery authorization with stale or missing timestamp; prompting instead of authorizing",
					"issue_key", binding.IssueKey, "msg_at", msg.CreatedAt, "attention_at", detail.Attention.CreatedAt)
				return s.enqueueRecovery(ctx, binding, route, msg, &detail,
					staleRecoveryNotice, "stale-confirm")
			}
		}
		_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, command, msg.Text)
		return err
	}
	if _, _, attempt := slashAttempt(msg.Text); attempt || mentionsMergeRetry(msg.Text) {
		// Unknown payload form, misplaced or effect-incompatible command
		// (including question-marked tokens such as "/resume?", quoted or
		// inline-code forms, and sentences embedding a recovery command):
		// deterministic phase guidance.
		return s.enqueueRecovery(ctx, binding, route, msg, &detail, slashRejection, "slash-invalid")
	}
	return s.enqueueRecovery(ctx, binding, route, msg, &detail,
		"任务暂停，正在等待核对。", "phase-guidance")
}

// queuedCancelUnavailable is the scoped, read-only guidance for every
// /cancel attempt in queued/waiting_deps: Feishu cancellation is disabled in
// these phases, so no alternate route is offered.
const queuedCancelUnavailable = "排队中的任务暂不支持在话题内取消；任务开始执行或有进展时会在本话题同步。"

// waitSlashRejection is the deterministic refusal for every non-cancel
// command attempt while a task is parked on an external wait. /resume is
// deliberately never offered: the wait recovers on its own.
const waitSlashRejection = "该指令在自动等待阶段不可用。等待期间回复其他内容会把下次尝试提前到当前，恢复后自动继续。"

// waitCancelPrivilegedNotice is the authorization boundary for the only
// command the wait accepts: the same admins who run reconcile cancels.
const waitCancelPrivilegedNotice = "取消任务仅限项目管理员。"

// waitCancelUnavailableNotice is the older-daemon boundary: without the
// detail episode marker there is no atomic wait identity guard, so an
// unguarded cancel write is out of the question. The notice explains the
// current phase and keeps the unavailable command out of every guidance.
const waitCancelUnavailableNotice = "当前 Daemon 版本不支持在话题内取消等待中的任务；任务会在下次尝试自动恢复，需要取消时请通过 Web Console 操作。"

// waitCancelUnverifiableNotice is the dispatch-time counterpart: a plan
// whose identity cannot be verified against the live detail (older daemon
// marker missing, or a journal predating identity binding) never dispatches.
const waitCancelUnverifiableNotice = "当前无法安全核对任务的等待状态，取消未执行；请通过 Web Console 操作或稍后再试。"

// handleExternalWaitReply routes replies for a task parked on a confirmed
// external wait (issue #455). Any non-command text submits retry_now once
// through the shared idempotent action plumbing; /cancel stays authorized
// to project admins and is verified against the live parked state before
// its single dispatch; every other slash command is refused without
// offering /resume — the wait recovers on its own.
func (s *Service) handleExternalWaitReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	trimmed := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(trimmed, "/") {
		// Commands: only the exact /cancel literal from an authorized sender
		// acts — question-marked, suffixed or qualified forms are attempts
		// at something the wait does not accept.
		if hasGuardDisqualifier(msg) || !strings.EqualFold(trimmed, "/cancel") {
			return s.enqueueRecovery(ctx, binding, route, msg, &detail, waitSlashRejection, "slash-invalid")
		}
		if !isApprover(route, msg.SenderOpenID) {
			return s.enqueueRecovery(ctx, binding, route, msg, &detail, waitCancelPrivilegedNotice, "not-approver")
		}
		if detail.ExternalWaitEpisode == nil {
			// Older daemon (no episode marker in the detail): the atomic
			// wait identity guard does not exist, so the cancel write would
			// be unguarded. Explain the phase; never advertise the command.
			return s.enqueueRecovery(ctx, binding, route, msg, &detail, waitCancelUnavailableNotice, "cancel-wait-unsupported")
		}
		_, err := s.dispatchWaitCancel(ctx, binding, msg, client, &detail)
		return err
	}
	// Plain text is the retry-now signal: every group member, every wording,
	// exactly once per message via the durable plan.
	_, err := s.dispatchAction(ctx, binding, msg, client, actRetryNow, daemonclient.Command{}, "", "")
	return err
}

// handleQueuedReply only provides status and scoped command guidance.
func (s *Service) handleQueuedReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, detail daemonclient.TaskDetail) error {
	if cmd, _, attempt := slashAttempt(msg.Text); attempt {
		if cmd == "/cancel" {
			return s.enqueueRecovery(ctx, binding, route, msg, &detail, queuedCancelUnavailable, "cancel-queued")
		}
		return s.enqueueRecovery(ctx, binding, route, msg, &detail, slashRejection, "slash-invalid")
	}
	text := "任务正在排队，开始执行或有进展时会在本话题同步。"
	if detail.State == stateWaitingDeps {
		text = "任务正在等待依赖完成，进展会在本话题同步。"
	}
	return s.enqueueRecovery(ctx, binding, route, msg, &detail, text, "phase-guidance")
}

// approvalStale reports whether the approving message predates the current
// attention (trusted-source freshness): zero or older timestamps never
// approve.
func approvalStale(msg Message, attention *daemonclient.Attention) bool {
	return msg.CreatedAt.IsZero() || attention.CreatedAt.IsZero() || msg.CreatedAt.Before(attention.CreatedAt)
}

// quotedSupersededNotice reports whether msg physically quotes (Feishu
// parent_id) a previously delivered attention notice whose attention is no
// longer the task's current open one (issue #440). The identity comes from
// the durable outbox receipt the Bridge itself completed — never from a
// second registry — so legacy attention cards, text notices and root
// notices are all covered identically, and a crash between dispatch and
// receipt leaves no gap because the receipt write IS the completion.
// Receipts are scoped to the effective bot and chat, and their issue key
// must still match the binding. Quoting the CURRENT notice stays a valid
// in-flight answer; an unknown parent (progress cards, messages the Bridge
// never delivered) keeps the existing behavior. A transient lookup failure
// propagates so the inbox redelivers instead of guessing.
//
// Quote ambiguity limit (disclosed): in a threaded topic, ordinary replies
// to the topic itself quote the ROOT message, and for a topic whose root is
// itself a delivered attention notice that wire fact is indistinguishable
// from deliberately quoting that old notice. ParentID == RootID is
// therefore treated as ordinary topic dialogue (the time fence and the
// Daemon's attention CAS carry it), so a legacy attention-root topic stays
// usable for its newer waits; only quotes of NON-root notice messages
// fence. No live Feishu verification was performed (offline worker); this
// root semantics is pinned by tests and this comment.
func (s *Service) quotedSupersededNotice(ctx context.Context, binding *store.Binding,
	msg Message, detail *daemonclient.TaskDetail) (bool, error) {
	if msg.ParentID == "" || msg.ParentID == msg.MessageID || msg.ParentID == msg.RootID {
		return false, nil
	}
	receipt, err := s.Store.AttentionNoticeReceiptByMessage(ctx, binding.Bot, binding.ChatID, msg.ParentID)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	issueKey, kind, id, ok := AttentionNoticeIdentity(receipt.Key)
	if !ok || !sameIssueKey(issueKey, binding.IssueKey) {
		return false, nil // an attention of another topic never fences this thread
	}
	current := detail.Attention
	if current == nil {
		return true, nil
	}
	return current.ID != id || current.Kind != kind, nil
}

// staleAttentionReply extends quotedSupersededNotice with the time fence
// for answer and discussion replies: an unquoted reply — or one quoting a
// message that is not an attention notice — provably predating the current
// attention cannot be an answer to it (issue #440, the #430 sequence where
// the Lead already took over while an old prompt was still circulating).
// Only a nonzero message and attention timestamp can prove staleness, so
// zero timestamps keep legacy in-flight dialogue compatible; explicit
// authorization paths (approvals, reconcile commands) keep their own
// existing freshness gates and are never routed through this helper.
func (s *Service) staleAttentionReply(ctx context.Context, binding *store.Binding,
	msg Message, detail *daemonclient.TaskDetail) (bool, error) {
	stale, err := s.quotedSupersededNotice(ctx, binding, msg, detail)
	if stale || err != nil {
		return stale, err
	}
	current := detail.Attention
	return current != nil && !msg.CreatedAt.IsZero() && !current.CreatedAt.IsZero() &&
		msg.CreatedAt.Before(current.CreatedAt), nil
}

// fenceStaleAttentionReply consumes a reply that would otherwise act on a
// different current attention than the one its sender actually answered:
// nothing is forwarded to the Daemon and the bounded, phase-true notice
// names the reply as stale plus the actions that are valid right now. When
// the current attention no longer validates, recovery guidance is empty by
// construction, so the historical wording stays command-free.
func (s *Service) fenceStaleAttentionReply(ctx context.Context, binding *store.Binding,
	route config.Route, msg Message, detail *daemonclient.TaskDetail) error {
	s.logger().Info("reply answered a superseded attention notice; consuming with stale prompt",
		"issue_key", binding.IssueKey, "parent", msg.ParentID != "")
	return s.enqueueStaleAttentionHint(ctx, binding, route, msg, detail)
}

const staleRecoveryNotice = "这条恢复授权可能不是针对当前核对请求的（时间戳较旧或缺失）。为防止误授权，本次未执行。"

const staleApprovalNotice = "这条确认的时间戳较旧或缺失，本次未执行审批。"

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

// validStateAttention accepts the open attention kinds supported by a task state.
func validStateAttention(a *daemonclient.Attention, taskID, state string) bool {
	if state == stateNeedsInput && validAttention(a, taskID, kindReviewTakeover) {
		return true
	}
	kind := attentionKindFor(state)
	return kind != "" && validAttention(a, taskID, kind)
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

// replaySavedPlan validates the saved scope before recovering an action. An
// unattempted plan uses its saved endpoint, body and key before any Task read.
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
// revision, not the task revision). text is the exact user content carried
// in the command body (empty for cancel). actReply plans are labeled from
// the current state so acknowledgements distinguish a needs_input decision
// from a ready_to_merge rework. Returns whether the Daemon accepted the
// mutation.
func (s *Service) dispatchAttentionAction(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, detail daemonclient.TaskDetail, action, text string) (bool, error) {
	attention := detail.Attention
	if attention == nil {
		return false, fmt.Errorf("bridge: action %s requires an open attention (task %s)", action, detail.ID)
	}
	cmd := daemonclient.Command{
		Text:        text,
		AttentionID: attention.ID,
		Revision:    attention.Revision,
	}
	if action == actCancel {
		cmd.Text = ""
	}
	replyKind := ""
	if action == actReply {
		replyKind = replyAnswer
		if detail.State == stateReadyMerge {
			replyKind = replyRework
		}
	}
	return s.dispatchAction(ctx, binding, msg, client, action, cmd, replyKind, attention.Kind)
}

// dispatchAction persists the action plan before reserving its dispatch.
func (s *Service) dispatchAction(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, action string, cmd daemonclient.Command, replyKind, attentionKind string) (bool, error) {
	plan, err := s.planAction(ctx, msg, binding, action, cmd, replyKind, attentionKind, false)
	if err != nil {
		return false, err
	}
	return s.runPlan(ctx, binding, msg, client, plan)
}

// dispatchWaitCancel persists the wait-specific cancel plan of issue #455:
// the plan binds the exact episode identity observed at admission (the
// detail's parked overlay first-failure instant), the marker travels with
// the saved plan so every replay dispatches under the same wait-verified
// authority the message originally had, and the daemon atomically requires
// that same episode to still be parked.
func (s *Service) dispatchWaitCancel(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, detail *daemonclient.TaskDetail) (bool, error) {
	cmd := daemonclient.Command{}
	if detail != nil && detail.ExternalWait != nil && !detail.ExternalWait.FirstFailedAt.IsZero() {
		cmd.WaitFirstFailedAt = detail.ExternalWait.FirstFailedAt.UTC().Format(time.RFC3339Nano)
	}
	plan, err := s.planAction(ctx, msg, binding, actCancel, cmd, "", "", true)
	if err != nil {
		return false, err
	}
	return s.runPlan(ctx, binding, msg, client, plan)
}

// actionOutcomeKey derives the outbox scope from the canonical bot/message key.
func actionOutcomeKey(bot, messageID string) string {
	return outboxKey("hint", store.ActionKey(bot, messageID))
}

// runPlan dispatches only after committing an attempt marker. Recovery with
// that marker may read the current task, but cannot dispatch the plan again.
func (s *Service) runPlan(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, plan *actionPlan) (bool, error) {
	if plan.NodeID != binding.DaemonNodeID || plan.TaskID != binding.TaskID || plan.NodeID != client.ID() {
		s.logger().Warn("saved action plan does not match current binding; dropping",
			"plan_task", plan.TaskID, "binding_task", binding.TaskID, "issue_key", binding.IssueKey)
		return false, nil
	}
	recorded, err := s.Store.ActionOutcomeRecorded(ctx, plan.Key)
	if err != nil || recorded {
		return false, err
	}
	// Older versions recorded the outcome only in the outbox.
	legacy, err := s.Store.OutboxItem(ctx, outboxKey("hint", binding.IssueKey, "act", msg.MessageID))
	if err == nil && legacy.Bot == msg.Bot {
		return false, nil
	}
	if err != nil && !isNotFound(err) {
		return false, err
	}
	if string(plan.JournalVersion) != actionJournalVersion {
		return false, s.reconcileActionAttempt(ctx, binding, msg, client, plan,
			"无法核对原指令的发送记录")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Refuse to dispatch ANY still-pending cancel plan without a valid
	// positive attention id and revision, BEFORE reserving an attempt: no
	// attempt marker is ever created for a refused plan. Journal-version-1
	// plans lacking the attention CAS are the old task-revision queued
	// cancels; valid reconcile cancels always carry the attention CAS. Such
	// plans stay uncertain, so recovery is the read-only reconcile below.
	// The wait cancel of issue #455 is the one exception: its authority is
	// the confirmed parked wait, so the live task must still carry the
	// overlay before the single destructive POST — a replay after the task
	// moved on must never cancel active work.
	if plan.Kind == actCancel && (plan.Command.AttentionID <= 0 || plan.Command.Revision <= 0) {
		if !plan.WaitCancel {
			return false, s.reconcileActionAttempt(ctx, binding, msg, client, plan,
				"原取消指令缺少有效的对账待办编号或版本，未重新发送")
		}
		state, err := s.waitCancelTargetState(ctx, client, plan)
		if err != nil {
			cause := s.recoveryDiagnostic(client.ErrorSummary(err), recoveryCauseBudget)
			s.logger().Warn("wait cancel target check failed; not dispatched", "task_id", plan.TaskID,
				"key", plan.Key, "cause", cause)
			return false, s.recordActionOutcome(ctx, binding, msg, plan,
				"取消未执行：任务核对失败（"+cause+"）。请稍后重试或以话题内最新进展为准。")
		}
		if state != "" {
			return false, s.recordActionOutcome(ctx, binding, msg, plan, state)
		}
	}
	acquired, err := s.Store.BeginActionAttempt(ctx, plan.Key)
	if err != nil {
		return false, err
	}
	if !acquired {
		// A prior attempt is durably recorded: the dispatch outcome is
		// unknown and must never be re-sent — recover read-only.
		recorded, err := s.Store.ActionOutcomeRecorded(ctx, plan.Key)
		if err != nil || recorded {
			return false, err
		}
		return false, s.reconcileActionAttempt(ctx, binding, msg, client, plan, "已记录发送尝试，但缺少可核对的响应")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var task daemonclient.Task
	switch plan.Kind {
	case actReply:
		task, err = client.ReplyTask(ctx, plan.TaskID, plan.Key, plan.Command)
	case actSteer:
		task, err = client.SteerTask(ctx, plan.TaskID, plan.Key, plan.Command)
	default:
		task, err = client.ActionTask(ctx, plan.TaskID, plan.Kind, plan.Key, plan.Command)
	}
	if err == nil {
		emptyResult := task.ID == "" && task.Repo == "" && task.State == ""
		if !emptyResult && (task.ID != plan.TaskID ||
			repoOfIssueKey(binding.IssueKey) != strings.ToLower(strings.TrimSpace(task.Repo)) ||
			(task.IssueKey != "" && !sameIssueKey(task.IssueKey, binding.IssueKey))) {
			// A mutation response naming a different task or repo is not
			// evidence that the write landed on the bound task: never shape
			// an acknowledgement from it — the outcome stays uncertain.
			err = errors.New("bridge: mutation response does not match bound task")
		} else {
			return true, s.acknowledge(ctx, binding, msg, client, plan, task)
		}
	}
	if ctx.Err() != nil {
		// The committed attempt is recovered by the next live inbound pass.
		return false, ctx.Err()
	}
	// Upstream error text is attacker- and operator-influenced: neutralize
	// embedded known slash advice before rendering the bounded redacted cause.
	cause := reconcileDiagnostic(s.recoveryDiagnostic(client.ErrorSummary(err), recoveryCauseBudget))
	var apiErr *daemonclient.Error
	errors.As(err, &apiErr)
	if isNeedsInputPlan(plan) {
		return false, s.recordReplyFailure(ctx, binding, msg, client, plan, apiErr, cause)
	}
	if apiErr != nil && apiErr.Status >= 400 && apiErr.Status < 500 {
		s.logger().Warn("action refused by daemon", "task_id", plan.TaskID, "key", plan.Key, "cause", cause)
		if plan.Kind == actContinue && apiErr.IsContinueUnavailable() {
			// Issue #478: the typed refusal means the task was not a merged
			// partial delivery when the daemon applied the write. Answer
			// with the phase-true notice backed by a bounded live read —
			// never the generic conflict text.
			return false, s.recordContinueRefusal(ctx, binding, msg, client, plan)
		}
		text := "指令未被执行（" + cause + "）。请查看话题内最新进展后再试。"
		switch {
		case apiErr.IsIdempotencyConflict():
			text = "指令未被执行，操作键已被占用（" + cause + "）。请联系管理员核对。"
		case apiErr.Status == http.StatusConflict:
			text = "这条指令没能生效（" + cause + "）。请查看话题内最新进展。"
			if plan.Kind == actRetryNow {
				// Issue #455: a refused retry says so in wait terms — the
				// task likely left the parked wait between send and apply.
				text = "立即重试未生效（" + cause + "）。任务可能已不在自动等待，请以话题内最新进展为准。"
			}
			if plan.Kind == actCancel && plan.WaitCancel {
				// The daemon's atomic episode guard refused the cancel: the
				// bound episode is no longer parked (racing admission or a
				// replacement episode). The refusal is precise and phase-true.
				text = "任务已不在原等待期（等待已结束或任务已恢复执行），取消未生效；请以话题内最新进展为准。"
			}
		}
		return false, s.recordActionOutcome(ctx, binding, msg, plan, text)
	}
	s.logger().Warn("action outcome uncertain", "task_id", plan.TaskID, "key", plan.Key, "cause", cause)
	return false, s.recordActionOutcome(ctx, binding, msg, plan, uncertainActionHint(plan.Kind, cause))
}

// The current phase can orient the sender, but it cannot attribute a task
// transition to this request. A read failure still leaves an uncertain result.
func (s *Service) reconcileActionAttempt(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, plan *actionPlan, cause string) error {
	readCtx, cancel := context.WithTimeout(ctx, recoveryReadTimeout)
	defer cancel()
	detail, err := client.Task(readCtx, plan.TaskID)
	if err != nil {
		summary := s.recoveryDiagnostic(client.ErrorSummary(err), recoveryCauseBudget)
		s.logger().Warn("cannot read task while reconciling an uncertain action",
			"task_id", plan.TaskID, "key", plan.Key, "cause", summary)
		cause = reconcileDiagnostic(s.recoveryDiagnostic(cause+"，任务核对失败："+summary, recoveryCauseBudget))
	}
	text := uncertainActionHint(plan.Kind, cause)
	if isNeedsInputPlan(plan) {
		text = replyFailurePhase(plan) + text
	}
	route, ok := s.Config.Route(binding.Bot, binding.ChatID)
	if err == nil && ok && taskMatchesBinding(&detail.Task, binding, route, client.ID()) {
		text += "当前任务阶段为" + s.recoveryDiagnostic(stateLabelFor(detail.State, detail.PartialDelivery != nil), 40) + "。"
	}
	return s.recordActionOutcome(ctx, binding, msg, plan, text)
}

func (s *Service) recordActionOutcome(ctx context.Context, binding *store.Binding, msg Message,
	plan *actionPlan, text string) error {
	encoded, err := encodePayload(store.OutboundPayload{Text: text, MentionOpenIDs: mentionList(msg.SenderOpenID)})
	if err != nil {
		return err
	}
	return s.Store.RecordActionOutcome(ctx, plan.Key, store.Outbox{
		Key: actionOutcomeKey(msg.Bot, msg.MessageID), Bot: binding.Bot, ChatID: binding.ChatID,
		ThreadID: binding.ThreadID, RootMessageID: binding.RootMessageID, IssueKey: binding.IssueKey,
		Payload: encoded,
	})
}

// waitCancelTargetState verifies a wait cancel's target before its single
// POST: it returns ("", nil) while the daemon can verify the plan's bound
// episode is still parked — same queued state, same overlay identity as the
// plan's WaitFirstFailedAt — and a precise, phase-true refusal text for
// every other outcome. An older daemon detail without the episode marker,
// or a journal predating identity binding, refuses as unverifiable: the
// unguarded write never happens. The read is a bounded pure read — never
// retried into a write.
func (s *Service) waitCancelTargetState(ctx context.Context, client *daemonclient.Client, plan *actionPlan) (string, error) {
	readCtx, cancel := context.WithTimeout(ctx, recoveryReadTimeout)
	defer cancel()
	detail, err := client.Task(readCtx, plan.TaskID)
	if err != nil {
		return "", err
	}
	if detail.ExternalWaitEpisode == nil {
		return waitCancelUnverifiableNotice, nil
	}
	if detail.State != stateQueued || detail.ExternalWait == nil {
		return "任务已不在自动等待（当前阶段：" + s.recoveryDiagnostic(stateLabelFor(detail.State, detail.PartialDelivery != nil), 40) + "），取消未执行；请以话题内最新进展为准。", nil
	}
	if plan.Command.WaitFirstFailedAt == "" {
		return waitCancelUnverifiableNotice, nil
	}
	if detail.ExternalWait.FirstFailedAt.UTC().Format(time.RFC3339Nano) != plan.Command.WaitFirstFailedAt {
		return "任务已进入新的等待期，原取消未执行；请以话题内最新进展为准。", nil
	}
	return "", nil
}

// acknowledge queues the applied-action acknowledgement under the message's
// single durable outcome key, so redelivered messages replay the same plan
// and collapse onto the same already-recorded outcome. For queued results a
// bounded, optional live queue snapshot is appended AFTER the action was
// accepted; the basic ack survives a missing body or a failed snapshot
// read. The wording states what the Daemon accepted: a re-queued resume,
// approval or rework is phrased as a completed transition ("重新排队"), a
// re-queued needs_input answer as continued work, merge retry keeps its
// own wording distinct from resume, and steering as forwarded to the Lead
// (never "started").
func (s *Service) acknowledge(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, plan *actionPlan, task daemonclient.Task) error {
	var text string
	queuedResult := task.State == stateQueued || task.State == stateWaitingDeps
	switch plan.Kind {
	case actResume:
		if queuedResult {
			text = "已接受恢复指令，任务已重新排队，即将继续执行。"
		} else {
			text = "已接受恢复指令，任务将核对当前状态后处理。"
		}
	case actResolveUnmerged:
		if queuedResult {
			text = "已接受重试合并指令，任务已重新排队，将核对当前状态后处理。"
		} else {
			text = "已接受重试合并指令，任务将核对当前状态后处理。"
		}
	case actApproveMerge:
		if queuedResult {
			text = "已接受合并确认，任务已重新排队进入合并流程。"
		} else {
			text = "已接受合并确认，任务进入合并流程。"
		}
	case actCancel:
		text = "已接受取消指令，任务已取消。"
	case actRetryNow:
		// Issue #455: phase feedback in wait terms. The response task is the
		// parked task itself; a present overlay reports the live attempt
		// count, an absent one falls back to the plain confirmation without
		// claiming a state the response did not carry.
		if wait := task.ExternalWait; wait != nil && wait.Attempts > 0 {
			text = fmt.Sprintf("已收到，已把下次尝试提前到当前，任务仍在自动等待（第 %d 次），恢复后自动继续。", wait.Attempts)
		} else {
			text = "已收到，已把下次尝试提前到当前，任务仍在自动等待，恢复后自动继续。"
		}
	case actContinue:
		// Issue #478: the round number comes from the response snapshot's
		// delivery history (the finished rounds; the new round is len+1).
		// A response without history — an empty body or an older daemon —
		// keeps the plain confirmation instead of inventing a number. The
		// action only re-queues the task; the start notice follows when the
		// scheduler picks it up, so the ack does not claim the round runs.
		if round := continueRoundNumber(task); round > 1 {
			text = fmt.Sprintf("已接受继续指令，任务已重新排队，即将开始第 %d 轮。", round)
			if prs := deliveryHistoryPRSummary(task); prs != "" {
				text += "此前各轮 PR：" + prs + "。"
			}
		} else {
			text = "已接受继续指令，任务已重新排队，即将开始下一轮。"
		}
	case actSteer:
		text = "已收到，修改意见已转达给 Lead。"
	case actReply:
		switch {
		case plan.ReplyKind == replyDiscussion:
			text = "已收到，Lead 会判断下一步如何处理。"
		case plan.ReplyKind == replyRework && queuedResult:
			text = "已安排返工，任务已重新排队处理你的修改意见。"
		case plan.ReplyKind == replyRework:
			text = "已安排返工，任务将按你的修改意见继续处理。"
		case queuedResult:
			// A needs_input answer can legitimately return the task to the
			// queue (e.g. parked behind a new plan): label it as continued
			// work, never as a rework rejection.
			text = "已收到你的答复，任务已重新排队，继续处理。"
		default:
			text = "已收到，任务已按你的回复继续推进。"
		}
	default:
		return nil
	}
	// Issue #417: only an actual successful non-discussion reply is
	// acknowledged by the execution card itself — the daemon emits
	// human_reply (and therefore the reply card with the accepted answer
	// and the queued phase) exclusively for action "reply", so an approved
	// merge, resume or resolve_unmerged keeps its original queued text as
	// the only acknowledgement. waiting_deps results produce no reply card
	// either (the SSE reply gate covers queued/running only), so they keep
	// the text fallback too. The durable outcome stays recorded either way.
	if plan.Kind == actReply && plan.ReplyKind != replyDiscussion && task.State == stateQueued &&
		s.cardOwnsReplyAcknowledgement(ctx, binding, plan) {
		return s.Store.RecordActionOutcomeQuiet(ctx, plan.Key)
	}
	if queuedResult && plan.Kind != actSteer && plan.Kind != actCancel && plan.Kind != actRetryNow &&
		plan.ReplyKind != replyDiscussion {
		// The live snapshot is best-effort enrichment: a failed or empty read
		// keeps the base acknowledgement unchanged, and a snapshot older than
		// the action result never claims a still-queued state (bound_queue
		// phrases advances as completed transitions).
		if summary := boundQueueSummary(ctx, client, task); summary != "" {
			text += "\n" + summary
		}
	}
	return s.recordActionOutcome(ctx, binding, msg, plan, text)
}

// cardOwnsReplyAcknowledgement reports whether an execution card will carry
// the accepted reply's status for this binding: the same task, the bound
// topic and a compact/verbose route with a card anchor in the local store.
// Quiet routes have no execution cards, and cardless bindings fall back to
// the plain success text.
func (s *Service) cardOwnsReplyAcknowledgement(ctx context.Context, binding *store.Binding, plan *actionPlan) bool {
	if plan.TaskID != binding.TaskID {
		return false
	}
	route, ok := s.Config.Route(binding.Bot, binding.ChatID)
	if !ok || route.NotifyMode == config.NotifyQuiet {
		return false
	}
	_, err := s.Store.LatestExecutionCardProgress(ctx, executionCardKey(binding.IssueKey))
	return !isNotFound(err) && err == nil
}

// uncertainActionHint renders the phase-specific uncertain-write notice:
// what was submitted, the redacted single-line cause and explicit guidance
// to inspect the latest state instead of blindly repeating the work.
func uncertainActionHint(kind, cause string) string {
	subject := map[string]string{
		actReply:           "回复",
		actSteer:           "修改意见",
		actApproveMerge:    "合并确认",
		actResume:          "恢复指令",
		actResolveUnmerged: "重试合并指令",
		actCancel:          "取消指令",
		actRetryNow:        "立即重试指令",
		actContinue:        "继续指令",
	}[kind]
	if subject == "" {
		subject = "指令"
	}
	return subject + "的执行结果未能确认（" + cause + "）。请以话题内最新进展为准，暂勿重复发送。"
}

// enqueueStaleAttentionHint tells the group that the prompt they answered has
// already been resolved or superseded; the message is consumed and nothing
// is forwarded to the Daemon. When the task still carries a valid current
// attention, the phase-valid recovery actions of that attention follow the
// notice so the sender knows what is actionable right now (issue #440);
// without one, recovery guidance is empty and the wording stays unchanged.
func (s *Service) enqueueStaleAttentionHint(ctx context.Context, binding *store.Binding,
	route config.Route, msg Message, detail *daemonclient.TaskDetail) error {
	text := recoveryNotice("这个提问已被其他人处理或已过期，请查看最新进展后再回复。", route, binding, detail, &msg)
	return s.enqueueHint(ctx, binding, msg, text, "stale-attention")
}

// enqueueHint queues a plain thread reply in the outbox.
func (s *Service) enqueueHint(ctx context.Context, binding *store.Binding, msg Message, text, tag string) error {
	return s.enqueueOutbound(ctx, binding, store.OutboundPayload{Text: text, MentionOpenIDs: mentionList(msg.SenderOpenID)},
		outboxKey("hint", binding.IssueKey, tag, msg.MessageID))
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
