package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// This file implements the notification policy: which state transitions and
// attention prompts produce Feishu messages per notify mode (design §4).

// notifyKey builds the semantic outbox key for one notification.
// State + opaque attention id make resync replays collapse, while the same
// state with a fresh attention still notifies.
func notifyKey(issueKey, kind, ref string) string {
	if ref == "" {
		return outboxKey("notify", issueKey, kind)
	}
	return outboxKey("notify", issueKey, kind, ref)
}

// attentionKindSet is the closed set of attention kinds a notify key may
// carry; ordinary start/rework/merged notify keys never decode to an
// attention identity.
var attentionKindSet = map[string]bool{
	kindNeedsInput: true, kindReadyToMerge: true, kindReconcile: true, kindReviewTakeover: true,
}

// AttentionNoticeIdentity decodes the attention identity a notify outbox
// key encodes: notify:<issue key>:<kind>:<attention id>. It is the shared
// read-side of notifyKey: the attention receipt fence resolves a delivered
// message's receipt key through it, and only keys whose kind is an actual
// attention kind with a positive id decode successfully. Legacy
// notifications (start, rework, merged) and any foreign key shape yield
// ok=false, so they can never fence a reply.
func AttentionNoticeIdentity(key string) (issueKey, kind string, attentionID int64, ok bool) {
	parts := strings.Split(key, ":")
	if len(parts) != 4 || parts[0] != "notify" || !attentionKindSet[parts[2]] {
		return "", "", 0, false
	}
	issueKey, kind = parts[1], parts[2]
	id, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || id <= 0 {
		return "", "", 0, false
	}
	return issueKey, kind, id, true
}

// TaskMatchesBinding and RequiresAttention expose the shared
// binding/state validation to the app-level delivery workers: the notice
// freshness gate re-verifies a never-dispatched notice against the live
// task with exactly the fences the SSE notification path used when it
// composed the row (issue #440). ValidStateAttention stays internal: the
// gate must never cancel on a state/attention-kind pairing alone, because
// the daemon keeps the exact attention projected across transient
// queued/running windows — a non-waiting state only ever defers there.
func TaskMatchesBinding(task *daemonclient.Task, binding *store.Binding, route config.Route, node string) bool {
	return taskMatchesBinding(task, binding, route, node)
}

// RequiresAttention reports whether a task state must be paired with an
// open attention before notifying.
func RequiresAttention(state string) bool { return requiresAttention(state) }

// TaskStateTerminal reports whether a task state is a terminal lifecycle
// state: terminal tasks accept no further in-thread replies, so a projected
// attention can no longer make a notice actionable there.
func TaskStateTerminal(state string) bool { return state == stateMerged || state == stateCancelled }

// ValidStateAttention accepts the open attention kinds supported by a task
// state.
func ValidStateAttention(a *daemonclient.Attention, taskID, state string) bool {
	return validStateAttention(a, taskID, state)
}

// issueURL renders the GitHub issue link that must survive truncation.
func issueURL(task daemonclient.Task) string {
	return "https://github.com/" + task.Repo + "/issues/" + strconv.Itoa(task.IssueNumber)
}

// requiresAttention reports whether a task state must be paired with an open
// attention before notifying.
func requiresAttention(state string) bool {
	return state == stateNeedsInput || state == stateReadyMerge || state == stateReconcile
}

// attentionKindFor returns the ordinary attention kind for a task state.
func attentionKindFor(state string) string {
	switch state {
	case stateNeedsInput:
		return kindNeedsInput
	case stateReadyMerge:
		return kindReadyToMerge
	case stateReconcile:
		return kindReconcile
	default:
		return ""
	}
}

// startCandidates are detached external task states that warrant creating a
// topic immediately; earlier states are silent until they reach one. Quiet
// routes suppress the start ping, so they only open a topic when a
// notification is due regardless of mode.
func startCandidates(state string) bool {
	switch state {
	case stateNeedsInput, stateReadyMerge, stateReconcile, stateMerged:
		return true
	}
	return false
}

// startCandidatesFor applies the mode gate on top: compact and verbose also
// create topics (with the short start message) once work begins.
func startCandidatesFor(mode, state string) bool {
	if startCandidates(state) {
		return true
	}
	if mode == config.NotifyQuiet {
		return false
	}
	return state == stateRunning || state == stateReviewing
}

