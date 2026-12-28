package connector

// Feishu delivery of the #958 per-start delivery summary: one interactive
// card posted into the start's ORIGINAL topic (the conversation's durable
// Root), rendered from the persisted DeliverySummary facts plus the evidence
// anchors persisted by the #958 settlement. Delivery only — the settlement
// engine decides when a group is settled and dispatches already-settled
// groups at startup recovery; this adapter gates itself on the persisted
// facts version so a restart, a replayed trigger or a lost receipt recovers
// the one summary and never posts a second one.
//
// Stable key: fsDeliverySendKey(root, groupID) rides the provider's uuid
// dedup. The group's DeliveryCards slot is reserved with the sentinel BEFORE
// the first POST (same discipline as the per-issue progress card and the
// per-start progress card), and the confirmed message id is persisted after
// a confirmed send. An unconfirmed first send keeps the sentinel: the next
// dispatch rebuilds under the SAME key and facts version (uuid dedup resolves
// to the delivered message) instead of creating a fresh one.

import (
	"context"
	"strings"
)

// deliveryCardSentinel reserves a delivery summary slot before any network.
const deliveryCardSentinel = fsScopeGroupSentinel

// fsDeliveryCard builds the Feishu card for one settled delivery summary:
// the deterministic shared rendering as the body, with all text bounded by
// the renderer. No buttons, no free-form model output, no private material.
func (h *feishuHub) fsDeliveryCard(text string) map[string]any {
	body := strings.TrimSpace(text)
	if body == "" {
		body = "本次开工已结算，但暂无可渲染的交付事实。"
	}
	elements := []any{map[string]any{"tag": "markdown", "content": body}}
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "本次开工交付总结"},
			"template": "green",
		},
		"body": map[string]any{"elements": elements},
	}
}

// NotifyDeliverySummary delivers (or recovers) the one delivery summary of
// the named start group into its original conversation. It self-gates: an
// unknown conversation or group, an unsettled group, or a group whose facts
// version was already confirmed in this group's slot performs no send and
// records nothing. A reserved sentinel or a failed earlier attempt re-sends
// under the same stable uuid key and facts version.
// patchDeliverySummary updates the already-confirmed summary card in place
// when the group's facts version changed after the first delivery (same
// provider message, never a second summary). Called outside every lock.
func (h *feishuHub) patchDeliverySummary(convID, root, groupID, cardID, shown, version, text string) {
	card := h.fsDeliveryCard(text)
	if cardVersion(card) == shown {
		return
	}
	key := fsDeliverySendKey(root, groupID)
	f := auditFact{Project: h.cfg.Project, Entry: auditEntryDeliveryPatch, RequestID: key,
		MessageID: cardID, Version: version, Outcome: auditConfirmed, Effect: "deliverysummary=" + groupID}
	att := h.beginAttempt(auditAttemptMeta{Kind: "delivery_summary_patch", ConvID: convID, Target: cardID,
		RequestID: key}, f)
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	if err := h.cli.patchCard(ctx, cardID, card); err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		// shown keeps naming the last provably rendered version, so the
		// next dispatch still sees the difference and retries in place.
		h.logf("intake: feishu 交付总结更新未确认: %s", errMessage(err, h.secrets))
		return
	}
	h.finishAttempt(att, f)
	h.eng.mu.Lock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		c.setDeliveryCardFor(groupID, scopeCardSlot{ID: cardID, Version: version})
		if err := h.eng.st.save(); err != nil {
			h.logf("intake: feishu 交付总结版本未持久化: %s", errMessage(err, h.secrets))
		}
	}
	h.eng.mu.Unlock()
}

func (h *feishuHub) NotifyDeliverySummary(convID, root, groupID string) {
	if h == nil || h.eng == nil || convID == "" || groupID == "" {
		return
	}
	summary, text, ok := h.eng.deliverySummaryText(convID, groupID)
	if !ok {
		return
	}
	version := summary.Version()

	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[convID]
	if c == nil {
		h.eng.mu.Unlock()
		return
	}
	if strings.TrimSpace(root) == "" {
		root = c.Root
	}
	slot := c.deliveryCardFor(groupID)
	// Already confirmed for this exact facts version: no write at all.
	if validFsID(slot.ID) && slot.ID != deliveryCardSentinel && slot.Version == version {
		h.eng.mu.Unlock()
		return
	}
	// A provider slot that confirmed a card for an older facts version: the
	// facts changed after a summary went out. The summary is one per start
	// group; a changed facts version patches the very same card in place
	// instead of posting a second one.
	if validFsID(slot.ID) && slot.ID != deliveryCardSentinel && slot.Version != "" && slot.Version != version {
		cardID := slot.ID
		shown := slot.Version
		h.eng.mu.Unlock()
		h.patchDeliverySummary(convID, root, groupID, cardID, shown, version, text)
		return
	}
	if slot.ID == "" {
		// Reserve the per-group summary slot BEFORE any network step: from
		// now on a restart, a replayed trigger or an unknown outcome can
		// never open a second first-send slot for this start group.
		c.setDeliveryCardFor(groupID, scopeCardSlot{ID: deliveryCardSentinel, Version: version})
		if err := h.eng.st.save(); err != nil {
			c.setDeliveryCardFor(groupID, slot)
			h.eng.mu.Unlock()
			h.logf("intake: feishu 交付总结槽位未持久化，本次取消: %s", errMessage(err, h.secrets))
			return
		}
	}
	h.eng.mu.Unlock()

	if !validFsID(root) {
		// No reachable original topic: keep the reserved slot (facts are
		// settled and preserved) and leave one bounded log line; a later
		// dispatch with a valid root rebuilds under the same key.
		h.logf("intake: feishu 交付总结缺少可送达的原话题根，暂不发送：group=%s", clipRunes(groupID, 40))
		return
	}

	card := h.fsDeliveryCard(text)
	key := fsDeliverySendKey(root, groupID)
	sendVersion := cardVersion(card)
	f := auditFact{Project: h.cfg.Project, Entry: auditEntryDeliverySend, RequestID: key,
		Version: sendVersion, Outcome: auditSent, Effect: "deliverysummary=" + groupID}
	att := h.beginAttempt(auditAttemptMeta{Kind: "delivery_summary_send", ConvID: convID, Target: root,
		RequestID: key}, f)
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	id, err := h.cli.sendCard(ctx, root, key, card)
	if err == nil && (!validFsID(id) || id == root) {
		err = failf("feishu 交付总结首发", "服务返回非法消息号")
	}
	f.MessageID = id
	if err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		// The reserved slot stays: recovery resends under the same stable
		// uuid key and facts version, so a lost or unknown receipt can never
		// produce a second summary. Confirmed settlement facts are kept.
		h.logf("intake: feishu 交付总结发送未确认: %s", errMessage(err, h.secrets))
		return
	}
	h.finishAttempt(att, f)
	h.eng.mu.Lock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		c.setDeliveryCardFor(groupID, scopeCardSlot{ID: id, Version: version})
		if err := h.eng.st.save(); err != nil {
			// The message exists with this id; in-memory state keeps the
			// confirmed slot, and the persisted sentinel still forbids a
			// second first-send slot after a restart.
			h.logf("intake: feishu 交付总结消息号未持久化: %s", errMessage(err, h.secrets))
		}
	}
	h.eng.mu.Unlock()
	// Record the delivered card as a card ref (no issue attribution): the
	// summary names the actual issues but the shared-topic disclosure facts
	// stay governed by the existing #999 rules — this ref only makes the
	// message quotable in the same topic like every other card.
	h.recordCardFSRef(convID, h.cfg.Project, "", id, "delivery", false)
}
