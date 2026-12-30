package connector

import (
	"context"
	"errors"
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

// terminalApprovalReceipt identifies the one terminal outcome of #1106: the
// candidate was approved, CI passed, and the Server has closed the issue with
// the PR merged. Both the deferred Server approval receipt (lead_notify) and
// the immediate Feishu approve callback readback route this exact state
// through the single durable attempt barrier.
func terminalApprovalReceipt(it protocol.Item) bool {
	return it.Status == "closed" && it.Issue.Closed && it.PR.Merged && it.PR.Head != ""
}

// updateCard patches the clicked card in place and reports the outcome:
// auditConfirmed only after the provider accepted the patch, auditFailed
// after a definite failure, auditUnconfirmed when the outcome is unknown
// (the fallback topic notice carries the result instead). The outcome lets
// the caller sync downstream state — for #954 the quoted card's issue
// attribution — to the confirmed display result only. Ordinary callback and
// deferred-card paths keep this best-effort contract unchanged; the durable
// terminal-receipt barrier lives only in updateTerminalReceiptCard (#1106).
func (h *feishuHub) updateCard(b cardBind, msgID, eventID string, result cardResult) string {
	base, actionReq := h.cardPatchAuditBase(b, msgID, eventID, result)
	outcome := h.patchCardOnce(base, b, msgID, result)
	if outcome == auditConfirmed {
		return outcome
	}
	h.cardFallbackNotice(base, b, eventID, result, outcome, actionReq)
	return outcome
}

// updateTerminalReceiptCard delivers the closed-and-merged Server approval
// receipt (#1106) with one durable attempt marker tied to the origin
// "mid:<msgID>" event record — the same record that routes every replay of
// this receipt through notifyIssueTracked (an absent origin reports
// update_target_missing before this path is ever reached). Only this
// terminal path uses the barrier: ordinary Feishu callbacks (including
// start-issue displays that consume auditConfirmed), #783 approval notices
// and #624 completion notices keep their existing semantics.
//
// The marker lives on the existing origin record — no new state structure,
// decision field, or second table entry — and is checked and set atomically
// under eng.mu, rolled back in memory if the save fails. Because marker and
// routing share one record, the terminal dedup lifetime is exactly the
// origin's: while the origin is routable the marker suppresses every replay
// (a repeated receipt, a connector restart, or a replay past the Feishu
// uuid dedup window) without a second write on the confirmed hot path; once
// the origin evicts under the existing maxEventRecords/eventKeepAfter
// (5000 records / 25h) pressure pruning, no replay can route here, so no
// provider I/O can recur regardless of any marker.
//
// If the marker cannot be persisted, this terminal path fails closed before
// any provider I/O and records a bounded, redacted phase/reason; a later
// replay can set the marker once persistence recovers. If the patch or
// fallback notice ends with an unknown outcome the marker stays (never
// retry an operation that may have reached the provider); only when both
// the patch and the fallback notice were definitely rejected is the marker
// cleared for a later replay to retry the still-missing result.
func (h *feishuHub) updateTerminalReceiptCard(b cardBind, msgID, eventID string, result cardResult) string {
	base, actionReq := h.cardPatchAuditBase(b, msgID, eventID, result)
	attempted, claimErr := h.claimTerminalReceipt(msgID)
	if attempted {
		h.audit(auditFact{Project: base.Project, Issue: b.Issue, Entry: auditEntryCardPatch,
			RequestID: actionReq, MessageID: msgID, Candidate: b.Head, Version: base.Version,
			Outcome: auditDedup, Reason: "terminal_receipt_already_attempted"})
		return auditUnconfirmed
	}
	if claimErr != nil {
		reason := errMessage(claimErr, h.secrets)
		h.logf("intake: terminal receipt claim: phase=claim reason=%s", reason)
		h.audit(auditFact{Project: base.Project, Issue: b.Issue, Entry: auditEntryCardPatch,
			RequestID: actionReq, MessageID: msgID, Candidate: b.Head, Version: base.Version,
			Outcome: auditFailed, Reason: reason,
			Effect: "phase=claim; terminal receipt not attempted action=" + actionReq})
		return auditFailed
	}
	outcome := h.patchCardOnce(base, b, msgID, result)
	if outcome == auditConfirmed {
		return outcome
	}
	fbOutcome := h.cardFallbackNotice(base, b, eventID, result, outcome, actionReq)
	if outcome == auditFailed && fbOutcome == auditFailed {
		h.releaseTerminalReceipt(msgID)
	}
	return outcome
}

// claimTerminalReceipt atomically checks and sets the terminal-attempt
// marker on the origin mid:<msgID> event record under eng.mu. It reports
// attempted=true when the marker was already present (the replay is fully
// suppressed), and a wrapped, bounded cause when the marker could not be
// persisted or the origin record is missing — the caller fails closed in
// both cases before any provider I/O. A failed save is rolled back in
// memory so a later replay can acquire the marker once persistence
// recovers.
func (h *feishuHub) claimTerminalReceipt(msgID string) (bool, error) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	k := fsDedupMid + msgID
	rec, ok := h.eng.st.st.Events[k]
	if !ok {
		// The origin event routes every replay; without it this receipt can
		// never reach the card again, so there is nothing to claim and no
		// send may happen either.
		return false, causef("terminal receipt claim", h.secrets, errors.New("origin event missing"))
	}
	if rec.Terminal {
		return true, nil
	}
	prev := rec
	rec.Terminal = true
	h.eng.st.st.Events[k] = rec
	if err := h.eng.st.save(); err != nil {
		h.eng.st.st.Events[k] = prev
		return false, causef("保存飞书话题发送记录", h.secrets, err)
	}
	return false, nil
}

