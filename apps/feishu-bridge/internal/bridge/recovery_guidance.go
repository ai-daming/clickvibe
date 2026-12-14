package bridge

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

const (
	recoveryReadTimeout  = 2 * time.Second
	recoveryCauseBudget  = 240
	reconcileCauseBudget = 3000
)

func taskMatchesBinding(task *daemonclient.Task, binding *store.Binding, route config.Route, node string) bool {
	return node != "" && node == binding.DaemonNodeID && validTask(task) &&
		task.ID == binding.TaskID && sameIssueKey(task.IssueKey, binding.IssueKey) &&
		strings.EqualFold(task.Repo, strings.TrimSpace(route.Repo))
}

const needsInputFailurePhase = "等待答复阶段（needs_input）："

const reviewTakeoverFailurePhase = "等待人工接手独立审查阶段（review_takeover）："

func replyFailurePhase(plan *actionPlan) string {
	if plan.AttentionKind == kindReviewTakeover {
		return reviewTakeoverFailurePhase
	}
	return needsInputFailurePhase
}

func isNeedsInputPlan(plan *actionPlan) bool {
	return plan.Kind == actReply && plan.ReplyKind == replyAnswer
}

func (s *Service) recordReplyFailure(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, plan *actionPlan, apiErr *daemonclient.Error, cause string) error {
	if apiErr == nil || apiErr.Status < 400 || apiErr.Status >= 500 || apiErr.Status == http.StatusRequestTimeout {
		s.logger().Warn("reply outcome uncertain", "task_id", plan.TaskID, "key", plan.Key, "cause", cause)
		return s.recordActionOutcome(ctx, binding, msg, plan,
			replyFailurePhase(plan)+uncertainActionHint(actReply, cause))
	}
	s.logger().Warn("reply refused by daemon", "task_id", plan.TaskID, "key", plan.Key, "cause", cause)
	text := replyFailurePhase(plan) + "回复未被接受（" + cause + "）。请查看话题内最新进展。"
	// Only an input rejection can lead to a corrected reply. Conflicts,
	// including CAS and idempotency conflicts, close this path.
	if apiErr.Status == http.StatusBadRequest || apiErr.Status == http.StatusUnprocessableEntity {
		if route, ok := s.Config.Route(binding.Bot, binding.ChatID); ok {
			detail, err := s.refreshReplyAttention(ctx, client, binding, route, plan)
			if err != nil {
				refreshCause := reconcileDiagnostic(s.recoveryDiagnostic(client.ErrorSummary(err), recoveryCauseBudget))
				text += "任务核对失败（" + refreshCause + "）。"
			}
			text = recoveryNotice(text, route, binding, detail, &msg)
		}
	}
	return s.recordActionOutcome(ctx, binding, msg, plan, text)
}

// staticContinueUnavailable is the refusal notice when no live detail can
// ground the phase claim: it names the action's precondition without
// inventing a state and offers no commands.
const staticContinueUnavailable = "继续指令未生效：只有已合并的部分交付能开始下一轮，任务当前不接受该指令。请查看话题内最新进展。"

// continueRefusalBrokenRecord answers a refusal that will repeat: the daemon
// refuses a merged partial delivery whose finished round has no pull request
// identity every time, so no command is offered with it.
const continueRefusalBrokenRecord = "继续指令未生效：这条已合并的部分交付缺少 PR 身份，无法开始下一轮，请在控制台核对该任务。"

