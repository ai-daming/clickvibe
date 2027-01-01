package connector

// Feishu delivery of the #958 per-start delivery summary: one interactive
// card posted into the single item's own dedicated auto topic (#1142),
// rendered from the persisted DeliverySummary facts plus the
// evidence anchors persisted by the #958 settlement. Delivery only — the
// settlement engine decides when a group is settled and dispatches
// already-settled groups at startup recovery; this adapter gates itself on
// the persisted facts version so a restart, a replayed trigger or a lost
// receipt recovers the one summary and never posts a second one.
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
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fsDeliveryVerifyMargin backs off the reservation time by a small margin
// so a clock skew between the reservation and the platform history's
// create-time never hides the very card the check looks for.
const fsDeliveryVerifyMargin = time.Minute

// lockDeliverySend serializes delivery-summary sends per stable key: two
// concurrent dispatches of the same settled group take turns locally, so
// the provider uuid dedup is a fallback (restart-time unknown outcomes)
// and never the only thing standing between a group and a second POST.
// The returned func releases the key's lock.
func (h *feishuHub) lockDeliverySend(key string) func() {
	h.deliverySerialMu.Lock()
	if h.deliverySerials == nil {
		h.deliverySerials = map[string]*sync.Mutex{}
	}
	m := h.deliverySerials[key]
	if m == nil {
		m = &sync.Mutex{}
		h.deliverySerials[key] = m
	}
	h.deliverySerialMu.Unlock()
	m.Lock()
	return m.Unlock
}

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

// verifySentinelDelivery fact-checks a reserved delivery-summary slot
// before any resend: a lost or unknown receipt is never answered by
// resending on the strength of an unverified uuid-dedup assumption. It
// fact-checks the THREAD of the issue's dedicated auto topic — the
// chat-history listing only returns thread roots, never thread replies —
// for a card sent by this very bot in that topic whose body is
// semantically the card
// JSON the resend would carry — only meaningful while the facts version is
// unchanged since the reservation. Outcomes:
//
//   - "bind": the platform history proves the card was delivered; the
//     confirmed message id is persisted into the slot and the outcome is
//     audited — no resend happens.
//   - "absent": a completed bounded scan proves the card was not delivered
//     within the reservation window; the caller may resend under the same
//     stable key.
//   - "unknown": the receipt cannot be fact-checked (no read capability,
//     a read failure, a page cap, a facts-version change or an unrecorded
//     reservation time). The confirmed settlement results stay; the caller
//     sends nothing and surfaces the bounded cause.
func (h *feishuHub) verifySentinelDelivery(convID, groupID string) (string, string, string) {
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[convID]
	if c == nil {
		h.eng.mu.Unlock()
		return "unknown", "", "核对不可用：会话缺失"
	}
	project := c.Project
	slot := c.deliveryCardFor(groupID)
	reservedAt := slot.At
	g, gok := h.scopeGroupForLocked(convID, groupID)
	var issue string
	if gok {
		for _, it := range g.Items {
			if !it.Withdrawn && it.IssueID != "" {
				issue = it.IssueID
				break
			}
		}
	}
	h.eng.mu.Unlock()
	if issue == "" {
		return "unknown", "", "核对不可用：工单不可解析"
	}
	// The destination is the issue's dedicated auto topic (#1142): the
	// fact-check scans that topic's own thread, never the demand topic.
	var chat, root string
	if auto := h.autoTopic(project, issue); auto != nil {
		chat, root = auto.Chat, auto.Root
	}
	if chat == "" || root == "" {
		return "unknown", "", "核对不可用：专属话题未锚定"
	}

	var summary protocol.DeliverySummary
	var text string
	var ok bool
	summary, text, ok = h.eng.deliverySummaryText(convID, groupID)
	if !ok {
		return "unknown", "", "核对不可用：结算事实不可读"
	}
	// A found card can only be matched against the content of the version
	// the slot reserved; changed facts make the old content unmatchable,
	// so neither answer is provable.
	if slot.Version != "" && slot.Version != summary.Version() {
		return "unknown", "", "事实版本已变更，无法据此核对既有卡"
	}
	// Absence is only proven within the window that starts at the
	// reservation: without a recorded reservation time an earlier unknown
	// send cannot be excluded, so no resend decision may rest on it.
	since := time.Time{}
	if reservedAt != "" {
		if t, err := time.Parse(time.RFC3339, reservedAt); err == nil {
			since = t.Add(-fsDeliveryVerifyMargin)
		}
	}
	if since.IsZero() {
		return "unknown", "", "预留时间未记录，核对窗口不足以排除更早的发送"
	}
	if h.cli == nil {
		return "unknown", "", "核对不可用：无平台读取能力"
	}
	cardJSON, err := json.Marshal(h.fsDeliveryCard(text))
	if err != nil {
		return "unknown", "", "核对不可用：卡片渲染失败"
	}
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	id, err := h.cli.findThreadCard(ctx, "feishu 交付总结核对", chat, root, string(cardJSON), since)
	if err != nil {
		// Read failure or page cap: nothing is proven. The reserved slot
		// and the confirmed settlement facts stay; the bounded cause is
		// surfaced and the next dispatch re-enters the check.
		return "unknown", "", "平台历史核对失败：" + errMessage(err, h.secrets)
	}
	if id == "" {
		return "absent", "", ""
	}
	// The platform history proves the card was delivered: bind the
	// confirmed message id and audit the reconciliation — no resend.
	key := fsDeliverySendKey(root, groupID)
	h.eng.mu.Lock()
	bound := false
	if c := h.eng.st.st.Convs[convID]; c != nil && c.deliveryCardFor(groupID).ID == deliveryCardSentinel {
		c.setDeliveryCardFor(groupID, scopeCardSlot{ID: id, Version: summary.Version(), At: reservedAt})
		if err := h.eng.st.save(); err != nil {
			h.eng.mu.Unlock()
			return "unknown", "", "既有卡已核对但消息号未持久化：" + errMessage(err, h.secrets)
		}
		bound = true
	}
	h.eng.mu.Unlock()
	if !bound {
		return "unknown", "", "核对不可用：槽位已被并发恢复绑定"
	}
	f := auditFact{Project: h.cfg.Project, Entry: auditEntryDeliverySend, RequestID: key,
		MessageID: id, Version: summary.Version(), Outcome: auditConfirmed,
		Effect: "deliverysummary=" + groupID + "；平台历史核对绑定既有卡，未重发"}
	h.auditEvent(f.event(h.now()))
	return "bind", id, ""
}

