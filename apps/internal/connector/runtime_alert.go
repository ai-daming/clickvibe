package connector

// Issue #1085: the Feishu delivery end of the Server's deduped runtime
// capability alert. The Server (runtime_alert.go) samples the shared
// capability fact, dedupes durably per project mismatch episode and
// dispatches at most one bounded, redacted, business-readable alert per
// episode under a durable per-episode request ID; this hub only routes it
// to the project's authoritative Feishu group chat. The send is a single
// top-level group message (the same stable-uuid transport as the auto
// topic root) keyed by that request ID, so a Server-side retry of the same
// episode within the provider's uuid window can never double-post, while a
// new episode after recovery always carries a fresh request ID and alerts
// again. An unknown send outcome is never reported upward as a definite
// answer: the hub first reconciles it against the provider's own history
// (proven delivered → confirmed, proven absent → definite non-send) and
// only an unprovable outcome stays unknown, so the Server stops retrying
// instead of blindly repeating after uuid safety can no longer be verified.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// fsRuntimeAlertTextRunes is the total alert body bound, matching the
	// Server's rendering bound, and fsRuntimeAlertRefRunes bounds the
	// per-episode request-ID reference appended to the body so history
	// reconciliation can never match an identical earlier episode.
	fsRuntimeAlertTextRunes = 1200
	fsRuntimeAlertRefRunes  = 64
)

// auditEntryRuntimeAlert is this send path's audit entry kind. It lives
// here, not in audit.go, so the alert wiring stays one self-owned file.
const auditEntryRuntimeAlert = "runtime_capability_alert"

// servesRuntimeAlert declares the one project this hub delivers for, so
// the Server never routes an unrelated or non-Feishu project's alert here
// (a permanent per-round failure log for a project this channel can never
// serve is exactly what the routing filter exists to prevent).
func (h *feishuHub) servesRuntimeAlert(project string) bool {
	return h != nil && h.eng != nil && project == h.cfg.Project
}

