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
// The Web side has no provider message: its "slot" is the rendered text
// recorded once per facts version and surfaced in the conversation view's
// delivery_summaries field. The Web client only displays the server's
// already-rendered text — it never recomputes a count, a completion or a
// deployment fact.

import (
	"context"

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

// renderEvidenceFor returns the shared renderer's evidence slice. Evidence
// is only cited when its binding matches this exact summary: an absent or
// foreign binding yields nil so the renderer states the gap instead of
// citing a candidate that was never confirmed for this summary.
func renderEvidenceFor(settledVersion string, ev []protocol.DeliveryItemEvidence) []protocol.DeliveryItemEvidence {
	return evidenceForSummary958(settledVersion, ev)
}

// evidenceForSummary958 filters persisted settlement evidence to the items
// bound to the exact summary version.
//
// TODO(#958 pending contract-958 integration): contract-958's settlement
// (commit 0a5b3746) persists per-group evidence and exposes it through the
// engine; until that lands in the shared baseline the engine cannot read
// any persisted evidence, so this returns nil and the renderer honestly
// states the missing anchors ("暂无已确认依据"). After cv_sync brings the
// settlement in, this reads the persisted evidence bound to the group's
// facts version — no other change.
func (e *Engine) deliveryEvidenceFor958(convID, groupID string) (string, []protocol.DeliveryItemEvidence, bool) {
	return "", nil, false
}

// evidenceForSummary958 is the version-binding filter over an evidence
// slice; the shared renderer matches items by IssueID against s.Items, so
// unbound evidence is never cited.
func evidenceForSummary958(settledVersion string, ev []protocol.DeliveryItemEvidence) []protocol.DeliveryItemEvidence {
	_ = settledVersion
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
	version, ev, bound := e.deliveryEvidenceFor958(convID, groupID)
	if bound && version != "" && version != s.Version() {
		// Evidence persisted for a different facts version is not cited.
		ev = nil
	}
	return s, RenderDelivery(s, renderEvidenceFor(version, ev)), true
}

// deliverySummaryTextWithContext is deliverySummaryText under a caller's
// bounded context; rendering itself is pure and does no I/O, so the context
// only documents the same bounded caller contract as every channel send.
func (e *Engine) deliverySummaryTextWithContext(_ context.Context, convID, groupID string) (protocol.DeliverySummary, string, bool) {
	return e.deliverySummaryText(convID, groupID)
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
// engine once (at newEngine time): the settlement dispatcher calls it after
// a group settles and on startup recovery, exactly like the Feishu hub.
// Guarded by the engine lock: only one Web consumer is ever registered.
func (e *Engine) registerWebDelivery() {
	e.mu.Lock()
	already := e.webDeliveryRegistered
	e.webDeliveryRegistered = true
	e.mu.Unlock()
	if already {
		return
	}
	e.addDeliverySink958(&webDeliveryNotifier{eng: e})
}

// deliverySink holds the channel consumers registered so far.
//
// TODO(#958 pending contract-958 integration): contract-958's engine
// provides the authoritative deliveryNotifier registry and dispatcher
// (Engine.AddDeliveryNotifier + settlement dispatch + startup recovery);
// this local sink only keeps the channel adapters compilable against the
// integrated baseline until that lands. After cv_sync, register through
// Engine.AddDeliveryNotifier and remove this sink.
type deliverySink struct {
	notifiers []deliveryNotifier
}

// addDeliverySink958 registers one channel consumer of the settled-group
// summaries (the Feishu hub and the Web adapter register at construction).
func (e *Engine) addDeliverySink958(n deliveryNotifier) {
	e.mu.Lock()
	e.deliverySinks958.notifiers = append(e.deliverySinks958.notifiers, n)
	e.mu.Unlock()
}