// isStartTransition reports whether prev->next is the first entry into
// running/reviewing (the “start” notification of the matrix). A merged task
// re-enters them only through a continued round, whose brief queued frame a
// restart or resync can miss; that entry is a start too.
func isStartTransition(prev, next string) bool {
	if next != stateRunning && next != stateReviewing {
		return false
	}
	switch prev {
	case "", stateWaitingDeps, stateQueued, stateMerged:
		return true
	}
	return false
}

// isReworkTransition detects an independent-review rejection: the real
// Daemon goes reviewing -> running with an incremented review_rounds.
func isReworkTransition(prev, next string) bool {
	return prev == stateReviewing && next == stateRunning
}

// notifyTaskEvent applies the notification matrix to one bound task event.
// It records the canonical last state (baseline) even when no message is
// queued, so resync snapshots never replay suppressed states. autoResumed
// (issue #455) marks an admission out of a parked external wait: the start
// ping stays silent because the resumed card already announced it.
func (s *Service) notifyTaskEvent(ctx context.Context, route config.Route, binding *store.Binding,
	task daemonclient.Task, client *daemonclient.Client, autoResumed bool) error {
	var (
		item  store.Outbox
		empty bool
	)
	switch {
	case isStartTransition(binding.LastNotifiedState, task.State) && !autoResumed:
		if route.NotifyMode != config.NotifyQuiet {
			item = s.startOutbox(binding, task)
		} else {
			empty = true
		}
	case requiresAttention(task.State):
		return s.notifyAttentionState(ctx, route, binding, task, client)
	case task.State == stateMerged:
		// Deliverable confirmation in every mode (design §4).
		item = s.mergedOutbox(binding, task)
	case isReworkTransition(binding.LastNotifiedState, task.State) && route.NotifyMode == config.NotifyVerbose && task.ReviewRounds > 0:
		item = s.reworkOutbox(binding, task)
	default:
		// queued/waiting_deps/merging/rework in quiet+compact/cancelled and
		// same-state replays: baseline only.
		empty = true
	}
	if empty {
		return s.Store.RecordNotification(ctx, binding.IssueKey, task.State, 0, store.Outbox{})
	}
	return s.Store.RecordNotification(ctx, binding.IssueKey, task.State, 0, item)
}

// notifyAttentionState reads the task detail for the *current* open
// attention and notifies per matrix. Stale attention payloads never attach
// a wrong prompt: only a kind-matching open attention is used.
func (s *Service) notifyAttentionState(ctx context.Context, route config.Route, binding *store.Binding,
	task daemonclient.Task, client *daemonclient.Client) error {
	detail, err := client.Task(ctx, task.ID)
	if err != nil {
		return err
	}
	if !taskMatchesBinding(&detail.Task, binding, route, client.ID()) ||
		!sameTask(&detail.Task, &task) || detail.Revision < task.Revision {
		// Task moved on in between; the next event will re-evaluate.
		return nil
	}
	if detail.State != task.State {
		// The event is stale relative to the fresh live state: skip instead
		// of recording the fresh state as delivered without enqueueing it.
		s.logger().Info("stale attention-state event skipped; fresh state differs",
			"issue_key", binding.IssueKey, "event_state", task.State, "live_state", detail.State)
		return nil
	}
	return s.recordAttentionNotification(ctx, binding, detail)
}

func (s *Service) recordAttentionNotification(ctx context.Context, binding *store.Binding, detail daemonclient.TaskDetail) error {
	if !validStateAttention(detail.Attention, detail.ID, detail.State) {
		// Attention already resolved (raced event): record baseline only.
		return s.Store.RecordNotification(ctx, binding.IssueKey, detail.State, 0, store.Outbox{})
	}
	item := s.attentionOutbox(binding, detail, *detail.Attention)
	return s.Store.RecordNotification(ctx, binding.IssueKey, detail.State, detail.Attention.ID, item)
}

// continueRoundNumber reports which round a task with delivery history is
// entering (issue #478): the finished rounds plus one, per the daemon
// contract. 0 means no history — the first round, whose notices stay
// byte-identical to the default behaviour.
func continueRoundNumber(task daemonclient.Task) int {
	if len(task.DeliveryHistory) == 0 {
		return 0
	}
	return len(task.DeliveryHistory) + 1
}

