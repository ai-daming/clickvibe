package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/responder"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// reply/steer/action kinds used inside durable action plans.
const (
	actReply           = "reply"
	actSteer           = "steer"
	actApproveMerge    = "approve_merge"
	actResume          = "resume"
	actResolveUnmerged = "resolve_unmerged"
	actCancel          = "cancel"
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

	// Recover a saved action before reading the task or classifying again.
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
		return s.handleRunningReply(ctx, binding, route, msg, client, detail)
	case stateNeedsInput:
		return s.handleNeedsInputReply(ctx, binding, route, msg, client, detail)
	case stateReadyMerge:
		return s.handleReadyToMergeReply(ctx, binding, route, msg, client, detail)
	case stateReconcile:
		return s.handleReconcileReply(ctx, binding, route, msg, client, detail)
	case stateQueued, stateWaitingDeps:
		return s.handleQueuedReply(ctx, binding, route, msg, client, detail)
	default:
		return s.enqueueHint(ctx, binding, msg,
			"任务当前状态（"+stateLabel(detail.State)+"）不接受新的指令，请等待下一步进展通知。", "state")
	}
}

// handleRunningReply routes running/reviewing replies: the explicit
// "/steer <意见>" command bypasses the model and queue reads entirely; any
// other text goes through read-only triage so questions are answered and
// only clearly classified steering reaches the Daemon. /cancel is never
// treated as steering here.
func (s *Service) handleRunningReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if isCancelCommand(msg.Text) {
		return s.enqueueHint(ctx, binding, msg,
			"任务正在执行中，暂不能取消；如需调整方向，请直接发送修改意见。", "cancel-running")
	}
	if payload, ok := slashPayload(msg.Text, "/steer"); ok {
		_, err := s.dispatchAction(ctx, binding, msg, client, actSteer, daemonclient.Command{Text: payload}, "")
		return err
	}
	if cmd, _, attempt := slashAttempt(msg.Text); attempt {
		// Misplaced or malformed slash attempt: deterministic guidance,
		// never a model call and never a write.
		if cmd == "/cancel" {
			return s.enqueueHint(ctx, binding, msg,
				"任务正在执行中，暂不能取消；如需调整方向，请直接发送修改意见。", "cancel-running")
		}
		return s.enqueueHint(ctx, binding, msg,
			slashMisplacedHint(cmd, lawfulCommands(route, binding, detail, msg)), "slash-invalid")
	}
	return s.naturalTriage(ctx, binding, route, msg, client, detail)
}

// handleNeedsInputReply routes answers to the open question: "/reply <答复>"
// is the explicit decision command (model bypass); natural text is triaged
// read-only first so pure questions are answered instead of hijacking the
// run, and only a clear answer intent reaches the Daemon. /cancel is only
// honored for queued/waiting_deps (requester/approver) and reconcile
// (approver), so it is never applied here. A needs_input state without the
// expected matching open attention gets a stale prompt: no fallback
// steering and no model call.
func (s *Service) handleNeedsInputReply(ctx context.Context, binding *store.Binding, route config.Route,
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
	if payload, ok := slashPayload(msg.Text, "/reply"); ok {
		_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actReply, payload)
		return err
	}
	if cmd, _, attempt := slashAttempt(msg.Text); attempt {
		if cmd == "/cancel" {
			return s.enqueueHint(ctx, binding, msg,
				"当前状态不接受取消：/cancel 仅支持排队中的任务；如需修改方向，请直接回复问题内容。", "cancel-needsinput")
		}
		return s.enqueueHint(ctx, binding, msg,
			slashMisplacedHint(cmd, lawfulCommands(route, binding, detail, msg)), "slash-invalid")
	}
	return s.naturalTriage(ctx, binding, route, msg, client, detail)
}

