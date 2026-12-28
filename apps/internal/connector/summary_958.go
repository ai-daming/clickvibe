package connector

// Shared contract for issue #958 (wave 1: contract only, no callers, no
// sends). It fixes three things on the real entry points this repository
// already has:
//
//  1. The fact group and its version: one StartGroup (#957) is one
//     delivery fact group; its summary version is DeliverySummary.Version.
//     Items of one start never borrow another start's receipt — multiple
//     starts on one conversation each carry their own group, and each
//     settles and summarizes independently (a shared-and-login pair of
//     starts never waits for each other).
//  2. The settle predicate: StartGroup.RoundDone only marks the end of the
//     submission, not of the delivery. The one per-start summary may fire
//     only after every non-withdrawn item holds a confirmed terminal
//     delivery fact (deliveryGroupSettledLocked below). A group that only
//     handled part of a scope, or a round still delivering, never reports
//     the whole start finished; a withdrawn item is never counted as
//     delivered and a cancelled item never passes as completed.
//  3. The channel consumption boundary (deliveryNotifier below): one
//     signature on the real send paths — the Feishu original-topic card
//     sends (fsScopeGroupSendKey-style stable uuid key plus persisted
//     slot, exactly like sendScopeGroupCard / markDone), the Web
//     requirement-dialog read (Engine.DeliveryDigest), and the Intake
//     evidence read (the existing EvidenceSource/ApprovedGrant boundary;
//     Server never calls a model, Intake narrates the DTO itself). Idempotency,
//     evidence injection and the shared-chat disclosure boundary all reuse
//     the existing mechanisms named in the comments; none of it is wired
//     in this wave.

import (
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fsDeliverySendKey derives the per-group stable send key for the one
// delivery summary of a start group (#958): one distinct provider message
// with its own dedup uuid and audit RequestID, stable across restarts and
// callback replays — the same discipline as fsScopeGroupSendKey, so a
// recovery after a lost or unconfirmed first send can never produce a
// second summary for the same start.
func fsDeliverySendKey(root, group string) string {
	return "deliverysummary-" + root + "/" + group
}

// deliveryGroupSettledLocked reports that this start group's delivery has
// ended: the group's own receipt is complete (RoundDone — the submission
// finished) AND every non-withdrawn item holds a confirmed terminal
// runtime fact (the last confirmed progress tick of its actual issue is
// Terminal). Withdrawn items never block the settle and never count as
// delivered. A partial scope, an item still running, an item awaiting a
// decision, or a group that failed during submission all keep the group
// unsettled — no summary fires until every remaining item's real end is
// confirmed. Caller holds eng.mu.
func deliveryGroupSettledLocked(c *conversation, g StartGroup) bool {
	if g.Phase != RoundDone {
		return false
	}
	for _, it := range g.Items {
		if it.Withdrawn {
			continue
		}
		if it.IssueID == "" {
			return false
		}
		f, ok := c.ProgFacts[it.IssueID]
		if !ok || !f.Terminal {
			return false
		}
	}
	return true
}

// deliveryDigestLocked assembles the group's versioned summary DTO purely
// from the durable facts under the engine lock: the StartGroup receipt
// (identities, per-item Desk states, withdrawn/reused flags, UpdatedAt)
// plus each item's last confirmed progress tick. It invents nothing: an
// item without a confirmed tick keeps Stage empty and Terminal false, and
// a missing fact stays explicit. Caller holds eng.mu.
func deliveryDigestLocked(c *conversation, g StartGroup) protocol.DeliverySummary {
	s := protocol.DeliverySummary{
		GroupID:  g.ID,
		Round:    g.Round,
		Revision: g.Revision,
		At:       g.UpdatedAt,
		Settled:  deliveryGroupSettledLocked(c, g),
	}
	for _, it := range g.Items {
		f := protocol.DeliveryItemFact{
			LocalID:   it.LocalID,
			Title:     it.Title,
			IssueID:   it.IssueID,
			Reused:    it.Reused,
			State:     it.State,
			Withdrawn: it.Withdrawn,
		}
		if !it.Withdrawn && it.IssueID != "" {
			if p, ok := c.ProgFacts[it.IssueID]; ok {
				f.Stage, f.Terminal = p.Stage, p.Terminal
			}
		}
		s.Items = append(s.Items, f)
	}
	return s
}

// DeliveryDigest is the Web 需求对话 read entry: the versioned summary of
// one exact start group of one conversation, under the engine lock. The
// group is named by its own identity — never the conversation-wide newest
// group — so an interleaved earlier start keeps its own summary readable
// after a later start began. An unknown conversation or group reports not
// found; nothing is guessed. (This wave exposes the read only; no caller
// renders or sends it yet.)
func (e *Engine) DeliveryDigest(convID, groupID string) (protocol.DeliverySummary, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[convID]
	if c == nil {
		return protocol.DeliverySummary{}, false
	}
	for _, g := range c.StartGroups {
		if g.ID == groupID {
			return deliveryDigestLocked(c, g), true
		}
	}
	return protocol.DeliverySummary{}, false
}

// deliveryNotifier is the channel consumption boundary for the one
// per-start delivery summary (#958). Implementations deliver in the
// original conversation of the group's own start, keyed by
// fsDeliverySendKey(root, groupID) and gated on DeliverySummary.Version —
// the same sentinel-slot + uuid-dedup + audit-attempt discipline as
// sendScopeGroupCard and markDone, so a restart, a replayed trigger or a
// lost notice recovers the same single message without ever flooding the
// original conversation. Evidence is injected only as checkable anchors
// already public to that conversation (actual issue IDs and the per-issue
// cards/records); private materials never enter a shared chat — the
// shared-chat disclosure boundary (#999) governs any send into a shared
// group. The Web read
// entry above and the Intake evidence path (EvidenceSource/ApprovedGrant;
// Server never calls a model) are the other two consumers.
type deliveryNotifier interface {
	// NotifyDeliverySummary delivers (or recovers) the one summary of the
	// named start group into its original conversation. convID identifies
	// the conversation, root the original topic anchor, groupID the exact
	// StartGroup. A failed or unconfirmed write keeps the confirmed facts,
	// records one bounded redacted attempt, and is retried by the same
	// recovery path as every other card — never by a second key.
	NotifyDeliverySummary(convID, root, groupID string)
}