// deliveryHistoryPRSummary renders the earlier rounds' merged PRs as
// "#12、#34" for the continued-round notices; empty when the history
// carries no PR numbers.
func deliveryHistoryPRSummary(task daemonclient.Task) string {
	numbers := make([]string, 0, len(task.DeliveryHistory))
	for _, record := range task.DeliveryHistory {
		if record.PRNumber > 0 {
			numbers = append(numbers, "#"+strconv.Itoa(record.PRNumber))
		}
	}
	return strings.Join(numbers, "、")
}

// roundScopedRef builds a notification key ref that keeps first-round keys
// unchanged and gives a continued round (issue #478) its own key space —
// otherwise the round-once lifecycle keys (start, merged, rework) would
// collide with round one's delivered rows and the continued round's notices
// would be silently dropped. rest discriminates within one round.
func roundScopedRef(task daemonclient.Task, rest ...string) string {
	parts := rest
	if len(task.DeliveryHistory) > 0 {
		parts = append([]string{fmt.Sprintf("r%d", len(task.DeliveryHistory)+1)}, rest...)
	}
	return strings.Join(parts, ":")
}

// startOutbox is the short start message with the issue link. A continued
// round (issue #478) names the round number and the earlier rounds' PRs, so
// a reader of the topic can tell it apart from a duplicate task.
func (s *Service) startOutbox(binding *store.Binding, task daemonclient.Task) store.Outbox {
	body := fmt.Sprintf("🚀 已开始处理 #%d：%s", task.IssueNumber, oneLine(task.Title, 120))
	if round := continueRoundNumber(task); round > 0 {
		body = fmt.Sprintf("🚀 已开始处理 #%d（第 %d 轮）：%s", task.IssueNumber, round, oneLine(task.Title, 120))
		if prs := deliveryHistoryPRSummary(task); prs != "" {
			body += "\n此前各轮 PR：" + prs + "。"
		}
	}
	if branch := s.taskBranchHighlight(task); branch != "" {
		body += "\n" + branch
	}
	return s.notification(binding, task, notifyKey(task.IssueKey, "start", roundScopedRef(task)),
		composeOutbound(body, issueURL(task), nil))
}

// reworkOutbox is the verbose-only auto-review rejection summary.
func (s *Service) reworkOutbox(binding *store.Binding, task daemonclient.Task) store.Outbox {
	body := fmt.Sprintf("🔄 独立审查第 %d 轮未通过，已自动打回继续修复。", task.ReviewRounds)
	return s.notification(binding, task, notifyKey(task.IssueKey, "rework", roundScopedRef(task, strconv.Itoa(task.ReviewRounds))),
		composeOutbound(body, issueURL(task), nil))
}

// mergedOutbox is the delivery confirmation (all modes). A task carrying a
// partial-delivery record (issue #478) gets its own wording: the PR merged,
// the source Issue stays open, the remaining work is listed in the PR
// description and /continue can start the next round — never that the
// requirement is finished.
func (s *Service) mergedOutbox(binding *store.Binding, task daemonclient.Task) store.Outbox {
	link := task.PRURL
	if link == "" {
		link = issueURL(task)
	}
	body := "🎉 已合并交付，本次需求完成。"
	if task.PartialDelivery != nil {
		body = "✅ PR 已合并，本轮为部分交付：源 Issue 保持打开，剩余事项见 PR 描述；如需开始下一轮，请回复 /continue。"
	}
	return s.notification(binding, task, notifyKey(task.IssueKey, "merged", roundScopedRef(task)),
		composeOutbound(body, link, nil))
}

const (
	reviewTakeoverIntro               = "独立审查暂停，等待人工接手。"
	reviewTakeoverVerdictInstructions = "有权限的人员请在 Web Console 提交结构化独立审查结论。"
	reviewTakeoverPromptSuffix        = " Submit an independent verdict in the Web Console or reply to the Lead."
)

const needsInputIntro = "任务想跟你确认几个问题："

// Keep in sync with the daemon HITL ready_to_merge prompt's first-line prefix.
const protectedPathsApprovalPrefix = "保护路径审批 · "

