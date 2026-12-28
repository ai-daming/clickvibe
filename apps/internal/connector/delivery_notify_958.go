package connector

// Delivery-summary channel adapters (#958): the Web requirement-dialog
// consumer of the shared per-start delivery summary contract. The Feishu
// original-topic consumer lives in feishu_delivery_958.go; both render the
// one deterministic text of protocol.RenderDeliverySummary over the
// persisted DeliverySummary (Engine.DeliveryDigest) and the evidence
// anchors persisted by the settlement (#958 DeliveryEvidence), and both
// reuse the existing per-version slot discipline so a restart, a replayed
// trigger or a lost receipt never produces a second summary.
//
// The Web side has no provider message and no shared-topic boundary: its
// "slot" is the rendered text recorded once per facts version and surfaced
// in the conversation view's delivery_summaries field. The Web client only
// displays the server's already-rendered text through the same markdown
// renderer as every other message (SafeMarkdown) — it never recomputes a
// count, a completion or a deployment fact, and the evidence anchors render
// as ordinary clickable links.

import (
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// RenderedDelivery is the Web-side presentation of one settled start group's
// delivery summary: the exact group identity, the facts version that gates
// re-delivery, and the deterministic rendered text.
type RenderedDelivery struct {
	GroupID string `json:"group_id"`
	Version string `json:"version"`
	Text    string `json:"text"`
}

// RenderDelivery renders one digest with its evidence anchors into the
// deterministic user-facing text shared by both channels.
func RenderDelivery(s protocol.DeliverySummary, ev []protocol.DeliveryItemEvidence) string {
	return protocol.RenderDeliverySummary(s, ev)
}

// deliveryEvidenceFor renders the settled group's persisted evidence bound
// to this exact facts version. Evidence is only cited when its settlement
// binding names the summary version at hand: an empty version (the group
// exists but has not settled) or a foreign binding yields nil so the
// renderer states the gap instead of citing a candidate that was never
// confirmed for this summary. ok=false only for an unknown conversation or
// group identity.
func (e *Engine) deliveryEvidenceFor(convID, groupID, version string) []protocol.DeliveryItemEvidence {
	bound, ev, ok := e.DeliveryEvidence(convID, groupID)
	if !ok || bound == "" || bound != version {
		return nil
	}
	return ev
}

// deliverySummaryText assembles one settled group's digest, its persisted
// evidence anchors and the deterministic rendering. ok=false for an unknown
// conversation/group or an unsettled group: no summary text is ever
// rendered for a group that has not settled.
func (e *Engine) deliverySummaryText(convID, groupID string) (protocol.DeliverySummary, string, bool) {
	s, ok := e.DeliveryDigest(convID, groupID)
	if !ok || !s.Settled {
		return s, "", false
	}
	return s, RenderDelivery(s, e.deliveryEvidenceFor(convID, groupID, s.Version())), true
}

// deliveryGroupText is the shared-topic variant of deliverySummaryText
// (#999): one settled group's summary rendered for a Feishu GROUP
// destination. An item whose issue identity was never confirmed disclosed
// to this exact topic (bot, project, chat, topic root — feishuShared-
// IssueIDsLocked) renders as a non-identifying aggregate line only: the
// private title, description, how-to, config, model or issue/PR anchor of
// that item never enters the group card. Items whose issue number the
// Connector itself showed to the topic keep their full facts. ok=false
// under the same conditions as deliverySummaryText.
func (e *Engine) deliveryGroupText(convID, groupID string) (protocol.DeliverySummary, string, bool) {
	s, ok := e.DeliveryDigest(convID, groupID)
	if !ok || !s.Settled {
		return s, "", false
	}
	version := s.Version()
	ev := e.deliveryEvidenceFor(convID, groupID, version)
	e.mu.Lock()
	c := e.st.st.Convs[convID]
	disclosed := map[string]bool{}
	if c != nil {
		for _, id := range e.feishuSharedIssueIDsLocked(c.Bot, c.Project, c.Chat, c.Root) {
			disclosed[id] = true
		}
	}
	e.mu.Unlock()
	var public []protocol.DeliveryItemEvidence
	for _, item := range ev {
		if disclosed[item.IssueID] {
			public = append(public, item)
		}
	}
	redacted := false
	for i := range s.Items {
		it := &s.Items[i]
		if it.IssueID != "" && disclosed[it.IssueID] {
			continue
		}
		// No confirmed disclosure of this item's issue to this topic: drop
		// every identifying fact (title, local id, issue binding) and let
		// the renderer state the item as an aggregate non-identifying line.
		it.Title, it.LocalID, it.IssueID, it.Undisclosed = "", "", "", true
		redacted = true
	}
	if !redacted {
		return s, RenderDelivery(s, public), true
	}
	// One bounded diagnostic names the redaction explicitly; the facts the
	// topic may see stay complete in Items.
	s.Gaps = append(s.Gaps, "部分工单未在本会话披露，其标题与依据不入本群卡片")
	return s, RenderDelivery(s, public), true
}

// webDeliveryNotifier adapts the Web requirement-dialog consumer to the
// deliveryNotifier boundary: after a group settles (or on startup recovery)
// it records the rendered summary once per facts version in the group's
// DeliveryCards slot, RequestID "deliverysummary-<group>". An unchanged
// settled group performs no write.
type webDeliveryNotifier struct{ eng *Engine }

// NotifyDeliverySummary implements deliveryNotifier for the Web dialog.
func (w *webDeliveryNotifier) NotifyDeliverySummary(convID, root, groupID string) {
	if w == nil || w.eng == nil {
		return
	}
	w.eng.DeliverDeliverySummary(convID, groupID)
}

// DeliverDeliverySummary renders the Web-side delivery summary of one
// settled start group and records it in the group's delivery slot when the
// recorded version or text differs. Returns the rendered summary and whether
// it was newly recorded.
func (e *Engine) DeliverDeliverySummary(convID, groupID string) (RenderedDelivery, bool) {
	if e == nil || e.st == nil {
		return RenderedDelivery{}, false
	}
	s, text, ok := e.deliverySummaryText(convID, groupID)
	if !ok {
		return RenderedDelivery{}, false
	}
	version := s.Version()
	rendered := RenderedDelivery{GroupID: groupID, Version: version, Text: text}
	e.mu.Lock()
	c := e.st.st.Convs[convID]
	if c == nil {
		e.mu.Unlock()
		return RenderedDelivery{}, false
	}
	slot := c.deliveryWebCardFor(groupID)
	if slot.Version == version && slot.Text == text {
		e.mu.Unlock()
		return rendered, false
	}
	// The Web slot records the rendered text per facts version; it is a
	// separate slot map from the Feishu provider-id slot, so the two
	// channels' delivery facts never collide.
	c.setDeliveryWebCardFor(groupID, scopeCardSlot{Version: version, Text: text})
	if err := e.st.save(); err != nil {
		// Nothing was recorded durably: restore the prior slot so a later
		// dispatch retries instead of claiming a version that never persisted.
		c.setDeliveryWebCardFor(groupID, slot)
		e.mu.Unlock()
		e.logf("intake: web 交付总结未持久化: %s", errMessage(err, e.secrets))
		return rendered, false
	}
	e.mu.Unlock()
	return rendered, true
}

// DeliverySummariesForView lists the settled start groups' rendered delivery
// summaries of one conversation for the Web dialog, oldest group first. Only
// groups whose delivery slot recorded a rendered version appear, in the
// conversation's own group order, so the panel never shows a summary that
// recovery has not delivered for the current facts version.
func (e *Engine) DeliverySummariesForView(c *conversation) []RenderedDelivery {
	if c == nil || len(c.StartGroups) == 0 {
		return nil
	}
	var out []RenderedDelivery
	for _, g := range c.StartGroups {
		slot := c.deliveryWebCardFor(g.ID)
		if slot.Text == "" || slot.Version == "" {
			continue
		}
		out = append(out, RenderedDelivery{GroupID: g.ID, Version: slot.Version, Text: slot.Text})
	}
	return out
}

// deliveryCardFor reads the group's Feishu delivery-summary slot under
// eng.mu: the confirmed provider message id and the facts version the card
// provably carries (or the reserved sentinel before any send).
func (c *conversation) deliveryCardFor(groupID string) scopeCardSlot {
	if c.DeliveryCards == nil {
		return scopeCardSlot{}
	}
	return c.DeliveryCards[groupID]
}

// setDeliveryCardFor writes the group's Feishu delivery-summary slot under
// eng.mu.
func (c *conversation) setDeliveryCardFor(groupID string, s scopeCardSlot) {
	if c.DeliveryCards == nil {
		c.DeliveryCards = map[string]scopeCardSlot{}
	}
	c.DeliveryCards[groupID] = s
}

// deliveryWebCardFor reads the group's Web delivery-summary slot under
// eng.mu: the rendered text and facts version the Web dialog displays.
func (c *conversation) deliveryWebCardFor(groupID string) scopeCardSlot {
	if c.DeliveryWebCards == nil {
		return scopeCardSlot{}
	}
	return c.DeliveryWebCards[groupID]
}

// setDeliveryWebCardFor writes the group's Web delivery-summary slot under
// eng.mu.
func (c *conversation) setDeliveryWebCardFor(groupID string, s scopeCardSlot) {
	if c.DeliveryWebCards == nil {
		c.DeliveryWebCards = map[string]scopeCardSlot{}
	}
	c.DeliveryWebCards[groupID] = s
}

// registerWebDelivery wires the Web delivery-summary consumer onto the
// engine's notifier registry once (at newEngine time): the settlement
// dispatcher calls it after a group settles and on startup recovery,
// exactly like the Feishu hub. AddDeliveryNotifier is idempotent in
// effect for this consumer — the Web slot's version/text gate makes a
// duplicate registration harmless, so newEngine calls it exactly once.
func (e *Engine) registerWebDelivery() {
	e.AddDeliveryNotifier(&webDeliveryNotifier{eng: e})
}