// recordContinueRefusal answers the daemon's typed 409 continue_unavailable
// refusal (issue #478): the continue write only wakes a merged partial
// delivery, so the notice names the state the daemon refused in and offers
// only that state's valid recovery commands, reusing the shared recovery
// matrix. A merged partial delivery that carries its pull request accepts
// the command again, so a refusal there belonged to the moment the command
// arrived; a head claiming the round cannot start would contradict the
// /continue the notice offers. A bounded live read backs the claim; a failed
// read keeps a bounded redacted cause, and a read that no longer matches the
// binding never quotes a foreign task's phase.
func (s *Service) recordContinueRefusal(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, plan *actionPlan) error {
	readCtx, cancel := context.WithTimeout(ctx, recoveryReadTimeout)
	defer cancel()
	detail, err := client.Task(readCtx, plan.TaskID)
	if err == nil {
		if route, ok := s.Config.Route(binding.Bot, binding.ChatID); ok &&
			taskMatchesBinding(&detail.Task, binding, route, client.ID()) {
			phase := s.recoveryDiagnostic(stateLabelFor(detail.State, detail.PartialDelivery != nil), 40)
			head := "继续指令未生效：任务当前阶段（" + phase + "）不能开始下一轮。"
			if detail.State == stateMerged && detail.PartialDelivery != nil {
				if detail.PRNumber <= 0 {
					return s.recordActionOutcome(ctx, binding, msg, plan, continueRefusalBrokenRecord)
				}
				head = "继续指令未生效：发送时任务还不能开始下一轮；任务当前已合并（部分交付），可以重新发送。"
			}
			return s.recordActionOutcome(ctx, binding, msg, plan, recoveryNotice(head, route, binding, &detail, &msg))
		}
		return s.recordActionOutcome(ctx, binding, msg, plan, staticContinueUnavailable)
	}
	s.logger().Warn("continue refusal cannot verify live state", "task_id", plan.TaskID, "key", plan.Key,
		"cause", s.recoveryDiagnostic(client.ErrorSummary(err), recoveryCauseBudget))
	cause := reconcileDiagnostic(s.recoveryDiagnostic("任务核对失败："+client.ErrorSummary(err), recoveryCauseBudget))
	return s.recordActionOutcome(ctx, binding, msg, plan,
		"这条指令没能生效（继续指令只对已合并的部分交付可用，"+cause+"）。请查看话题内最新进展。")
}

// refreshReplyAttention checks whether correction is still possible for
// the same binding and attention after the daemon rejected a reply.
func (s *Service) refreshReplyAttention(ctx context.Context, client *daemonclient.Client,
	binding *store.Binding, route config.Route, plan *actionPlan) (*daemonclient.TaskDetail, error) {
	ctx, cancel := context.WithTimeout(ctx, recoveryReadTimeout)
	defer cancel()
	current, err := client.Task(ctx, plan.TaskID)
	if err != nil {
		return nil, err
	}
	kind := plan.AttentionKind
	if kind == "" {
		kind = kindNeedsInput // Older answer plans stored only a reply kind.
	}
	expected := daemonclient.Attention{
		TaskID: plan.TaskID, Kind: kind, ID: plan.Command.AttentionID, Revision: plan.Command.Revision,
	}
	if !taskMatchesBinding(&current.Task, binding, route, client.ID()) ||
		current.State != stateNeedsInput || !validStateAttention(current.Attention, current.ID, current.State) ||
		!sameOpenAttention(current.Attention, &expected) {
		return nil, nil
	}
	live, err := s.Store.BindingByThread(ctx, binding.Bot, binding.ChatID, binding.RootMessageID, binding.ThreadID)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !taskMatchesBinding(&current.Task, live, route, client.ID()) ||
		live.RootMessageID != binding.RootMessageID || live.ThreadID != binding.ThreadID ||
		live.RequesterOpenID != binding.RequesterOpenID {
		return nil, nil
	}
	return &current, nil
}

func sameOpenAttention(current, expected *daemonclient.Attention) bool {
	return expected != nil && validAttention(current, expected.TaskID, expected.Kind) &&
		current.ID == expected.ID && current.Revision == expected.Revision
}

