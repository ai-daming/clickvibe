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
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deliverySettle is the durable settlement fact of one start group's
// delivery summary (#958). Settled records that every non-withdrawn item
// holds a confirmed terminal 工单 fact; Facts keeps, per actual issue, the
// last confirmed authoritative desk item read — written only from a
// confirmed desk.Item read (never from a progress tick, which Web
// conversations never produce and which depends on channel send success).
type deliverySettle struct {
	Settled bool      `json:"settled"`
	At      time.Time `json:"at,omitempty"`
	// Version binds the settle to the exact summary version
	// (DeliverySummary.Version) it settled — the stable evidence anchor a
	// later audit, follow-up or channel consumer verifies against.
	Version string                       `json:"version,omitempty"`
	Facts   map[string]deliveryIssueFact `json:"facts,omitempty"`
}

// deliveryIssueFact is one issue's last confirmed authoritative 工单 fact
// as the settlement read it. Status is the desk item status vocabulary
// (running/approval/paused/cancelled/closed/…); Merged and NoChanges
// repeat the verified close variants so a summary can name 已完成 vs
// 无需改动 without re-reading. An absent entry means the status was never
// confirmed — it is never guessed.
type deliveryIssueFact struct {
	Status    string    `json:"status,omitempty"`
	Merged    bool      `json:"merged,omitempty"`
	NoChanges bool      `json:"no_changes,omitempty"`
	At        time.Time `json:"at,omitempty"`
	// Head, PRBase and PRURL repeat the candidate anchor of the confirmed
	// read (merged PR head/base/URL when the item delivered changes).
	Head   string `json:"head,omitempty"`
	PRBase string `json:"pr_base,omitempty"`
	PRURL  string `json:"pr_url,omitempty"`
	// Evidence is the checkable evidence payload the settlement read and
	// persisted in the same transaction as the settle fact (#958): exact
	// issue binding, candidate anchors, evidence-owned Tests/Models/Gaps.
	// nil means no confirmed evidence — an explicit gap, never a guess.
	Evidence *protocol.DeliveryItemEvidence `json:"evidence,omitempty"`
}

// fsDeliverySendKey derives the per-group stable send key for the one
// delivery summary of a start group (#958): one distinct provider message
// with its own dedup uuid and audit RequestID, stable across restarts and
// callback replays — the same discipline as the per-issue progress card, so a
// recovery after a lost or unconfirmed first send can never produce a
// second summary for the same start.
func fsDeliverySendKey(root, group string) string {
	return "deliverysummary-" + root + "/" + group
}

// deliveryGroupSettledLocked reports that this start group's delivery has
// ended: the group's own receipt is complete (RoundDone — the submission
// finished) AND every non-withdrawn item holds a confirmed terminal
// authoritative 工单 fact (desk item closed — with or without changes — or
// cancelled). The source is the confirmed desk.Item fact in
// DeliverySettles, never the progress tick: Web conversations feed no
// ticks and a tick's confirmation depends on channel send success. A
// paused item — even one with a merged PR — and an item still executing
// keep the group unsettled: a held delivery awaits its human decision.
// Withdrawn items never block the settle and never count as delivered. A
// partial scope, an item whose create result is unknown, or a group that
// failed during submission all keep the group unsettled — no summary
// fires until every remaining item's real end is confirmed. Caller holds
// eng.mu.
func deliveryGroupSettledLocked(c *conversation, g StartGroup) bool {
	if g.Phase != RoundDone {
		return false
	}
	rec := c.DeliverySettles[g.ID]
	for _, it := range g.Items {
		if it.Withdrawn {
			continue
		}
		if it.IssueID == "" {
			return false
		}
		f, ok := rec.Facts[it.IssueID]
		if !ok || !deliveryFactTerminal(f) {
			return false
		}
	}
	return true
}

// deliveryFactTerminal reports the confirmed 工单 fact's end: closed
// (merged or no-changes) and cancelled are real ends; paused — even one
// with a merged PR, still awaiting its next-step decision — and every
// still-executing status are not.
func deliveryFactTerminal(f deliveryIssueFact) bool {
	switch f.Status {
	case "closed", "cancelled":
		return true
	}
	return false
}