// handleReadyToMergeReply implements the anti-false-approval matrix:
//
//   - exact standalone approval words from a merge_approver approve, but
//     only when the message carries no mention/attachment disqualifier and
//     a nonzero CreatedAt not older than the open attention's CreatedAt
//     (trusted-source freshness); older/missing timestamps consume with a
//     prompt and never approve;
//   - question-mark forms ("合并？", "approve?") are questions, never
//     approval words: they go through read-only triage;
//   - "/reply <意见>" is the explicit rework command (model bypass);
//   - approval words from non-approvers get a reminder without any write;
//   - everything else goes through read-only triage: informational
//     questions are answered, a clear rework intent (answer) sends the
//     exact user text back via /reply, and a natural approval intent is
//     re-checked in Go (approver, no disqualifiers, non-question form,
//     open attention, fresh timestamp) before any write.
func (s *Service) handleReadyToMergeReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if isApprovalWord(msg.Text) && !hasGuardDisqualifier(msg) {
		return s.approveReadyToMerge(ctx, binding, route, msg, client, detail)
	}
	if payload, ok := slashPayload(msg.Text, "/reply"); ok {
		if !validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
			s.logger().Info("ready_to_merge rework command without matching open attention; consuming with stale prompt",
				"issue_key", binding.IssueKey)
			return s.enqueueStaleAttentionHint(ctx, binding, msg)
		}
		_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actReply, payload)
		return err
	}
	if cmd, _, attempt := slashAttempt(msg.Text); attempt {
		// Including "/approve some text" and disqualified approval words:
		// deterministic guidance pointing at the exact confirmation form.
		return s.enqueueHint(ctx, binding, msg,
			slashMisplacedHint(cmd, lawfulCommands(route, binding, detail, msg)), "slash-invalid")
	}
	if !validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
		s.logger().Info("ready_to_merge feedback without matching open attention; consuming with stale prompt",
			"issue_key", binding.IssueKey)
		return s.enqueueStaleAttentionHint(ctx, binding, msg)
	}
	return s.naturalTriage(ctx, binding, route, msg, client, detail)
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
		return s.enqueueStaleAttentionHint(ctx, binding, msg)
	}
	if approvalStale(msg, detail.Attention) {
		s.logger().Info("approval word with stale or missing timestamp; prompting instead of approving",
			"issue_key", binding.IssueKey, "msg_at", msg.CreatedAt, "attention_at", detail.Attention.CreatedAt)
		return s.enqueueHint(ctx, binding, msg,
			"这条确认可能不是针对当前合并请求的（时间戳较旧或缺失）。为防止误合并，本次未执行审批；请重新发送确认。", "stale-approval")
	}
	_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actApproveMerge, msg.Text)
	return err
}

// handleReconcileReply restricts reconcile commands to approvers with a
// valid open reconcile attention, offers /resolve-unmerged only for a
// pending merge effect, and triages every other message read-only.
// /cancel is lawful for a pending effect too: the Daemon (not the bridge)
// checks for unresolved active runs. Slash commands cease to be
// authoritative when the message mentions others or carries attachments.
func (s *Service) handleReconcileReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if cmd, payload, attempt := slashAttempt(msg.Text); attempt {
		if !hasGuardDisqualifier(msg) {
			var command string
			switch cmd {
			case "/resume":
				command = actResume
			case "/resolve-unmerged", "/resolve_unmerged":
				if strings.HasPrefix(detail.PendingEffect, "merge:") {
					command = actResolveUnmerged
				}
			case "/cancel":
				command = actCancel
			}
			if command == "" || payload != "" {
				// Unknown payload form, misplaced or effect-incompatible
				// command (including question-marked tokens such as
				// "/resume?"): deterministic guidance, never a model write.
				return s.enqueueHint(ctx, binding, msg,
					slashMisplacedHint(cmd, lawfulCommands(route, binding, detail, msg)), "slash-invalid")
			}
			if !isApprover(route, msg.SenderOpenID) {
				return s.enqueueHint(ctx, binding, msg,
					"对账操作仅限项目管理员。", "not-approver")
			}
			if !validAttention(detail.Attention, detail.ID, kindReconcile) {
				return s.enqueueStaleAttentionHint(ctx, binding, msg)
			}
			_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, command, msg.Text)
			return err
		}
		return s.enqueueHint(ctx, binding, msg,
			slashMisplacedHint(cmd, lawfulCommands(route, binding, detail, msg)), "slash-invalid")
	}
	return s.naturalTriage(ctx, binding, route, msg, client, detail)
}