// recoveryCommands accepts validated task detail. A nil message addresses
// configured merge approvers in a broadcast. Interactive command guards
// use the sender and message shape from the original request.
func recoveryCommands(route config.Route, binding *store.Binding, detail *daemonclient.TaskDetail, msg *Message) []string {
	if detail == nil {
		return nil
	}
	if requiresAttention(detail.State) && !validStateAttention(detail.Attention, detail.ID, detail.State) {
		return nil
	}
	if msg == nil && detail.State != stateReconcile {
		return nil
	}
	privileged := len(route.MergeApprovers) > 0
	if msg != nil {
		if msg.SenderOpenID == "" {
			return nil
		}
		privileged = !hasGuardDisqualifier(*msg) && isApprover(route, msg.SenderOpenID)
	}
	switch detail.State {
	case stateRunning, stateReviewing:
		return []string{"/steer <修改意见>"}
	case stateNeedsInput:
		return []string{"/reply <答复内容>"}
	case stateReadyMerge:
		commands := []string{"/reply <返工意见>"}
		if privileged && !isQuestionForm(msg.Text) && !approvalStale(*msg, detail.Attention) {
			commands = append(commands, "「批准」或 /approve")
		}
		return commands
	case stateReconcile:
		// Every suggestion needs known terminal run history: the controller
		// refuses recovery while a run is unsettled.
		if !privileged || !reconcileRunsSettled(*detail) {
			return nil
		}
		// Advertise the effect policy using the Feishu spelling for merge retry.
		effect := reconcile.Parse(detail.PendingEffect)
		var commands []string
		hasAttentionTime := !detail.Attention.CreatedAt.IsZero()
		if effect.Allows(reconcile.Resume) && (hasAttentionTime || !effect.Allows(reconcile.ResumeConfirm)) {
			switch effect.Kind {
			case reconcile.None:
				commands = append(commands, reconcile.ResumeCommand+" 继续暂停的阶段")
			case reconcile.Merge:
				commands = append(commands, reconcile.ResumeCommand+"（核对是否已合并）")
			case reconcile.VerifyMerge:
				commands = append(commands, reconcile.ResumeCommand+" 核对合并提交并完成交付")
			case reconcile.CloseIssue:
				commands = append(commands, reconcile.ResumeCommand+" 恢复源 Issue 关闭核对并完成交付")
			default:
				commands = append(commands, reconcile.ResumeCommand+"（核对远端状态，可安全继续时推进交付）")
			}
		}
		switch confirm := effect.ConfirmCommand(); confirm {
		case reconcile.ResolveCommand:
			if hasAttentionTime {
				commands = append(commands, reconcile.RetryMergeCommand+"（确认未合并并重试合并）")
			}
		case reconcile.ConfirmCommandText:
			// Revision equality gates only the delivery confirm: the daemon
			// binds that authorization to the live attention, so stale
			// attentions are never advised to confirm.
			if hasAttentionTime && detail.Attention.Revision == detail.Revision {
				commands = append(commands, "核实操作未完成且目标可用后，回复 "+confirm+" （原样回复该命令）明确授权恢复该操作")
			}
		}
		if effect.Allows(reconcile.Cancel) {
			commands = append(commands, reconcile.CancelCommand+" 取消任务")
		}
		return commands
	}
	// Confirmed external wait (issue #455): the only accepted command is
	// /cancel from an authorized sender — the same admins who run reconcile
	// cancels — and only when the daemon exposes the atomic episode guard
	// (the detail's external_wait_episode marker). /resume is deliberately
	// never offered: the wait recovers on its own, and ordinary replies
	// already mean retry-now.
	if detail.State == stateQueued && detail.ExternalWait != nil {
		if detail.ExternalWaitEpisode == nil || !privileged {
			return nil
		}
		return []string{"/cancel 取消任务"}
	}
	// Issue #478: a merged task carrying a partial-delivery record can
	// start the next round from the topic; every group member may send it
	// (the daemon gates the write on the exact state). A plain merged task
	// is terminal and accepts nothing.
	if detail.State == stateMerged && detail.PartialDelivery != nil {
		return []string{"/continue 开始下一轮"}
	}
	// queued / waiting_deps: Feishu cancellation is disabled in these
	// phases, so the guidance has no command menu.
	return nil
}

// reconcileRunsSettled reports whether the run history is known terminal:
// an explicit empty history settles, while absent, null or unknown statuses
// close advice.
func reconcileRunsSettled(detail daemonclient.TaskDetail) bool {
	if detail.Runs == nil {
		return false
	}
	for _, run := range detail.Runs {
		switch run.Status {
		case "done", "completed", "succeeded", "finished", "failed", "interrupted", "cancelled", "stopped", "aborted":
		default:
			return false
		}
	}
	return true
}