// releaseTerminalReceipt clears the terminal-attempt marker on the origin
// mid:<msgID> event record after both the patch and the fallback notice
// were definitely rejected: nothing reached the provider, so a later
// replay of the same receipt may retry both legs. The origin record itself
// stays — it still routes the replay — and a failed save rolls the marker
// back so the fail-closed no-resend invariant never regresses.
func (h *feishuHub) releaseTerminalReceipt(msgID string) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	k := fsDedupMid + msgID
	rec, ok := h.eng.st.st.Events[k]
	if !ok || !rec.Terminal {
		return
	}
	prev := rec
	rec.Terminal = false
	h.eng.st.st.Events[k] = rec
	if err := h.eng.st.save(); err != nil {
		h.eng.st.st.Events[k] = prev
		h.logf("intake: terminal receipt release: phase=release reason=%s", errMessage(err, h.secrets))
	}
}

// cardPatchAuditBase builds the shared audit base for one card patch.
func (h *feishuHub) cardPatchAuditBase(b cardBind, msgID, eventID string, result cardResult) (auditFact, string) {
	version := cardVersion(result.card())
	project := b.Project
	if project == "" && b.Issue != "" {
		project = h.cfg.Project
	}
	actionReq := cardRequestID(b, eventID, msgID)
	return auditFact{Project: project, Issue: b.Issue, Entry: auditEntryCardPatch,
		RequestID: actionReq, MessageID: msgID, Candidate: b.Head, Version: version,
		Outcome: auditConfirmed, Effect: "card patched in place"}, actionReq
}

// patchCardOnce performs one provider PATCH and reports its outcome class.
func (h *feishuHub) patchCardOnce(base auditFact, b cardBind, msgID string, result cardResult) string {
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	att := h.beginAttempt(auditAttemptMeta{Kind: "card_patch", Target: msgID, RequestID: base.RequestID}, base)
	if err := h.cli.patchCard(ctx, msgID, result.card()); err != nil {
		outcome := auditFailed
		if fsOutcomeUnknown(err) {
			outcome = auditUnconfirmed
		}
		f := base
		f.Outcome, f.Reason, f.Effect = outcome, errMessage(err, h.secrets), "card patch failed; fallback notice"
		h.finishAttempt(att, f)
		h.logf("intake: card update: %s", errMessage(err, h.secrets))
		return outcome
	}
	h.finishAttempt(att, base)
	return auditConfirmed
}

// cardFallbackNotice reports one card result as a topic notice after the
// in-place patch failed or ended unknown and returns the notice's outcome
// class. The patch and fallback outcomes stay separate in the audit trail.
func (h *feishuHub) cardFallbackNotice(base auditFact, b cardBind, eventID string, result cardResult, patchOutcome, actionReq string) string {
	text := result.title + "。" + result.body
	if result.link != "" {
		text += "\n" + result.link
	}
	nf := base
	nf.Entry, nf.RequestID, nf.MessageID = auditEntryCardNotice, "cardres-"+eventID, ""
	nf.Outcome, nf.Reason, nf.Effect = auditSent, "", "fallback for card patch "+patchOutcome+" action="+actionReq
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
	// The fallback outcome must be as visible in the log as in the audit
	// trail: one bounded, redacted line names the outcome class and cause
	// (the reason is already errMessage-redacted), so every fallback —
	// including a delivered one on the terminal receipt path — is
	// diagnosable from the log alone.
	h.logf("intake: card fallback notice: outcome=%s reason=%s action=%s", nf.Outcome, nf.Reason, actionReq)
	return nf.Outcome
}
