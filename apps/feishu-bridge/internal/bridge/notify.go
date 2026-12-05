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

// issueURL renders the GitHub issue link that must survive truncation.
func issueURL(task daemonclient.Task) string {
	return "https://github.com/" + task.Repo + "/issues/" + strconv.Itoa(task.IssueNumber)
}

// requiresAttention reports whether a task state must be paired with an open
// attention before notifying.
func requiresAttention(state string) bool {
	return state == stateNeedsInput || state == stateReadyMerge || state == stateReconcile
}

// attentionKindFor maps a task state to its expected open attention kind.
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
// running/reviewing (the “start” notification of the matrix).
func isStartTransition(prev, next string) bool {
	if next != stateRunning && next != stateReviewing {
		return false
	}
	switch prev {
	case "", stateWaitingDeps, stateQueued:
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
// queued, so resync snapshots never replay suppressed states.
func (s *Service) notifyTaskEvent(ctx context.Context, route config.Route, binding *store.Binding,
	task daemonclient.Task, client *daemonclient.Client) error {
	var (
		item  store.Outbox
		empty bool
	)
	switch {
	case isStartTransition(binding.LastNotifiedState, task.State):
		if route.NotifyMode != config.NotifyQuiet {
			item = s.startOutbox(binding, task)
		} else {
			empty = true
		}
	case requiresAttention(task.State):
		return s.notifyAttentionState(ctx, binding, task, client)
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
func (s *Service) notifyAttentionState(ctx context.Context, binding *store.Binding,
	task daemonclient.Task, client *daemonclient.Client) error {
	detail, err := client.Task(ctx, task.ID)
	if err != nil {
		return err
	}
	if detail.ID != task.ID || detail.IssueKey != task.IssueKey {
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
	if !validAttention(detail.Attention, detail.ID, attentionKindFor(detail.State)) {
		// Attention already resolved (raced event): record baseline only.
		return s.Store.RecordNotification(ctx, binding.IssueKey, detail.State, 0, store.Outbox{})
	}
	item := s.attentionOutbox(binding, detail, *detail.Attention)
	return s.Store.RecordNotification(ctx, binding.IssueKey, detail.State, detail.Attention.ID, item)
}

// startOutbox is the short start message with the issue link.
func (s *Service) startOutbox(binding *store.Binding, task daemonclient.Task) store.Outbox {
	body := fmt.Sprintf("🚀 已开始处理 #%d：%s", task.IssueNumber, oneLine(task.Title, 120))
	return s.notification(binding, task, notifyKey(task.IssueKey, "start", ""),
		composeOutbound(body, issueURL(task), nil))
}

// reworkOutbox is the verbose-only auto-review rejection summary.
func (s *Service) reworkOutbox(binding *store.Binding, task daemonclient.Task) store.Outbox {
	body := fmt.Sprintf("🔄 独立审查第 %d 轮未通过，已自动打回继续修复。", task.ReviewRounds)
	return s.notification(binding, task, notifyKey(task.IssueKey, "rework", strconv.Itoa(task.ReviewRounds)),
		composeOutbound(body, issueURL(task), nil))
}

// mergedOutbox is the one-line delivery confirmation (all modes).
func (s *Service) mergedOutbox(binding *store.Binding, task daemonclient.Task) store.Outbox {
	link := task.PRURL
	if link == "" {
		link = issueURL(task)
	}
	return s.notification(binding, task, notifyKey(task.IssueKey, "merged", ""),
		composeOutbound("🎉 已合并交付，本次需求完成。", link, nil))
}

// attentionOutbox stores both the card and its plain-text fallback in one row.
func (s *Service) attentionOutbox(binding *store.Binding,
	detail daemonclient.TaskDetail, attention daemonclient.Attention) store.Outbox {
	var content, prefix, instructions, contentLabel string
	var mentions []string
	switch attention.Kind {
	case kindNeedsInput:
		mentions = mentionList(binding.RequesterOpenID)
		prefix = "任务想跟你确认几个问题："
		instructions = "请在此话题回复。"
		content = attention.PromptText
	case kindReadyToMerge:
		prefix = mergeReadyHeader
		instructions = mergeReadyPrompt
		content = mergeReviewSummary(detail.ReviewReport)
	case kindReconcile:
		mentions = mentionList(binding.RequesterOpenID)
		prefix = "⚠️ 任务执行异常，需要人工核对" + reconcileStageNote(detail.PendingEffect)
		instructions = reconcileReplyInstructions(detail.PendingEffect)
		reason := reconcileDiagnostic(detail.ReconcileReason)
		if reason == "" {
			reason = reconcileDiagnostic(attention.PromptText)
		}
		if reason != "" {
			content, contentLabel = reason, "原因："
		}
	}

	core, appendix := splitAttentionAppendix(content)
	core = feishu.AttentionMarkdown(core, feishu.AttentionCoreRunes)
	appendix = feishu.AttentionMarkdown(appendix, feishu.AttentionAppendixRunes)

	link := detail.PRURL
	if feishu.AttentionLinkKind(link) != "PR" {
		link = issueURL(detail.Task)
		if feishu.AttentionLinkKind(link) != "Issue" {
			link = ""
		}
	}

	body := prefix
	if attention.Kind == kindReconcile {
		body += "\n" + instructions
	}
	if core != "" {
		body += "\n" + contentLabel + core
	}
	if attention.Kind != kindReconcile && instructions != "" {
		body += "\n" + instructions
	}

	cardCore := prefix
	if core != "" {
		if contentLabel != "" {
			cardCore += "\n\n" + contentLabel
		}
		cardCore += "\n\n" + core
	}
	payload := composeOutbound(body, link, mentions)
	payload.AttentionCard = &store.AttentionCard{
		Phase: attention.Kind, Core: cardCore, Appendix: appendix,
		Instructions: instructions, Link: link,
	}
	return s.notification(binding, detail.Task, notifyKey(detail.IssueKey, attention.Kind, strconv.FormatInt(attention.ID, 10)), payload)
}

var (
	attentionAppendixHeading = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(?:B\.[ \t]*)?技术证据附录(?:[ \t]+#+)?[ \t]*$`)
	attentionCodeFence       = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
)

func splitAttentionAppendix(text string) (core, appendix string) {
	var fence string
	rest := text
	for rest != "" {
		line, next, _ := strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		marker := attentionCodeFence.FindStringSubmatch(line)
		switch {
		case fence != "":
			// A closing fence must use the opener's character, have at
			// least as many markers, and have only trailing whitespace.
			if marker != nil && strings.HasPrefix(marker[1], fence) && strings.Trim(marker[2], " \t") == "" {
				fence = ""
			}
		case marker != nil:
			// Backtick info strings cannot contain backticks.
			if marker[1][0] == '~' || !strings.ContainsRune(marker[2], '`') {
				fence = marker[1]
			}
		case attentionAppendixHeading.MatchString(line):
			return strings.TrimSpace(text[:len(text)-len(rest)]), strings.TrimSpace(next)
		}
		rest = next
	}
	return strings.TrimSpace(text), ""
}

var (
	legacyReconcileInstruction = regexp.MustCompile(`(?:^|\s+)(?:If the merge did not land, use resolve_unmerged\.|If the remote write did not happen, use resume\.)$`)
	reconcileDiagnosticToken   = regexp.MustCompile(`(?i)https?://[^\s<>"']+|[\pL\pN_./-]+`)
)

// The daemon historically appends recovery instructions to ReconcileReason.
// Strip those suffixes and neutralize standalone commands embedded in other
// diagnostics. Match path-like tokens whole so URLs and refs stay intact.
func reconcileDiagnostic(reason string) string {
	reason = legacyReconcileInstruction.ReplaceAllString(strings.TrimRightFunc(reason, unicode.IsSpace), "")
	return reconcileDiagnosticToken.ReplaceAllStringFunc(reason, func(token string) string {
		switch strings.ToLower(strings.TrimRight(token, ".")) {
		case "/resume", "/cancel", "/retry-merge", "/resolve-unmerged", "/resolve_unmerged":
			return "／" + token[1:]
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
	case reconcile.Push, reconcile.CreatePR, reconcile.UpdatePRBody:
		return "（开发执行阶段）"
	case reconcile.Merge, reconcile.VerifyMerge, reconcile.CloseIssue:
		return "（合并交付阶段）"
	}
	return ""
}

// reconcileReplyInstructions shows the canonical commands for each pending
// operation. For merge, /resume checks the result and /retry-merge authorizes
// another attempt. Delivery recovery can proceed after the daemon verifies
// remote state. Historical spellings remain available to the reply handler.
func reconcileReplyInstructions(pendingEffect string) string {
	effect := reconcile.Parse(pendingEffect)
	if effect.Allows(reconcile.ResolveUnmerged) {
		return "管理员可回复 /resume（核对是否已合并）、/retry-merge（确认未合并并重试合并）或 /cancel。"
	}
	switch effect.Kind {
	case reconcile.Push, reconcile.CreatePR, reconcile.UpdatePRBody, reconcile.None:
		return "管理员可回复 /resume（核对远端状态，可安全继续时推进交付）或 /cancel。"
	case reconcile.VerifyMerge:
		return mergeVerificationHint + "核对上一次运行后，管理员可回复 /resume 完成合并提交核对并完成交付，或回复 /cancel 取消任务。"
	case reconcile.CloseIssue:
		return "PR 已合并，正在核对源 Issue 是否关闭。核对上一次运行后，管理员可回复 /resume 核对并完成源 Issue 关闭，或回复 /cancel 取消任务。"
	default:
		return "待确认的操作记录无效，请人工检查。核对上一次运行后，管理员可回复 /cancel 取消任务。"
	}
}

const (
	mergeReadyHeader   = "✅ 任务已完成，等待合并审批。\n改动摘要："
	mergeReadyPrompt   = "回复「批准」即可合并；直接回复修改意见会打回返工。\n（也可回复 /approve）"
	emptyReviewSummary = "（审查报告为空）"
)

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

// reviewContent projects the readable content fields of a review report for
// tagged-struct decoding with daemon review.Parse matching semantics.
type reviewContent struct {
	DecisionBrief reviewContentField `json:"decisionBrief"`
	Summary       reviewContentField `json:"summary"`
}

// mergeReviewSummary renders detail.ReviewReport as a human-readable merge
// summary. A complete Markdown JSON envelope (the
// ```json code block form accepted by the daemon review protocol) is
// unwrapped before parsing. Structured Review JSON shows decisionBrief (then
// summary) with real newlines, matching the daemon review.Parse tagged
// struct field semantics: keys fold case-insensitively (Unicode-aware, e.g.
// "Summary" or "ſummary" match "summary") with exact keys preferred, the
// last matching string in input order wins for a field, and null never
// clears a string already decoded into the same field. Historical plain
// text, malformed JSON, partial or unexpected JSON (including null), and
// valid objects without a recognized review shape render the trimmed
// original; review-shaped reports with empty content render a readable
// placeholder.
func mergeReviewSummary(report string) string {
	trimmed := strings.TrimSpace(report)
	if trimmed == "" {
		return emptyReviewSummary
	}
	// Recognize the complete Markdown JSON envelope accepted by the daemon
	// review protocol (apps/daemon/internal/review/protocol.go Parse): an
	// exact ```json\n opener plus \n``` closer after trimming. An opener
	// without the closer is a partial envelope: keep the original text.
	candidate := trimmed
	if body, opened := strings.CutPrefix(trimmed, "```json\n"); opened {
		inner, closed := strings.CutSuffix(body, "\n```")
		if !closed {
			return report
		}
		candidate = inner
	}
	// Single decode into the tagged projection: an error (plain text,
	// malformed/truncated JSON, arrays, scalars) or a nil pointer (top-level
	// null) keeps the original text, so a non-nil result is a decoded object.
	var content *reviewContent
	if err := json.Unmarshal([]byte(candidate), &content); err != nil || content == nil {
		return report
	}
	// Literal escaped newlines (double-escaped JSON from model output)
	// become real newlines. Keep indentation for the appendix splitter.
	normalize := func(text string) string {
		return strings.ReplaceAll(strings.ReplaceAll(text, "\\r\\n", "\n"), "\\n", "\n")
	}
	// decisionBrief is preferred; a blank or unusable field falls through to
	// summary, so blank last strings still permit the fallback.
	for _, field := range []*reviewContentField{&content.DecisionBrief, &content.Summary} {
		if !field.usable {
			continue // never decoded as a string: unusable without a valid sibling
		}
		if text := normalize(field.text); strings.TrimSpace(text) != "" {
			return text
		}
	}
	if content.DecisionBrief.usable || content.Summary.usable || emptyObjectLiteral(candidate) {
		// Recognized review shape with empty content (e.g. blank
		// decisionBrief/summary) or an empty object (emptyObjectLiteral
		// tolerates whitespace left by the fence unwrap): placeholder rather
		// than exposing the raw metadata/evidence envelope.
		return emptyReviewSummary
	}
	// Valid JSON object without readable fields or review shape: original text.
	return report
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

// decodeEventPayload strictly decodes a typed SSE payload; malformed frames
// are reported as errors so the caller can log-and-skip without crashing.
func decodeEventPayload(data json.RawMessage, out any) error {
	if len(data) == 0 {
		return fmt.Errorf("bridge: empty event payload")
	}
	return json.Unmarshal(data, out)
}