// handleQueuedReply supports a task-revision guarded cancellation from the
// requester or an approver. Natural requests use the same guard after triage.
func (s *Service) handleQueuedReply(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if isCancelCommand(msg.Text) && !hasGuardDisqualifier(msg) {
		return s.cancelQueued(ctx, binding, route, msg, client, detail)
	}
	if cmd, _, attempt := slashAttempt(msg.Text); attempt {
		// "/cancel <extra>" and disqualified cancel attempts included:
		// deterministic guidance with the exact cancellation form.
		return s.enqueueHint(ctx, binding, msg,
			slashMisplacedHint(cmd, lawfulCommands(route, binding, detail, msg)), "slash-invalid")
	}
	return s.naturalTriage(ctx, binding, route, msg, client, detail)
}

func canCancel(binding *store.Binding, route config.Route, msg Message) bool {
	return isApprover(route, msg.SenderOpenID) ||
		(binding.RequesterOpenID != "" && msg.SenderOpenID == binding.RequesterOpenID)
}

// pendingEffectHint consumes a cancel attempt on a task with an unresolved
// pending effect: the Daemon would refuse it, so the bridge answers with
// phase-honest guidance and no lawful-command advertising (none applies).
func (s *Service) pendingEffectHint(ctx context.Context, binding *store.Binding, msg Message) error {
	return s.enqueueHint(ctx, binding, msg,
		"任务存在未完成的挂起效果，暂不能取消；请等待系统完成收尾或对账提示后再操作。", "cancel-pending-effect")
}

func (s *Service) cancelDenied(ctx context.Context, binding *store.Binding, msg Message) error {
	return s.enqueueHint(ctx, binding, msg,
		"只有需求提出人或项目管理员可以取消该任务。", "cancel-denied")
}

// maxResponderReplyRunes mirrors the responder's own validated reply bound;
// SafeText re-bounds sanitized model text for Feishu.
const maxResponderReplyRunes = 2000

// phaseAllowedActions lists the action intents the CURRENT state (and
// pending effect) permits, using responder intent constants. Guarded
// intents stay listed even for senders who cannot exercise them, so an
// unauthorized request can be diagnosed; sender authorization is enforced
// independently in Go before any write (both for explicit and natural
// actions).
func phaseAllowedActions(detail daemonclient.TaskDetail) []string {
	switch detail.State {
	case stateRunning, stateReviewing:
		return []string{responder.IntentSteer}
	case stateNeedsInput:
		return []string{responder.IntentAnswer}
	case stateReadyMerge:
		return []string{responder.IntentAnswer, responder.IntentApproveMerge}
	case stateReconcile:
		allowed := []string{responder.IntentResume, responder.IntentCancel}
		if strings.HasPrefix(detail.PendingEffect, "merge:") {
			allowed = append(allowed, responder.IntentResolveUnmerged)
		}
		return allowed
	case stateQueued, stateWaitingDeps:
		return []string{responder.IntentCancel}
	}
	return nil
}

// naturalTriage classifies one natural-language (non-command) bound-thread
// message via the read-only responder and maps the outcome onto
// phase-legal dispatches. It never mutates on its own: every action intent
// must be phase-eligible AND pass the Go-side authorization/CAS gates in
// applyIntent before reaching dispatchAction/dispatchAttentionAction.
// Failure modes are conservative: a nil responder, a model failure or an
// unknown intent consumes the message with a redacted single-line cause
// plus only the slash actions that are lawful right now — no fallback
// writes, no action plan.
func (s *Service) naturalTriage(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	lawful := lawfulCommands(route, binding, detail, msg)
	if s.Responder == nil {
		s.logger().Warn("no responder configured; consuming natural message conservatively",
			"issue_key", binding.IssueKey, "state", detail.State)
		return s.enqueueHint(ctx, binding, msg,
			conservativeHint("自动理解服务未配置", lawful), "triage-unavailable")
	}
	res, err := s.Responder.Respond(ctx, s.responderRequest(ctx, binding, msg, client, detail))
	if err != nil {
		cause := responder.SafeText(err.Error())
		s.logger().Warn("natural message triage failed; consumed with lawful-command hint",
			"issue_key", binding.IssueKey, "state", detail.State, "cause", cause)
		return s.enqueueHint(ctx, binding, msg, conservativeHint(cause, lawful), "triage-failed")
	}
	return s.applyIntent(ctx, binding, route, msg, client, detail, lawful, res.Intent, res.Reply)
}