// Review-pause display copy (issue #300): a daemon-generated review pause
// replaces the generic needs_input intro with a phase-specific trusted
// intro and names the one in-thread recovery action valid for the phase.
const (
	reviewWaitIntro              = "审查遇到需要人工处理的阻断："
	reviewRoundLimitIntro        = "达到配置的审查轮次上限："
	reviewWaitInstructions       = "处理完成后直接回复本话题即可继续审查。"
	reviewRoundLimitInstructions = "请在本话题回复处理意见，任务将按答复继续开发。"
)

// attentionOutbox stores both the card and its plain-text fallback in one row.
func (s *Service) attentionOutbox(binding *store.Binding,
	detail daemonclient.TaskDetail, attention daemonclient.Attention) store.Outbox {
	// Bound replies and external roots both carry the destination bot and
	// chat in the binding. Resolve its current route before selecting mentions.
	var route config.Route
	var scoped bool
	if s.Config != nil {
		route, scoped = s.Config.Route(binding.Bot, binding.ChatID)
		scoped = scoped && taskMatchesBinding(&detail.Task, binding, route, binding.DaemonNodeID)
	}
	var prefix, instructions string
	var mentions []string
	if scoped {
		mentions = attentionMentions(attention.Kind, binding.RequesterOpenID, route.MergeApprovers)
	}
	var core, appendix, policyReason string
	// cardPhase is the display phase stored with the card: the attention
	// kind by default, upgraded only for a daemon-generated review pause.
	// Routing, mentions and the outbox key stay keyed on the kind.
	cardPhase := attention.Kind
	reviewPause := false
	switch attention.Kind {
	case kindReviewTakeover:
		cardPhase = feishu.PhaseReviewWait
		prefix = reviewTakeoverIntro
		instructions = reviewTakeoverVerdictInstructions + " 可在本话题直接回复或使用 /reply 将意见转达给 Lead。"
		reason := strings.TrimSuffix(strings.TrimSpace(attention.PromptText), reviewTakeoverPromptSuffix)
		core = reconcileDiagnostic(s.recoveryDiagnostic(reason, recoveryCauseBudget))
		if core == "" {
			core = "暂无可用的审查暂停原因。"
		}
	case kindNeedsInput:
		if phase, body := detectReviewPause(attention.PromptText); phase == feishu.PhaseReviewWait || phase == feishu.PhaseReviewRoundLimit {
			// Review pause: phase-specific trusted intro plus the single
			// valid in-thread recovery action; the layers return the
			// body-only core and the evidence appendix.
			switch phase {
			case feishu.PhaseReviewWait:
				prefix, instructions = reviewWaitIntro, reviewWaitInstructions
			case feishu.PhaseReviewRoundLimit:
				prefix, instructions = reviewRoundLimitIntro, reviewRoundLimitInstructions
			}
			core, appendix = s.reviewNeedsInputLayers(detail.ReviewReport, attention.PromptText, phase, body)
			if core == "" {
				core = "审查结论未提供可用的明细。"
			}
			cardPhase, reviewPause = phase, true
		} else {
			prefix = needsInputIntro
			instructions = "请在此话题回复。"
			core, appendix = splitAttentionAppendix(attention.PromptText)
		}
	case kindReadyToMerge:
		// A partial delivery asks the approver to merge a round that leaves
		// the source Issue open, and the report below covers only the
		// delivered scope: the intro says so before anything else.
		intro := mergeReadyIntro
		if detail.PartialDelivery != nil {
			intro = mergeReadyPartialIntro(detail.IssueNumber, detail.PartialDelivery.Deferred)
		}
		prefix = intro + "\n" + mergeReadySummary
		target := s.protectedApprovalTarget(attention)
		var highlight string
		if scoped {
			highlight = s.taskBranchHighlight(detail.Task)
		}
		var branchLine string
		switch {
		case target != "":
			label := "⚠️ 受保护分支"
			if highlight != "" && target == s.recoveryDiagnostic(string(detail.EffectiveBaseBranch), branchDisplayBudget) {
				label += "（非默认目标）"
			}
			branchLine = label + "：`" + protectedPathEscapes.Replace(target) + "`"
		case highlight != "":
			label, branch, _ := strings.Cut(highlight, "：")
			branchLine = label + "：`" + protectedPathEscapes.Replace(branch) + "`"
		}
		if branchLine != "" {
			prefix = intro + "\n" + branchLine + "\n" + mergeReadySummary
		}
		// Reuse the scoped, valid approver mention audience: the approval
		// prefix rides only with at least one valid configured approver,
		// while the shared rework sentence stays on every route.
		instructions = mergeReadyRework
		if len(mentions) > 0 {
			approval := mergeReadyApprovalPrefix
			if target != "" {
				approval = "仅项目管理员/合并审批人可单独回复/approve 或 /merge，批准将改动合入上述受保护分支；"
			}
			instructions = approval + instructions
		}
		core, appendix = reviewApprovalLayers(detail.ReviewReport)
		line, _, _ := strings.Cut(attention.PromptText, "\n")
		if reason, ok := strings.CutPrefix(line, protectedPathsApprovalPrefix); ok {
			if strings.HasPrefix(reason, "命中受保护路径") && attention.ProtectedPaths == nil {
				legacy := protectedPathEscapes.Replace(s.redactRecoveryCredentials(reason))
				// A legacy match line may already have been clipped before storage.
				policyReason = feishu.AttentionMarkdown(protectedPathsApprovalPrefix+legacy, 540) + "\n历史审批的路径列表可能不完整。"
			} else if attention.ProtectedPaths == nil {
				safe := s.recoveryDiagnostic(reason, 512)
				if safe != "" {
					policyReason = feishu.AttentionMarkdown(protectedPathsApprovalPrefix+safe, 540)
				}
			}
		}
	case kindReconcile:
		prefix = "⚠️ 任务执行异常，进入人工核对阶段：" + reconcileStageNote(detail.PendingEffect)
		// Split before redacting and flattening the diagnostic, so each block
		// stays bounded and the appendix heading can still be recognized.
		diagnosticLayers := func(reason string) (string, string) {
			main, evidence := splitAttentionAppendix(reconcile.Diagnostic(strings.TrimSpace(reason)))
			return reconcileDiagnostic(s.recoveryDiagnostic(main, reconcileCauseBudget)),
				reconcileDiagnostic(s.recoveryDiagnostic(evidence, reconcileCauseBudget))
		}
		core, appendix = diagnosticLayers(detail.ReconcileReason)
		if core == "" && appendix == "" {
			core, appendix = diagnosticLayers(attention.PromptText)
		}
		if scoped && sameOpenAttention(detail.Attention, &attention) {
			instructions = recoveryNotice("", route, binding, &detail, nil)
		}
	}
	coreLimit := feishu.AttentionCoreRunes
	var policyBlock string
	if policyReason != "" {
		// The policy line is literal even when a Git filename contains markup.
		policyBlock = "\n\n```\n" + policyReason + "\n```"
		coreLimit -= len([]rune(policyBlock))
	}
	if reviewPause {
		core = boundReviewPauseCore(prefix, core)
		appendix = dedupeReviewAppendix(core, appendix)
	} else {
		core = feishu.AttentionMarkdown(core, coreLimit)
	}
	appendix = feishu.AttentionMarkdown(appendix, feishu.AttentionAppendixRunes)

	link := detail.PRURL
	if feishu.AttentionLinkKind(link) != "PR" {
		link = issueURL(detail.Task)
		if feishu.AttentionLinkKind(link) != "Issue" {
			link = ""
		}
	}

	if attention.Kind == kindReadyToMerge && attention.ProtectedPaths != nil && attention.ProtectedPaths.Total > 0 {
		payload := s.protectedApprovalPayload(attention, prefix, core, appendix, strings.TrimSpace(instructions), link, mentions)
		return s.notification(binding, detail.Task, notifyKey(detail.IssueKey, attention.Kind, strconv.FormatInt(attention.ID, 10)), payload)
	}

	body, cardCore := prefix, prefix+policyBlock
	if policyReason != "" {
		body += "\n" + policyReason
	}
	if core != "" {
		cardCore += "\n\n" + core
		if attention.Kind == kindReconcile {
			body += core
		} else {
			body += "\n" + core
		}
	}
	if instructions != "" {
		if attention.Kind == kindReconcile {
			body += instructions
		} else {
			body += "\n" + instructions
		}
	}
	payload := composeOutbound(body, link, mentions)
	// Issue #440: new human-attention notifications deliver as one
	// actionable text message in the original topic — the intro, the
	// concrete reason, the phase-valid instructions, the authorized native
	// mentions and the PR/Issue link footer already live in the composed
	// body. The card snapshot stays in the payload as the durable journal
	// anchor the attention delivery checkpoint and the restart parking
	// guard both require, but fresh rows start at AttentionTextPending, so
	// deliverAttention posts the text directly and never attempts the card
	// first. Legacy rows already persisted at AttentionCardPending keep
	// their exact card-first behavior, fallback text and reconciliation.
	payload.AttentionDelivery = store.AttentionTextPending
	payload.AttentionCard = &store.AttentionCard{
		Phase: cardPhase, Core: cardCore, Appendix: appendix,
		Instructions: strings.TrimSpace(instructions), Link: link,
	}
	return s.notification(binding, detail.Task, notifyKey(detail.IssueKey, attention.Kind, strconv.FormatInt(attention.ID, 10)), payload)
}

