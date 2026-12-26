package connector

import (
	"context"
	"net/url"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const cardGuidance = "请在原话题查询最新进度或前往 Web Console 查看。"

type cardResult struct {
	title, body, color, link string
}

func (r cardResult) card() map[string]any {
	elements := []any{map[string]any{
		"tag": "div", "text": map[string]string{"tag": "plain_text", "content": r.body},
	}}
	if r.link != "" {
		elements = append(elements, map[string]string{"tag": "markdown", "content": "[查看 PR](" + r.link + ")"})
	}
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"template": r.color,
			"title":    map[string]string{"tag": "plain_text", "content": r.title},
		},
		"body": map[string]any{"elements": elements},
	}
}

// The host supplies a canonical PR URL. Reject parameters, fragments and
// credentials while preserving the exact destination for accepted links.
func cardPRLink(raw string, secrets []string) string {
	if protocol.SafeLink(raw) == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return ""
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil || protocol.SafeLink(decoded) == "" || strings.ContainsAny(decoded, "?#") || protocol.Diagnostic(decoded) != decoded {
		return ""
	}
	for _, secret := range secrets {
		if secret != "" && (strings.Contains(raw, secret) || strings.Contains(decoded, secret)) {
			return ""
		}
	}
	return raw
}

func processingCard(b cardBind) map[string]any {
	var action string
	switch {
	case b.Action == "approve":
		action = "正在处理批准请求"
	case b.Action == "resume":
		action = "正在处理恢复执行请求"
	case b.Action == "reply" && b.Status == "approval":
		action = "正在处理返工要求"
	case b.Action == "reply" && b.Status == "running":
		action = "正在处理答复请求"
	default:
		action = "正在处理补充要求"
	case b.Action == "start":
		action = "正在开始开发"
		title := action
		r := cardResult{title: title, body: "已收到请求，请勿重复提交。", color: "blue"}
		return r.card()
	}
	title := "#" + b.Issue + " " + action
	r := cardResult{title: title, body: "已收到请求，请勿重复提交。", color: "blue"}
	return r.card()
}

func (h *feishuHub) approvalResult(b cardBind, it protocol.Item, actErr, readErr error) cardResult {
	title := "#" + b.Issue + " "
	r := cardResult{color: "orange"}
	same := readErr == nil && b.Head != "" && it.PR.Head == b.Head
	if same {
		r.link = cardPRLink(it.PR.URL, h.cardDisplaySecrets())
	}
	switch {
	case same && it.PR.Merged:
		branch := it.TargetBranch
		if branch == "" {
			branch = "目标分支"
		}
		r.body = "已合并到 " + branch + "。"
		if it.Status == "closed" && it.Issue.Closed {
			r.title = title + "已完成"
			r.color = "green"
		} else {
			r.title = title + "已部分交付"
			r.body += "工单尚未确认关闭。"
			if actErr != nil {
				r.body += errMessage(actErr, h.secrets) + "。"
			}
			r.body += cardGuidance
		}
	case same && actErr == nil && it.Status == "queue":
		// Approved and parked in the merge queue: a normal, non-red state
		// that names the reason (target advanced → re-verification, or FIFO
		// wait) carried in the queue detail.
		r.title = title + "已批准，已进入合并队列"
		r.body = redact(it.Detail, h.secrets) + " " + cardGuidance
		r.color = "blue"
	case actErr != nil:
		r.title = title + "批准操作未确认"
		r.body = errMessage(actErr, h.secrets) + "。" + cardGuidance
		r.color = "red"
	case readErr != nil:
		r.title = title + "合并结果未确认"
		r.body = "读取工单失败，" + errMessage(readErr, h.secrets) + "。" + cardGuidance
	case !same:
		r.title = title + "候选已更新"
		r.body = cardGuidance
	case it.Status == "blocked":
		r.title = title + "已批准当前候选，等待 CI 检查"
		r.body = "检查通过后，系统会继续尝试合并。"
		r.color = "blue"
	case it.Status == "needs_input" || it.Status == "paused" || it.Status == "cancelled":
		r.title = title + "交付未完成"
		r.body = redact(it.Detail, h.secrets) + " " + cardGuidance
	default:
		r.title = title + "已批准当前候选"
		r.body = "合并结果尚未确认。" + cardGuidance
	}
	return r
}

// updateCard patches the clicked card in place and reports the outcome:
// auditConfirmed only after the provider accepted the patch, auditFailed
// after a definite failure, auditUnconfirmed when the outcome is unknown
// (the fallback topic notice carries the result instead). The outcome lets
// the caller sync downstream state — for #954 the quoted card's issue
// attribution — to the confirmed display result only.
func (h *feishuHub) updateCard(b cardBind, msgID, eventID string, result cardResult) string {
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	card := result.card()
	version := cardVersion(card)
	project := b.Project
	if project == "" && b.Issue != "" {
		project = h.cfg.Project
	}
	actionReq := cardRequestID(b, eventID, msgID)
	base := auditFact{Project: project, Issue: b.Issue, Entry: auditEntryCardPatch,
		RequestID: actionReq, MessageID: msgID, Candidate: b.Head, Version: version,
		Outcome: auditConfirmed, Effect: "card patched in place"}
	att := h.beginAttempt(auditAttemptMeta{Kind: "card_patch", Target: msgID, RequestID: actionReq}, base)
	if err := h.cli.patchCard(ctx, msgID, card); err != nil {
		outcome := auditFailed
		if fsOutcomeUnknown(err) {
			outcome = auditUnconfirmed
		}
		f := base
		f.Outcome, f.Reason, f.Effect = outcome, errMessage(err, h.secrets), "card patch failed; fallback notice"
		h.finishAttempt(att, f)
		h.logf("intake: card update: %s", errMessage(err, h.secrets))
		text := result.title + "。" + result.body
		if result.link != "" {
			text += "\n" + result.link
		}
		nf := base
		nf.Entry, nf.RequestID, nf.MessageID = auditEntryCardNotice, "cardres-"+eventID, ""
		nf.Outcome, nf.Reason, nf.Effect = auditSent, "", "fallback for card patch "+outcome+" action="+actionReq
		natt := h.beginAttempt(auditAttemptMeta{Kind: "card_notice", Target: b.Root, RequestID: "cardres-" + eventID}, nf)
		noticeID, sendErr := h.cardNotice(b.Root, eventID, text)
		nf.MessageID = noticeID
		if sendErr != nil {
			nf.Outcome = auditFailed
			if fsOutcomeUnknown(sendErr) {
				nf.Outcome = auditUnconfirmed
			}
			nf.Reason = errMessage(sendErr, h.secrets)
		}
		h.finishAttempt(natt, nf)
		return outcome
	}
	h.finishAttempt(att, base)
	return auditConfirmed
}