// responderRequest builds the bounded, read-only triage input from the
// validated task detail, the current open prompt and the live (bounded,
// best-effort) queue snapshot.
func (s *Service) responderRequest(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, detail daemonclient.TaskDetail) responder.Request {
	return responder.Request{
		Text:           msg.Text,
		State:          detail.State,
		IssueKey:       binding.IssueKey,
		Title:          detail.Title,
		PRURL:          detail.PRURL,
		ReviewReport:   detail.ReviewReport,
		Attention:      attentionContext(detail.Attention),
		Queue:          boundQueueSummary(ctx, client, detail.Task),
		AllowedActions: phaseAllowedActions(detail),
	}
}

// attentionContext renders the open attention (kind plus bounded prompt) as
// trusted one-line context for the classifier.
func attentionContext(a *daemonclient.Attention) string {
	if a == nil {
		return ""
	}
	return a.Kind + "：" + oneLine(a.PromptText, 240)
}

// applyIntent maps one classified intent onto its dispatch. Informational
// outcomes are answered BEFORE any phase-action filtering; every action
// intent must then be phase-eligible AND pass the Go-side
// authorization/CAS gates before reaching the Daemon.
func (s *Service) applyIntent(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail,
	lawful, intent, reply string) error {
	switch intent {
	case responder.IntentChat, responder.IntentClarify, responder.IntentReply:
		// Informational: a deterministic outbox key, never an action plan,
		// never steering, and never subject to phase-action filtering.
		// Untrusted model text is sanitized before render.
		return s.enqueueHint(ctx, binding, msg,
			truncateRunes(responder.SafeText(reply), maxResponderReplyRunes), "ask")
	}
	if !slices.Contains(phaseAllowedActions(detail), intent) {
		// The responder downgrades ineligible actions already; this guard
		// keeps the bridge honest even against a misbehaving classifier.
		return s.enqueueHint(ctx, binding, msg,
			conservativeHint("模型返回了不可用意图 "+responder.SafeText(intent), lawful), "triage-invalid")
	}
	if isQuestionForm(msg.Text) {
		// Ordinary question-mark forms stay read-only under ANY returned
		// action intent: a misclassified question must never mutate the
		// task. Explicit slash commands remain the deterministic path.
		s.logger().Info("question-form message classified as action; staying read-only",
			"issue_key", binding.IssueKey, "state", detail.State, "intent", responder.SafeText(intent))
		return s.enqueueHint(ctx, binding, msg,
			"你想了解这个操作，还是确认要执行它？"+slashLawfulSuffix(lawful), "triage-question")
	}
	switch intent {
	case responder.IntentAnswer:
		// needs_input decision or ready_to_merge rework: the exact user
		// text goes to the Daemon with the attention CAS; attention gates
		// were validated by the caller before triage.
		_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actReply, msg.Text)
		return err
	case responder.IntentSteer:
		_, err := s.dispatchAction(ctx, binding, msg, client, actSteer, daemonclient.Command{Text: msg.Text}, "")
		return err
	case responder.IntentApproveMerge:
		return s.applyNaturalApproval(ctx, binding, route, msg, client, detail)
	case responder.IntentResume:
		return s.applyReconcileIntent(ctx, binding, route, msg, client, detail, intent)
	case responder.IntentResolveUnmerged:
		return s.applyReconcileIntent(ctx, binding, route, msg, client, detail, intent)
	case responder.IntentCancel:
		return s.applyCancelIntent(ctx, binding, route, msg, client, detail)
	default:
		return s.enqueueHint(ctx, binding, msg,
			conservativeHint("模型返回了未知意图 "+responder.SafeText(intent), lawful), "triage-invalid")
	}
}

// applyNaturalApproval applies a model-classified approval only after the
// same guards as the deterministic path: no mention/attachment
// disqualifiers, no question form, sender is an approver, exact open
// attention, fresh timestamp.
func (s *Service) applyNaturalApproval(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if hasGuardDisqualifier(msg) || isQuestionForm(msg.Text) {
		// Discussion-shaped or question-shaped text never approves: consume
		// with the explicit confirmation affordance instead.
		s.logger().Info("natural approval with disqualifiers; consuming without approving",
			"issue_key", binding.IssueKey)
		return s.enqueueHint(ctx, binding, msg,
			"为防止误合并，@他人或带附件、或问句形式的确认不会被执行；请单独发送「批准」或 /approve 进行确认。", "approval-ambiguous")
	}
	if !isApprover(route, msg.SenderOpenID) {
		return s.enqueueHint(ctx, binding, msg, "已收到，最终合并需由项目管理员确认。", "not-approver")
	}
	if !validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
		s.logger().Info("natural approval without matching open attention; consuming with stale prompt",
			"issue_key", binding.IssueKey)
		return s.enqueueStaleAttentionHint(ctx, binding, msg)
	}
	if approvalStale(msg, detail.Attention) {
		s.logger().Info("natural approval with stale or missing timestamp; prompting instead of approving",
			"issue_key", binding.IssueKey, "msg_at", msg.CreatedAt, "attention_at", detail.Attention.CreatedAt)
		return s.enqueueHint(ctx, binding, msg,
			"这条确认可能不是针对当前合并请求的（时间戳较旧或缺失）。为防止误合并，本次未执行审批；请重新发送确认。", "stale-approval")
	}
	_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actApproveMerge, msg.Text)
	return err
}