var (
	attentionAppendixHeading = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(?:B\.[ \t]*)?技术证据附录(?:[ \t]+#+)?[ \t]*$`)
	attentionCodeFence       = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
)

func attentionFenceAfterLine(fence, line string) string {
	marker := attentionCodeFence.FindStringSubmatch(line)
	if marker == nil {
		return fence
	}
	if fence != "" {
		// The closer uses the same character, at least as many markers,
		// and no trailing content.
		if strings.HasPrefix(marker[1], fence) && strings.Trim(marker[2], " \t") == "" {
			return ""
		}
		return fence
	}
	// Backtick info strings cannot contain backticks.
	if marker[1][0] == '~' || !strings.ContainsRune(marker[2], '`') {
		return marker[1]
	}
	return ""
}

func splitAttentionAppendix(text string) (core, appendix string) {
	var fence string
	rest := text
	for rest != "" {
		line, next, _ := strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		if fence == "" && attentionAppendixHeading.MatchString(line) {
			return strings.TrimSpace(text[:len(text)-len(rest)]), strings.TrimSpace(next)
		}
		fence = attentionFenceAfterLine(fence, line)
		rest = next
	}
	return strings.TrimSpace(text), ""
}

var (
	legacyReconcileInstruction = regexp.MustCompile(`(?:^|\s+)(?:If the merge did not land, use resolve_unmerged\.|If the remote write did not happen, use resume\.)$`)
	reconcileDiagnosticToken   = regexp.MustCompile(`(?i)https?://[^\s<>"']+|[a-z0-9_./-]+`)
)

// The daemon historically appends recovery instructions to ReconcileReason.
// Strip those suffixes and neutralize standalone commands embedded in other
// diagnostics. Match path-like tokens whole so URLs and refs stay intact.
func reconcileDiagnostic(reason string) string {
	reason = legacyReconcileInstruction.ReplaceAllString(strings.TrimRightFunc(reason, unicode.IsSpace), "")
	return reconcileDiagnosticToken.ReplaceAllStringFunc(reason, func(token string) string {
		word := strings.ToLower(strings.TrimRight(token, "."))
		if knownSlashCommands[word] {
			return "／" + token[1:]
		}
		switch word {
		case "retry-merge", "resolve-unmerged":
			return strings.Replace(token, "-", "‑", 1)
		case "resolve_unmerged":
			return strings.Replace(token, "_", "＿", 1)
		default:
			return token
		}
	})
}

// reconcileStageNote annotates the paused stage for known journaled
// operations so both channels name the same stage; unknown records stay
// unannotated. The known-merged phases recover inside the daemon's merging
// phase, so they carry the same stage note as a recorded merge.
func reconcileStageNote(pendingEffect string) string {
	switch reconcile.Parse(pendingEffect).Kind {
	case reconcile.Push, reconcile.CreatePR, reconcile.UpdatePRBody, reconcile.UpdateGitHubMetadata:
		return "（开发执行阶段）"
	case reconcile.Merge, reconcile.VerifyMerge, reconcile.CloseIssue:
		return "（合并交付阶段）"
	}
	return ""
}

const (
	mergeReadyIntro   = "✅ 任务已完成，等待合并审批。"
	mergeReadySummary = "改动摘要："
	mergeReadyHeader  = mergeReadyIntro + "\n" + mergeReadySummary
	// mergeReadyRework is the shared, always-available rework sentence for
	// every route; mergeReadyApprovalPrefix is prepended only when the
	// scoped route carries at least one valid configured approver (the
	// audience mentioned natively) and names who may approve and by which
	// standalone command. Degraded scopes therefore omit every approval
	// command.
	mergeReadyApprovalPrefix = "仅项目管理员/合并审批人可单独回复/approve 或 /merge 批准合并；"
	// mergeReadyPartialIntroHead opens the approval notice of a partial
	// delivery; the Issue number and the agreed deferred evidence follow it.
	mergeReadyPartialIntroHead = "✅ 本轮按部分交付完成，等待合并审批：合并后不关闭来源 Issue #"
	mergeReadyPartialDeferred  = "人已同意本轮不要求的验收证据："
	mergeReadyRework           = "直接回复修改意见（或 /reply 意见）会打回返工。"
	emptyReviewSummary         = "（审查报告为空）"
)

// mergeReadyPartialIntro is the approval intro of a partial delivery: the
// merge leaves the source Issue open, and the acceptance work this round
// does not deliver is listed in the PR description. The evidence the human
// agreed not to require is named, because the report below will not ask
// for it.
func mergeReadyPartialIntro(issueNumber int, deferred []string) string {
	intro := fmt.Sprintf("%s%d，本轮未交付的验收事项见 PR 描述。", mergeReadyPartialIntroHead, issueNumber)
	if len(deferred) > 0 {
		intro += mergeReadyPartialDeferred + strings.Join(deferred, "、") + "。"
	}
	return intro
}

// reviewContentField is one review report content field decoded tolerantly:
// a wrong-typed member never fails the surrounding object nor hides a valid
// sibling, while a string (or null, a no-op per plain Go string semantics)
// marks the field as usable content even when blank.
type reviewContentField struct {
	text   string
	usable bool
}

// UnmarshalJSON ignores wrong-typed members without touching any string
// decoded earlier, so the last accepted string still wins for the field.
func (f *reviewContentField) UnmarshalJSON(raw []byte) error {
	if err := json.Unmarshal(raw, &f.text); err != nil {
		return nil // wrong type isolated; earlier string content, if any, wins
	}
	f.usable = true
	return nil
}

// emptyObjectLiteral reports whether candidate is an empty JSON object:
// only whitespace inside and around the braces (the fence unwrap may leave
// newlines around the inner body), e.g. {} or { }.
func emptyObjectLiteral(candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	if !strings.HasPrefix(candidate, "{") || !strings.HasSuffix(candidate, "}") {
		return false
	}
	return strings.TrimSpace(candidate[1:len(candidate)-1]) == ""
}

// notification wraps an outbound payload into the routing outbox item for a
// bound thread.
func (s *Service) notification(binding *store.Binding, task daemonclient.Task, key string, payload store.OutboundPayload) store.Outbox {
	encoded, err := encodePayload(payload)
	if err != nil {
		// composeOutbound output is always encodable; kept defensive.
		encoded = []byte("{}")
	}
	return store.Outbox{
		Key:           key,
		Bot:           binding.Bot,
		ChatID:        binding.ChatID,
		ThreadID:      binding.ThreadID,
		RootMessageID: binding.RootMessageID,
		IssueKey:      task.IssueKey,
		Payload:       encoded,
	}
}

// mentionList returns the non-empty mention ids for the formatter.
func mentionList(ids ...string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func attentionMentions(kind, requester string, approvers []string) []string {
	switch kind {
	case kindNeedsInput, kindReviewTakeover, kindReconcile:
		if ids := feishu.ValidMentionOpenIDs([]string{requester}); len(ids) != 0 {
			return ids
		}
	case kindReadyToMerge:
	default:
		return nil
	}
	return feishu.ValidMentionOpenIDs(approvers)
}

// decodeEventPayload strictly decodes a typed SSE payload; malformed frames
// are reported as errors so the caller can log-and-skip without crashing.
func decodeEventPayload(data json.RawMessage, out any) error {
	if len(data) == 0 {
		return fmt.Errorf("bridge: empty event payload")
	}
	return json.Unmarshal(data, out)
}