// NotifyDeliverySummary delivers (or recovers) the one delivery summary of
// the named start group. Since #1142 only a single-item group delivers: its
// summary goes to that one issue's dedicated auto topic, never to the
// conversation's demand topic root (the demand topic keeps only its
// creation receipt; a multi-item group's private delivery facts never enter
// any issue topic — each item's progress and completion is covered by the
// existing per-issue mechanism). It self-gates: an unknown conversation or
// group, an unsettled group, or a group whose facts version was already
// confirmed in this group's slot performs no send and records nothing. A
// reserved sentinel or a failed earlier attempt re-sends under the same
// stable uuid key and facts version.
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
	// Destination validation BEFORE any render or network step: only a
	// Feishu conversation this hub's own bot owns, in this hub's project,
	// may receive the summary — and the destination itself is the single
	// item's dedicated auto topic, never the conversation's demand topic
	// root argument (#1142: the demand topic keeps only its creation
	// receipt; completion notices deliver uniformly on the per-issue
	// mechanism).
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[convID]
	if c == nil || c.Kind != "feishu" || !h.eng.fsBotMatch(c) || c.Project != h.cfg.Project {
		h.eng.mu.Unlock()
		return
	}
	g, gok := h.scopeGroupForLocked(convID, groupID)
	var issue, title, url string
	if gok {
		for _, it := range g.Items {
			if !it.Withdrawn && it.IssueID != "" {
				if issue != "" {
					issue = ""
					break // more than one real item: a multi-item group
				}
				issue = it.IssueID
			}
		}
	}
	if issue != "" {
		for _, r := range c.Confirms {
			if r.IssueID == issue {
				title, url = r.Title, r.URL
				break
			}
		}
	}
	h.eng.mu.Unlock()
	if issue == "" {
		// A multi-item (or unknown) group has no single-issue destination:
		// the whole group's private delivery facts never enter any issue
		// topic, and the demand topic keeps only its creation receipt
		// (#1142). Each item's progress and completion is already covered by
		// the existing per-issue mechanism on its own dedicated topic; the
		// settlement facts and the Web summary remain.
		h.logf("intake: feishu 交付总结无单项专属话题可投递，不发送：group=%s", clipRunes(groupID, 40))
		return
	}

	// Reuse (or anchor) the item's dedicated topic root. A failure never
	// falls back to the demand topic: without a dedicated topic the summary
	// stays undelivered and the facts stay reserved for the next dispatch.
	h.delivery.Lock()
	var dest string
	if auto := h.autoTopic(h.cfg.Project, issue); auto != nil {
		dest = auto.Root
	} else {
		_, dest = h.ensureAutoRootConv(h.cfg.Project, issue, protocol.Item{Project: h.cfg.Project,
			Issue: protocol.Issue{ID: issue, Title: title, URL: url}})
	}
	h.delivery.Unlock()
	if dest == "" {
		h.logf("intake: feishu 交付总结专属话题未锚定，暂不发送：group=%s issue=%s", clipRunes(groupID, 40), clipRunes(issue, 40))
		return
	}
	root = dest

	// Local send serialization per stable key: a concurrent dispatch of
	// the same settled group waits here; when it proceeds, the version
	// gate below re-reads the (by then possibly confirmed) slot and
	// performs no write. The provider uuid dedup remains the fallback for
	// the restart-time unknown-outcome path.
	unlock := h.lockDeliverySend(fsDeliverySendKey(root, groupID))
	defer unlock()

	var summary protocol.DeliverySummary
	var text string
	var ok bool
	// Only single-item groups reach here: the delivered summary is that one
	// issue's private delivery summary on its own dedicated topic.
	summary, text, ok = h.eng.deliverySummaryText(convID, groupID)
	if !ok {
		return
	}
	version := summary.Version()
	h.eng.mu.Lock()
	c = h.eng.st.st.Convs[convID]
	if c == nil {
		h.eng.mu.Unlock()
		return
	}
	slot := c.deliveryCardFor(groupID)
	wasReserved := slot.ID != ""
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
		// never open a second first-send slot for this start group. The
		// reservation time bounds the later fact-check of a lost receipt.
		c.setDeliveryCardFor(groupID, scopeCardSlot{ID: deliveryCardSentinel, Version: version,
			At: h.now().UTC().Format(time.RFC3339)})
		if err := h.eng.st.save(); err != nil {
			c.setDeliveryCardFor(groupID, slot)
			h.eng.mu.Unlock()
			h.logf("intake: feishu 交付总结槽位未持久化，本次取消: %s", errMessage(err, h.secrets))
			return
		}
	}
	h.eng.mu.Unlock()

	if !validFsID(root) {
		// The slot stays reserved (facts are settled and preserved); a
		// later dispatch with a valid root rebuilds under the same key.
		h.logf("intake: feishu 交付总结原话题根不可达，暂不发送：group=%s", clipRunes(groupID, 40))
		return
	}

	card := h.fsDeliveryCard(text)
	if wasReserved && slot.ID == deliveryCardSentinel {
		// A reserved slot from an earlier unconfirmed send: fact-check the
		// bounded platform history before any resend. A proven delivered
		// card is bound and never resent; a proven absent card is resent
		// under the same stable key; an unprovable receipt stays reserved
		// with a bounded diagnostic — an unverified uuid-dedup assumption
		// never substitutes for the fact.
		switch out, id, cause := h.verifySentinelDelivery(convID, groupID); out {
		case "bind":
			h.logf("intake: feishu 交付总结平台历史已核对既有卡，绑定不重发：group=%s msg=%s", clipRunes(groupID, 40), clipRunes(id, 40))
			return
		case "unknown":
			h.logf("intake: feishu 交付总结回执无法核对，暂不重发：group=%s %s", clipRunes(groupID, 40), auditLocalCause(cause, h.secrets))
			return
		}
		// "absent": the bounded scan proved no card within the window.
	}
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
	// Record the delivered card as a card ref (no issue attribution, not a
	// disclosure fact): the send itself was already gated on the #999
	// disclosure boundary, so this ref only makes the delivered summary
	// quotable in the same topic like every other card — it is bookkeeping,
	// never a protection for the outbound message.
	h.recordCardFSRef(convID, h.cfg.Project, "", id, "delivery", false)
}