// applyCancelIntent applies a model-classified cancel after Go-side gates:
// in reconcile it is approver-only with the open attention CAS (the Daemon
// itself checks for unresolved active runs — the bridge adds no
// pending-effect exclusion); in queued/waiting_deps the
// requester-or-approver rule applies and the pending effect must be empty,
// mirroring what the Daemon enforces. Dangerous destructive actions never
// fire on disqualified (mention/attachment) or question-shaped messages.
func (s *Service) applyCancelIntent(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	lawful := lawfulCommands(route, binding, detail, msg)
	if hasGuardDisqualifier(msg) || isQuestionForm(msg.Text) {
		s.logger().Info("natural cancel with disqualifiers; consuming without acting",
			"issue_key", binding.IssueKey)
		return s.enqueueHint(ctx, binding, msg,
			"为防止误操作，@他人、带附件或问句形式的取消不会被执行。"+slashLawfulSuffix(lawful), "cancel-ambiguous")
	}
	if detail.State == stateReconcile {
		if !isApprover(route, msg.SenderOpenID) {
			return s.enqueueHint(ctx, binding, msg,
				"对账操作仅限项目管理员。", "not-approver")
		}
		if !validAttention(detail.Attention, detail.ID, kindReconcile) {
			return s.enqueueStaleAttentionHint(ctx, binding, msg)
		}
		_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, actCancel, "")
		return err
	}
	return s.cancelQueued(ctx, binding, route, msg, client, detail)
}

func (s *Service) cancelQueued(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail) error {
	if !canCancel(binding, route, msg) {
		return s.cancelDenied(ctx, binding, msg)
	}
	if detail.PendingEffect != "" {
		return s.pendingEffectHint(ctx, binding, msg)
	}
	if detail.Revision <= 0 {
		return s.enqueueHint(ctx, binding, msg,
			"无法核对排队任务的版本，本次未取消任务。请查看话题内最新进展。", "cancel-missing-revision")
	}
	_, err := s.dispatchAction(ctx, binding, msg, client, actCancel, daemonclient.Command{Revision: detail.Revision}, "")
	return err
}

// applyReconcileIntent applies model-classified reconcile actions after
// Go-side authorization: approvers only, mention/attachment disqualifiers
// refuse the privileged intent, and resolve_unmerged only for a pending
// merge effect.
func (s *Service) applyReconcileIntent(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, detail daemonclient.TaskDetail, intent string) error {
	if hasGuardDisqualifier(msg) {
		s.logger().Info("natural reconcile action with disqualifiers; consuming without acting",
			"issue_key", binding.IssueKey)
		return s.enqueueHint(ctx, binding, msg,
			"为防止误操作，@他人或带附件的消息不会执行对账动作；请管理员单独发送对应指令。"+slashLawfulSuffix(lawfulCommands(route, binding, detail, msg)), "reconcile-ambiguous")
	}
	if !isApprover(route, msg.SenderOpenID) {
		return s.enqueueHint(ctx, binding, msg,
			"对账操作仅限项目管理员。", "not-approver")
	}
	if intent == responder.IntentResolveUnmerged && !strings.HasPrefix(detail.PendingEffect, "merge:") {
		return s.enqueueHint(ctx, binding, msg,
			"/resolve-unmerged 仅适用于合并挂起需要收尾的情况。"+lawfulCommands(route, binding, detail, msg), "reconcile-invalid")
	}
	if !validAttention(detail.Attention, detail.ID, kindReconcile) {
		return s.enqueueStaleAttentionHint(ctx, binding, msg)
	}
	action := actResume
	if intent == responder.IntentResolveUnmerged {
		action = actResolveUnmerged
	}
	_, err := s.dispatchAttentionAction(ctx, binding, msg, client, detail, action, msg.Text)
	return err
}

