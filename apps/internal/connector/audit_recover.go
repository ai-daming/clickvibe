package connector

import (
	"context"
	"strings"
)

// recoverAuditAttempts re-checks every open outbound attempt against the
// authoritative facts already on disk. A confirmed attempt gets its final
// audit record; an unconfirmable one keeps an explicit unknown + pending
// check gap. It never issues an external write.
func (h *feishuHub) recoverAuditAttempts() {
	if h == nil || h.eng == nil || h.eng.auditLedger == nil {
		return
	}
	for _, rec := range h.eng.auditLedger.attemptSnapshot() {
		now := h.now()
		ok, outcome, messageID, effect, cause := h.reconcileAuditAttempt(rec)
		if ok {
			f := rec.Fact
			if messageID != "" {
				f.MessageID = messageID
			}
			if outcome != "" {
				f.Outcome = outcome
			} else if f.Outcome == "" || f.Outcome == auditUnconfirmed {
				f.Outcome = auditConfirmed
			}
			if effect != "" {
				if f.Effect == "" {
					f.Effect = effect
				} else {
					f.Effect += "；" + effect
				}
			}
			ev := f.event(now)
			if err := h.eng.auditLedger.completeAttempt(rec.Key, ev, now); err != nil {
				h.eng.logAuditLedgerFailure(err, h.eng.secrets)
			}
			h.eng.flushAuditLedger(ev.ID, h.eng.secrets, h.eng.logf, "渠道审计", auditFlushPerCall, false)
			continue
		}
		cause = auditLocalCause(cause, h.eng.secrets)
		if rec.PendingCheck && rec.OutcomeEventID != "" {
			h.eng.auditLedger.updateAttemptCheck(rec.Key, cause, now)
			h.logAuditCheckGap(rec, cause)
			continue
		}
		f := rec.Fact
		f.Outcome = auditUnconfirmed
		f.Reason = "重启恢复：外部写入结果未确认，保留待核对"
		if f.Effect == "" {
			f.Effect = "kind=" + rec.Kind
		} else {
			f.Effect += "；待核对"
		}
		ev := f.event(now)
		if err := h.eng.auditLedger.markAttemptCheck(rec.Key, ev, cause, now); err != nil {
			h.eng.logAuditLedgerFailure(err, h.eng.secrets)
		}
		h.eng.flushAuditLedger(ev.ID, h.eng.secrets, h.eng.logf, "渠道审计", auditFlushPerCall, false)
		h.logAuditCheckGap(rec, cause)
	}
	h.eng.logAuditLedgerStatus(h.eng.secrets)
}

func (h *feishuHub) logAuditCheckGap(rec auditAttempt, cause string) {
	if h.eng == nil || h.eng.logf == nil {
		return
	}
	scope := rec.Fact.Project
	if rec.Fact.Issue != "" {
		scope += "#" + rec.Fact.Issue
	}
	if scope == "" {
		scope = "*"
	}
	h.eng.logf("intake: 渠道审计待核对（%s %s，%s，request %s）：%s",
		auditLocalCause(scope, h.eng.secrets), auditLocalCause(rec.Kind, h.eng.secrets),
		clipRunes(auditLocalCause(rec.Key, h.eng.secrets), 16),
		clipRunes(auditLocalCause(rec.RequestID, h.eng.secrets), 80), cause)
}