// notifyRuntimeAlert delivers one Server runtime capability alert to the
// project's authoritative group chat and reports the outcome class: a
// confirmed send (a usable message id, possibly after history
// reconciliation), a definite non-send (no destination, provider refusal,
// proven absent) the Server may safely retry, or an unknown outcome the
// Server must not blindly retry. The ctx is the Server's bounded per-send
// budget propagated down to the transport; this hub never outlives it.
func (h *feishuHub) notifyRuntimeAlert(ctx context.Context, project, requestID, text string) protocol.NoticeReceiptStatus {
	if h == nil || h.eng == nil {
		return protocol.ReceiptNotSent
	}
	if project != h.cfg.Project {
		return protocol.ReceiptNotSent
	}
	chat, cause := h.runtimeAlertChat(project)
	if cause != nil {
		h.audit(auditFact{Project: project, Entry: auditEntryRuntimeAlert,
			RequestID: "runtime-alert/" + requestID, Effect: "runtime capability alert",
			Outcome: auditFailed, Reason: errMessage(cause, h.secrets)})
		return protocol.ReceiptNotSent
	}
	key := "runtime-alert/" + requestID
	// The reconciliation matches the exact sent body against the provider's
	// history, so identical earlier episodes would satisfy a new one. The
	// bounded per-episode request-ID reference makes each episode's body
	// provably distinct while the total stays inside the alert text bound.
	ref := clipRunes(requestID, fsRuntimeAlertRefRunes)
	suffix := "\n（告警回执编号 " + ref + "）"
	body := clipRunes(text, fsRuntimeAlertTextRunes-len([]rune(suffix))) + suffix
	content, err := json.Marshal(map[string]string{"text": body})
	if err != nil {
		h.audit(auditFact{Project: project, Entry: auditEntryRuntimeAlert,
			RequestID: key, Effect: "runtime capability alert",
			Outcome: auditFailed, Reason: errMessage(fmt.Errorf("运行期失配告警正文编码失败: %w", err), h.secrets)})
		return protocol.ReceiptNotSent
	}
	// The Server's budget bounds the whole attempt; the notice timeout is
	// this hub's own independent budget inside it. `since` anchors the
	// history reconciliation window at the attempt itself.
	sctx, cancel := context.WithTimeout(ctx, fsNoticeTimeout)
	defer cancel()
	since := h.now()
	id, err := h.cli.postRoot(sctx, "feishu 运行期失配告警", chat, key, "text", string(content))
	reconciled := ""
	if err == nil && !validFsID(id) {
		// The provider answered code 0 without an echoed message id: the
		// receipt is incomplete, so classify the send from the provider's
		// own history instead of assuming either answer. Only a proven
		// delivery confirms; anything else stays unknown — a code 0 the
		// history cannot confirm never becomes a confirmed send without a
		// usable message id.
		id, err = h.reconcileRuntimeAlert(sctx, chat, string(content), since)
		switch {
		case err == nil && validFsID(id):
			reconciled = "不完全回执：以会话历史核对"
		case err == nil:
			reconciled = "不完全回执：会话历史无法证实送达"
			err = unknownFailf("feishu 运行期失配告警", "回执缺少消息编号且会话历史未证实送达")
		default:
			reconciled = "不完全回执：会话历史无法证实"
		}
	}
	if err != nil && reconciled == "" && fsOutcomeUnknown(err) {
		// An unknown outcome from the POST itself (not from a reconciliation
		// already performed above): a blind resend under the same uuid key can
		// never be proven safe. Reconcile against the provider's history —
		// a proven delivery is confirmed, a proven absence a definite
		// non-send, and only an unprovable outcome stays unknown.
		rid, rerr := h.reconcileRuntimeAlert(sctx, chat, string(content), since)
		switch {
		case rerr == nil && validFsID(rid):
			id, err = rid, nil
			reconciled = "未知结果：会话历史证实已送达"
		case rerr == nil:
			// Proven absent: the POST never dispatched, so a retry under
			// the same stable uuid key is safe.
			reconciled = "未知结果：会话历史证实未送达"
			err = failf("feishu 运行期失配告警", "会话历史证实未送达")
		default:
			err = rerr
			reconciled = "未知结果：会话历史无法证实"
		}
	}
	f := auditFact{Project: project, Entry: auditEntryRuntimeAlert,
		RequestID: key, MessageID: id, Effect: "runtime capability alert"}
	if reconciled != "" {
		f.Effect += "；" + reconciled
	}
	if err != nil {
		f.Outcome, f.Reason = auditFailed, errMessage(err, h.secrets)
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		h.audit(f)
		if fsOutcomeUnknown(err) {
			return protocol.ReceiptUnknown
		}
		return protocol.ReceiptNotSent
	}
	f.Outcome = auditSent
	if reconciled != "" {
		f.Outcome = auditReconciled
	}
	h.audit(f)
	return protocol.ReceiptConfirmed
}

// reconcileRuntimeAlert scans the chat's provider-side history for this
// bot's exact alert body since the attempt began: it returns the proven
// message id, or "" without error when the body is proven absent, or a
// non-nil error (outcome-unknown for an uninterpretable or capped scan)
// when neither answer is provable.
func (h *feishuHub) reconcileRuntimeAlert(ctx context.Context, chat, content string, since time.Time) (string, error) {
	id, err := h.cli.findChatMessage(ctx, "feishu 运行期失配告警核对", chat, content, since.Add(-fsRootWindow))
	if err != nil {
		return "", unknownf("feishu 运行期失配告警核对", h.secrets, err)
	}
	return id, nil
}

// runtimeAlertChat resolves the alert destination from authoritative facts
// only: the hub's own bound socket chat when configured, otherwise the
// project's single known Feishu conversation served by this bot. When
// several qualify the choice would be arbitrary, so it refuses with an
// explicit cause instead of silently picking one; no conversation at all
// is the documented missing-destination non-send.
func (h *feishuHub) runtimeAlertChat(project string) (string, error) {
	if h.cfg.socketChat != "" {
		return h.cfg.socketChat, nil
	}
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	chat := ""
	for _, conv := range h.eng.st.st.Convs {
		if conv.Kind == "feishu" && conv.Root != "" && conv.Project == project && h.eng.fsBotMatch(conv) {
			if chat != "" && conv.Chat != chat {
				return "", errors.New("运行期失配告警：项目 " + project + " 存在多个已知飞书会话，无权威目的地，拒绝任意选择")
			}
			chat = conv.Chat
		}
	}
	if chat == "" {
		return "", errors.New("运行期失配告警：项目 " + project + " 尚未绑定飞书会话，暂无法投递")
	}
	return chat, nil
}