// approvalStale reports whether the approving message predates the current
// attention (trusted-source freshness): zero or older timestamps never
// approve.
func approvalStale(msg Message, attention *daemonclient.Attention) bool {
	return msg.CreatedAt.IsZero() || attention.CreatedAt.IsZero() || msg.CreatedAt.Before(attention.CreatedAt)
}

// conservativeHint renders the read-side failure notice: one redacted
// single-line cause plus only the slash actions lawful right now.
func conservativeHint(cause, lawful string) string {
	text := "暂时无法处理这条消息"
	if cause != "" {
		text += "（" + cause + "）"
	}
	text += "。"
	if lawful != "" {
		text += lawful + "。"
	}
	return text
}

// slashMisplacedHint tells the sender why a slash attempt did not run and
// which commands are lawful instead. Never offers inapplicable commands.
func slashMisplacedHint(cmd, lawful string) string {
	text := "指令 " + responder.SafeText(cmd) + " 在当前阶段不可用或格式有误。"
	if lawful != "" {
		text += lawful + "。"
	}
	return text
}

// slashLawfulSuffix appends the lawful-command clause when one exists.
func slashLawfulSuffix(lawful string) string {
	if lawful == "" {
		return ""
	}
	return lawful + "。"
}

// lawfulCommands renders the slash actions valid for the current state,
// open attention, pending effect, sender and message context, so failure
// hints only ever offer applicable commands: privileged entries appear only
// for senders authorized to use them with a clean (unqualified) message, and
// attention-bound entries only while the matching open attention exists.
func lawfulCommands(route config.Route, binding *store.Binding, detail daemonclient.TaskDetail, msg Message) string {
	var cmds []string
	switch detail.State {
	case stateRunning, stateReviewing:
		cmds = append(cmds, "/steer <修改意见>")
	case stateNeedsInput:
		if validAttention(detail.Attention, detail.ID, kindNeedsInput) {
			cmds = append(cmds, "/reply <答复内容>")
		}
	case stateReadyMerge:
		if validAttention(detail.Attention, detail.ID, kindReadyToMerge) {
			cmds = append(cmds, "/reply <返工意见>")
			if isApprover(route, msg.SenderOpenID) && !hasGuardDisqualifier(msg) &&
				!isQuestionForm(msg.Text) && !approvalStale(msg, detail.Attention) {
				cmds = append(cmds, "「批准」或 /approve")
			}
		}
	case stateReconcile:
		if isApprover(route, msg.SenderOpenID) && !hasGuardDisqualifier(msg) &&
			validAttention(detail.Attention, detail.ID, kindReconcile) {
			cmds = append(cmds, "/resume")
			if strings.HasPrefix(detail.PendingEffect, "merge:") {
				cmds = append(cmds, "/resolve-unmerged")
			}
			if reconcileCancelAvailable(detail) {
				cmds = append(cmds, "/cancel")
			}
		}
	case stateQueued, stateWaitingDeps:
		if detail.PendingEffect == "" && detail.Revision > 0 && canCancel(binding, route, msg) {
			cmds = append(cmds, "/cancel")
		}
	}
	if len(cmds) == 0 {
		return ""
	}
	return "当前可用指令：" + strings.Join(cmds, "、")
}

// reconcileCancelAvailable mirrors the daemon's ActiveRuns filter. A missing
// run list or status cannot establish that all runs have settled.
func reconcileCancelAvailable(detail daemonclient.TaskDetail) bool {
	if detail.Runs == nil {
		return false
	}
	for _, run := range detail.Runs {
		switch run.Status {
		case "", "starting", "running":
			return false
		}
	}
	return true
}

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
	return s.dispatchAction(ctx, binding, msg, client, action, cmd, replyKind)
}

