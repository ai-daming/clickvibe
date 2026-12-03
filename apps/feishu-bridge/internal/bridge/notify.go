package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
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

// attentionOutbox renders needs_input / ready_to_merge / reconcile prompts.
func (s *Service) attentionOutbox(binding *store.Binding,
	detail daemonclient.TaskDetail, attention daemonclient.Attention) store.Outbox {
	var body, link string
	var mentions []string
	switch attention.Kind {
	case kindNeedsInput:
		mentions = mentionList(binding.RequesterOpenID)
		body = "任务想跟你确认几个问题：\n" + truncateRunes(attention.PromptText, promptMax)
		link = issueURL(detail.Task)
	case kindReadyToMerge:
		body = "✅ 任务已完成，等待合并审批。\n改动摘要：" + oneLine(detail.ReviewReport, reportMax) +
			"\n回复「批准」即可合并；直接回复修改意见会打回返工。"
		link = detail.PRURL
		if link == "" {
			link = issueURL(detail.Task)
		}
	case kindReconcile:
		mentions = mentionList(binding.RequesterOpenID)
		body = "⚠️ 任务执行异常，需要人工核对：" + truncateRunes(detail.ReconcileReason, promptMax)
		if strings.HasPrefix(detail.PendingEffect, "merge:") {
			body += "\n管理员可回复 /resume、/resolve-unmerged 或 /cancel。"
		} else {
			body += "\n管理员可回复 /resume 或 /cancel。"
		}
		link = issueURL(detail.Task)
	}
	return s.notification(binding, detail.Task, notifyKey(detail.IssueKey, attention.Kind, strconv.FormatInt(attention.ID, 10)),
		composeOutbound(body, link, mentions))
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