// deliveryDigestLocked assembles the group's versioned summary DTO purely
// from the durable facts under the engine lock: the StartGroup receipt
// (identities, per-item Desk states, withdrawn/reused flags, UpdatedAt)
// plus each item's last confirmed progress tick. It invents nothing: an
// item without a confirmed tick keeps Stage empty and Terminal false, and
// a missing fact stays explicit. Caller holds eng.mu.
func deliveryDigestLocked(c *conversation, g StartGroup) protocol.DeliverySummary {
	rec := c.DeliverySettles[g.ID]
	s := protocol.DeliverySummary{
		GroupID:  g.ID,
		Round:    g.Round,
		Revision: g.Revision,
		At:       g.UpdatedAt,
		// Settled is the durable settle flag — the authority the settlement
		// persists transactionally with the facts. The predicate alone would
		// lie after a rolled-back save: only the persisted flag reports the
		// group as settled.
		Settled: c.DeliverySettles[g.ID].Settled,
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
			if pf, ok := rec.Facts[it.IssueID]; ok {
				f.Stage, f.Terminal = pf.Status, deliveryFactTerminal(pf)
				// The three final facts are the authoritative judgement basis:
				// readers never infer "已完成" from Terminal alone.
				f.Status, f.Merged, f.NoChanges = pf.Status, pf.Merged, pf.NoChanges
			}
		}
		s.Items = append(s.Items, f)
		// Bounded, redacted gaps keep every unconfirmed fact explicit; a
		// confirmed result is never upgraded or downgraded by them.
		if !it.Withdrawn && it.IssueID == "" {
			s.Gaps = append(s.Gaps, "第"+it.LocalID+"项建单结果未确认")
		} else if !it.Withdrawn && it.IssueID != "" && !f.Terminal && f.Stage == "" {
			s.Gaps = append(s.Gaps, "第"+it.LocalID+"项工单状态未确认")
		}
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

// DeliveryEvidence is the structured read entry for a settled group's
// durably persisted evidence (#958): the bound summary version plus one
// payload per non-withdrawn item that holds confirmed evidence. It is a
// pure projection of the settlement snapshot — no channel message, no
// model call, no inference; an item without persisted evidence is simply
// absent. A follow-up question, the Intake narration or an audit reads
// this; the authorized-conversation boundary of the reading channel
// governs disclosure (#999).
func (e *Engine) DeliveryEvidence(convID, groupID string) (string, []protocol.DeliveryItemEvidence, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[convID]
	if c == nil {
		return "", nil, false
	}
	for _, g := range c.StartGroups {
		if g.ID != groupID {
			continue
		}
		rec := c.DeliverySettles[g.ID]
		var out []protocol.DeliveryItemEvidence
		for _, it := range g.Items {
			if it.Withdrawn || it.IssueID == "" {
				continue
			}
			if ev := rec.Facts[it.IssueID].Evidence; ev != nil {
				out = append(out, *ev)
			}
		}
		return rec.Version, out, true
	}
	return "", nil, false
}

// deliveryNotifier is the channel consumption boundary for the one
// per-start delivery summary (#958). Since #1142 the Feishu implementation
// delivers a single-item group on its own dedicated auto topic (multi-item
// groups deliver nowhere in Feishu: each item is covered by the existing
// per-issue progress/completion mechanism), keyed by
// fsDeliverySendKey(root, groupID) and gated on DeliverySummary.Version —
// the same sentinel-slot + uuid-dedup + audit-attempt discipline as
// markDone, so a restart, a replayed trigger or a lost notice recovers the
// same single message. Evidence is injected only as checkable anchors
// already public to that conversation (actual issue IDs and the per-issue
// cards/records); private materials never enter a shared chat — the
// shared-chat disclosure boundary (#999) governs any send into a shared
// group. The Web read
// entry above and the Intake evidence path (EvidenceSource/ApprovedGrant;
// Server never calls a model) are the other two consumers.
type deliveryNotifier interface {
	// NotifyDeliverySummary delivers (or recovers) the one summary of the
	// named start group. convID identifies the conversation, root the
	// legacy demand-topic anchor (no longer a delivery destination),
	// groupID the exact StartGroup. A failed or unconfirmed write keeps
	// the confirmed facts, records one bounded redacted attempt, and is
	// retried by the same recovery path as every other card — never by a
	// second key.
	NotifyDeliverySummary(convID, root, groupID string)
}

// deliveryMu guards the engine's registered delivery notifiers; it is
// distinct from the engine state lock because dispatch happens strictly
// outside e.mu (network sends never hold the state lock).
type deliveryNotifiers struct {
	mu   sync.Mutex
	regs []deliveryNotifier
}

// AddDeliveryNotifier registers one channel consumer for settled delivery
// summaries (#958). The engine never delivers by itself: after a group's
// settlement is persisted (and at startup recovery) every registered
// notifier is invoked once per settled group with the stable identities;
// the consumer's own persisted slot and DeliverySummary.Version gating
// deduplicate. A send failure never rolls back the settlement — the
// recovery path re-invokes the same notifier with the same version.
func (e *Engine) AddDeliveryNotifier(n deliveryNotifier) {
	e.delivery.mu.Lock()
	defer e.delivery.mu.Unlock()
	e.delivery.regs = append(e.delivery.regs, n)
}

// dispatchDeliverySummaries hands the named settled groups of one
// conversation to every registered notifier, outside the engine lock. A
// missing or failed consumer never affects the already-persisted facts;
// the recovery entry re-dispatches with the same version.
func (e *Engine) dispatchDeliverySummaries(convID, root string, groups []string) {
	if len(groups) == 0 {
		return
	}
	e.delivery.mu.Lock()
	regs := append([]deliveryNotifier(nil), e.delivery.regs...)
	e.delivery.mu.Unlock()
	for _, n := range regs {
		for _, g := range groups {
			n.NotifyDeliverySummary(convID, root, g)
		}
	}
}