func (h *feishuHub) reconcileAuditAttempt(rec auditAttempt) (bool, string, string, string, string) {
	e := h.eng
	switch rec.Kind {
	case "progress_send":
		e.mu.Lock()
		c := e.st.st.Convs[rec.ConvID]
		id := ""
		if c != nil {
			id = c.progressCardIDFor(rec.Fact.Issue)
		}
		e.mu.Unlock()
		if validFsID(id) && id != fsProgressSentinel {
			return true, auditSent, id, "重启核对：进展卡片消息号已持久化", ""
		}
		return false, "", "", "", "进展卡片消息号未确认"
	case "scopegroup_send":
		e.mu.Lock()
		c := e.st.st.Convs[rec.ConvID]
		id := ""
		if c != nil {
			// The attempt's stable RequestID is scopegroup-<root>/<group>;
			// the group id after the last '/' names the exact card slot.
			if i := strings.LastIndex(rec.RequestID, "/"); i >= 0 {
				id = c.scopeGroupCardFor(rec.RequestID[i+1:]).ID
			}
		}
		e.mu.Unlock()
		if validFsID(id) && id != fsScopeGroupSentinel {
			return true, auditSent, id, "重启核对：开工进度卡片消息号已持久化", ""
		}
		// The slot is still the reserved sentinel: the first send never
		// confirmed. The open attempt stays pending-check; the next topic
		// trigger rebuilds the send under the same stable uuid key, which
		// the provider dedups to the already delivered card.
		return false, "", "", "", "开工进度卡片消息号未确认，等待同键重建"
	case "delivery_summary_send":
		e.mu.Lock()
		c := e.st.st.Convs[rec.ConvID]
		id := ""
		if c != nil {
			// The attempt's stable RequestID is deliverysummary-<root>/<group>;
			// the group id after the last '/' names the exact summary slot.
			if i := strings.LastIndex(rec.RequestID, "/"); i >= 0 {
				id = c.deliveryCardFor(rec.RequestID[i+1:]).ID
			}
		}
		e.mu.Unlock()
		if validFsID(id) && id != deliveryCardSentinel {
			return true, auditSent, id, "重启核对：交付总结消息号已持久化", ""
		}
		// Still the reserved sentinel: the first send never confirmed. The
		// bounded platform history fact-checks the receipt before any later
		// resend: a proven delivered card is bound, a proven absent card is
		// resent under the same stable uuid key by the next dispatch, and
		// an unprovable receipt keeps the pending check with its cause —
		// an unverified uuid-dedup assumption never closes it.
		if i := strings.LastIndex(rec.RequestID, "/"); i > 0 {
			slot := rec.RequestID[i+1:]
			switch out, id, cause := h.verifySentinelDelivery(rec.ConvID, slot); out {
			case "bind":
				return true, auditSent, id, "重启核对：平台历史已确认既有卡并绑定", ""
			case "absent":
				return false, "", "", "", "平台历史已核对：窗口内未发现既有卡，等待同键重发"
			default:
				return false, "", "", "", cause
			}
		}
		return false, "", "", "", "交付总结消息号未确认且请求键缺少组名，等待同键重建"
	case "delivery_summary_patch":
		e.mu.Lock()
		c := e.st.st.Convs[rec.ConvID]
		id := ""
		if c != nil {
			if i := strings.LastIndex(rec.RequestID, "/"); i >= 0 {
				id = c.deliveryCardFor(rec.RequestID[i+1:]).ID
			}
		}
		e.mu.Unlock()
		if id == rec.Target && validFsID(id) {
			return true, auditConfirmed, id, "重启核对：交付总结更新已确认", ""
		}
		return false, "", "", "", "交付总结更新结果未确认"
	case "intake_send":
		e.mu.Lock()
		c := e.st.st.Convs[rec.ConvID]
		id := ""
		if c != nil {
			id = c.IntakeCardID
		}
		e.mu.Unlock()
		if validFsID(id) && id != fsIntakeSentinel {
			return true, auditSent, id, "重启核对：进展卡片消息号已持久化", ""
		}
		return false, "", "", "", "进展卡片消息号未确认"
	case "media_send":
		e.mu.Lock()
		c := e.st.st.Convs[rec.ConvID]
		delivered := c != nil && c.Delivery != nil && rec.MaterialID != "" && c.Delivery[rec.MaterialID]
		e.mu.Unlock()
		if delivered {
			return true, auditConfirmed, "", "重启核对：投递账本已确认该附件送达", ""
		}
		return false, "", "", "", "投递账本未确认该附件送达"
	case "auto_root":
		e.mu.Lock()
		c := e.st.st.Convs[rec.ConvID]
		root, pending := "", false
		if c != nil {
			root = c.Root
			pending = c.RootPending != nil && (rec.RequestID == "" || c.RootPending.Key == rec.RequestID)
		}
		e.mu.Unlock()
		if validFsID(root) && !pending {
			return true, auditSent, root, "重启核对：自动开话题绑定已持久化", ""
		}
		if pending && rec.LookupContent != "" && h.cli != nil && h.cfg.socketChat != "" {
			since := rec.LookupSince
			if since.IsZero() {
				since = h.now()
			}
			ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
			id, err := h.cli.findChatMessage(ctx, "feishu 自动开话题核对", h.cfg.socketChat, rec.LookupContent, since.Add(-fsRootWindow))
			cancel()
			if err != nil {
				return false, "", "", "", "平台历史核对失败: " + errMessage(err, h.secrets)
			}
			if id == "" {
				return false, "", "", "", "平台历史未找到原自动开话题消息"
			}
			e.mu.Lock()
			if c := e.st.st.Convs[rec.ConvID]; c != nil && c.RootPending != nil &&
				(rec.RequestID == "" || c.RootPending.Key == rec.RequestID) && c.Root == "" {
				c.Root, c.RootPending = id, nil
				if err := e.st.save(); err != nil {
					e.logf("intake: 自动开话题恢复绑定未落盘: %s", auditLocalCause(err.Error(), e.secrets))
				}
			}
			e.mu.Unlock()
			return true, auditSent, id, "重启核对：平台历史已确认原消息并绑定", ""
		}
		if root == "" && !pending {
			return false, "", "", "", "自动开话题绑定与待核对请求均缺失"
		}
		return false, "", "", "", "自动开话题请求仍待平台历史核对"
	default:
		return false, "", "", "", "外部写入缺少可核对的权威事实，保留待核对"
	}
}