// dispatchAction persists the action plan before reserving its dispatch.
func (s *Service) dispatchAction(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, action string, cmd daemonclient.Command, replyKind string) (bool, error) {
	plan, err := s.planAction(ctx, msg, binding, action, cmd, replyKind)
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
	if plan.Kind == actCancel && plan.Command.Revision <= 0 {
		return false, s.recordActionOutcome(ctx, binding, msg, plan,
			"无法核对原取消指令的版本，执行结果未确认。请以话题内最新进展为准。")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	acquired, err := s.Store.BeginActionAttempt(ctx, plan.Key)
	if err != nil {
		return false, err
	}
	if !acquired {
		recorded, err := s.Store.ActionOutcomeRecorded(ctx, plan.Key)
		if err != nil || recorded {
			return false, err
		}
		return false, s.reconcileActionAttempt(ctx, binding, msg, client, plan)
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
	cause := responder.SafeText(client.ErrorSummary(err))
	var apiErr *daemonclient.Error
	if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 {
		s.logger().Warn("action refused by daemon", "task_id", plan.TaskID, "key", plan.Key, "cause", cause)
		text := "指令未被执行（" + cause + "）。请查看话题内最新进展后再试。"
		switch {
		case apiErr.IsIdempotencyConflict():
			text = "指令未被执行，操作键已被占用（" + cause + "）。请联系管理员核对。"
		case apiErr.Status == http.StatusConflict:
			text = "这条指令没能生效（" + cause + "）。请查看话题内最新进展。"
		}
		return false, s.recordActionOutcome(ctx, binding, msg, plan, text)
	}
	s.logger().Warn("action outcome uncertain", "task_id", plan.TaskID, "key", plan.Key, "cause", cause)
	return false, s.recordActionOutcome(ctx, binding, msg, plan, uncertainActionHint(plan.Kind, cause))
}

// The current phase can orient the sender, but it cannot attribute a task
// transition to this request. A read failure still leaves an uncertain result.
func (s *Service) reconcileActionAttempt(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, plan *actionPlan) error {
	text := uncertainActionHint(plan.Kind, "已记录发送尝试，但缺少可核对的响应")
	detail, err := client.Task(ctx, plan.TaskID)
	if err != nil {
		s.logger().Warn("cannot read task while reconciling an attempted action",
			"task_id", plan.TaskID, "key", plan.Key, "cause", responder.SafeText(client.ErrorSummary(err)))
	} else if detail.ID == plan.TaskID && sameIssueKey(detail.IssueKey, binding.IssueKey) &&
		strings.EqualFold(strings.TrimSpace(detail.Repo), repoOfIssueKey(binding.IssueKey)) {
		text += "当前任务阶段为" + responder.SafeText(stateLabel(detail.State)) + "。"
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

// acknowledge queues the applied-action acknowledgement under the message's
// single durable outcome key, so redelivered messages replay the same plan
// and collapse onto the same already-recorded outcome. For queued results a
// bounded, optional live queue snapshot is appended AFTER the action was
// accepted; the basic ack survives a missing body or a failed snapshot
// read. The wording states what the Daemon accepted: a re-queued resume,
// approval or rework is phrased as a completed transition ("重新排队"), a
// re-queued needs_input answer as continued work, resolve-unmerged keeps its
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
			text = "已接受恢复指令，任务会继续执行。"
		}
	case actResolveUnmerged:
		if queuedResult {
			text = "已接受未合并收尾指令，任务已重新排队按未合并收尾。"
		} else {
			text = "已接受未合并收尾指令，任务将按未合并收尾。"
		}
	case actApproveMerge:
		if queuedResult {
			text = "已接受合并确认，任务已重新排队进入合并流程。"
		} else {
			text = "已接受合并确认，任务进入合并流程。"
		}
	case actCancel:
		text = "已接受取消指令，任务已取消。"
	case actSteer:
		text = "已收到，修改意见已转达给 Lead。"
	case actReply:
		switch {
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
	if queuedResult {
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

// uncertainActionHint renders the phase-specific uncertain-write notice:
// what was submitted, the redacted single-line cause and explicit guidance
// to inspect the latest state instead of blindly repeating the work.
func uncertainActionHint(kind, cause string) string {
	subject := map[string]string{
		actReply:           "回复",
		actSteer:           "修改意见",
		actApproveMerge:    "合并确认",
		actResume:          "恢复指令",
		actResolveUnmerged: "未合并收尾指令",
		actCancel:          "取消指令",
	}[kind]
	if subject == "" {
		subject = "指令"
	}
	return subject + "的执行结果未能确认（" + cause + "）。请以话题内最新进展为准，暂勿重复发送。"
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