func recoveryNotice(text string, route config.Route, binding *store.Binding, detail *daemonclient.TaskDetail, msg *Message) string {
	if detail != nil && detail.State == stateReconcile {
		switch reconcile.Parse(detail.PendingEffect).Kind {
		case reconcile.VerifyMerge:
			text += " " + mergeVerificationHint
		case reconcile.CloseIssue:
			text += " PR 已合并，正在核对源 Issue 是否关闭。"
		case reconcile.Invalid:
			text += " 待确认的操作记录无效，请人工检查。"
		}
	}
	if detail != nil && detail.State == stateNeedsInput && validAttention(detail.Attention, detail.ID, kindReviewTakeover) {
		text += " " + reviewTakeoverVerdictInstructions
	}
	commands := recoveryCommands(route, binding, detail, msg)
	if len(commands) == 0 {
		return text
	}
	prefix := "当前可用指令："
	if msg == nil {
		prefix = "\n项目管理员可回复 "
	}
	return text + prefix + strings.Join(commands, "、") + "。"
}

const slashRejection = "该指令在当前阶段不可用或格式有误。"

func (s *Service) enqueueRecovery(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, detail *daemonclient.TaskDetail, text, tag string) error {
	return s.enqueueHint(ctx, binding, msg, recoveryNotice(text, route, binding, detail, &msg), tag)
}

var (
	recoveryEscape         = regexp.MustCompile("\\x1b\\[[0-?]*[ -/]*[@-~]")
	recoveryAuthorization  = regexp.MustCompile(`(?i)\b(?:bearer|basic)[\s:=]+[a-z0-9._~+/=-]+`)
	recoveryAssignment     = regexp.MustCompile(`(?i)\b(?:authorization|cookie|[a-z0-9_-]*(?:token|secret|password|passwd|api[_-]?key))["']?\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s,;&}]+)`)
	recoveryURLCredentials = regexp.MustCompile(`(?i)(://)[^\s/@]+:[^\s/@]+@`)
	recoveryRunAssignment  = regexp.MustCompile(`(?i)(\b(?:authorization\s*[:=]\s*)?(?:bearer|basic)[\s:=]+)(?:\[REDACTED\]|[a-z0-9._~+/=-]+)|` + recoveryAssignment.String())
	recoveryAPIKey         = regexp.MustCompile(`\b(?:sk-[a-zA-Z0-9_-]{16,}|AKIA[A-Z0-9]{16}|xox[a-z]-[A-Za-z0-9-]{8,}|AIza[A-Za-z0-9_-]{30,})\b`)
)

func (s *Service) redactConfiguredSecrets(text string) string {
	redact := func(secret string) {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	if s.Config != nil {
		for _, node := range s.Config.Daemons {
			redact(node.Token)
		}
		for _, bot := range s.Config.Bots {
			redact(bot.AppSecret)
		}
	}
	for _, name := range []string{"ZAI_API_KEY", "ZAI_CODING_CN_API_KEY"} {
		redact(os.Getenv(name))
	}
	return text
}

func (s *Service) redactConfiguredRecoverySecrets(text string) string {
	text = s.redactConfiguredSecrets(recoveryEscape.ReplaceAllString(text, ""))
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
}

// recoveryDiagnostic redacts credentials before flattening and bounding notices.
func (s *Service) recoveryDiagnostic(text string, budget int) string {
	return oneLine(redactRecoveryPatterns(s.redactConfiguredRecoverySecrets(text)), budget)
}

// redactRecoveryCredentials preserves whitespace for literal evidence.
func (s *Service) redactRecoveryCredentials(text string) string {
	return redactRecoveryPatterns(s.redactConfiguredSecrets(text))
}

func redactRecoveryPatterns(text string) string {
	text = recoveryURLCredentials.ReplaceAllString(text, "${1}[REDACTED]@")
	text = recoveryAuthorization.ReplaceAllString(text, "[REDACTED]")
	text = recoveryAssignment.ReplaceAllString(text, "[REDACTED]")
	text = recoveryAPIKey.ReplaceAllString(text, "[REDACTED]")
	return intake.SanitizeSecretsKeepLinks(text)
}

// recoveryRunSummary also masks short assignments while keeping the
// authorization scheme that the execution projection shows to operators.
func (s *Service) recoveryRunSummary(text string) string {
	text = s.redactConfiguredRecoverySecrets(text)
	text = recoveryRunAssignment.ReplaceAllString(text, "${1}[REDACTED]")
	text = recoveryAPIKey.ReplaceAllString(text, "[REDACTED]")
	return RedactCredentials(text)
}
