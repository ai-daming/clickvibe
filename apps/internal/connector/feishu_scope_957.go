package connector

// Feishu entry cards of the #957 durable start groups: this file keeps the
// durable group receipts' accessors (scopeGroupFor, scopeGroupForRound,
// HasConfirmedCreates) and the「开始开发」entry-card expiry. Since #1142 the
// original demand topic keeps only its one-shot start-click receipt and the
// entry card's lifecycle: the per-start「开工进度」card and every execution-
// time refresh left the demand topic — each released item's progress and
// completion gathers on its dedicated auto topic through the existing
// per-issue progress mechanism, and the #958 delivery summary delivers on
// the single-item group's own dedicated topic (feishu_delivery_958.go).
//
// The entry-card expiry records its writes through the existing audit
// attempt helpers: a failed or unconfirmed patch keeps its fact and
// recovers on the next round, never repeating a delivered write.

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fsScopeGroupSentinel is the reserved slot marker shared by the durable
// per-group card slots before any network step (kept for persisted-state
// compatibility; the delivery summary slot reuses it as its sentinel).
const fsScopeGroupSentinel = "-"


// HasConfirmedCreates reports whether the group holds at least one item
// whose create or reuse is a confirmed fact (an actual issue id, never
// withdrawn). A partial group must never be reported as "nothing was
// created" (#957): the receipts are the fact source for every display.
func (g StartGroup) HasConfirmedCreates() bool {
	for _, it := range g.Items {
		if it.Withdrawn || it.IssueID == "" {
			continue
		}
		switch it.State {
		case protocol.DeskItemCreated, protocol.DeskItemReused,
			protocol.DeskItemReleased, protocol.DeskItemPartiallyReleased:
			return true
		}
	}
	return false
}

// WithdrawnOnly reports whether every item of the group was withdrawn
// before any create: there is nothing to resume, so no retry entry.
func (g StartGroup) WithdrawnOnly() bool {
	if len(g.Items) == 0 {
		return false
	}
	for _, it := range g.Items {
		if !it.Withdrawn {
			return false
		}
	}
	return true
}



// scopeGroupFor reads one durable start group by exact identity under the
// engine lock (#957): every send and every clicked-card display binds to
// the group named by its own round token — never to the conversation-wide
// newest group — so a stale, rejected or legacy callback can only ever
// report its own start's receipts.
func (h *feishuHub) scopeGroupFor(convID, groupID string) (StartGroup, bool) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.scopeGroupForLocked(convID, groupID)
}

// scopeGroupForLocked is scopeGroupFor for callers already holding eng.mu.
func (h *feishuHub) scopeGroupForLocked(convID, groupID string) (StartGroup, bool) {
	c := h.eng.st.st.Convs[convID]
	if c == nil || groupID == "" {
		return StartGroup{}, false
	}
	for _, g := range c.StartGroups {
		if g.ID == groupID {
			return g, true
		}
	}
	return StartGroup{}, false
}

// scopeGroupForRound resolves the durable start group authorized by one
// exact DevRound token under the engine lock: the clicked card's bind round
// is the immutable per-round group identity (#957). A round without a group
// (legacy single-item start, expired entry before any group existed) has
// none, and only a journal-free, group-free failure may then claim that
// nothing was created.
func (h *feishuHub) scopeGroupForRound(convID, round string) (StartGroup, bool) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := h.eng.st.st.Convs[convID]
	if c == nil || round == "" {
		return StartGroup{}, false
	}
	for _, g := range c.StartGroups {
		if g.Round == round && !g.Single {
			return g, true
		}
	}
	return StartGroup{}, false
}

// feishuConvForJob resolves the conversation TalkByFeishu would route this
// job to, with exactly the same lookup, or "" when none exists yet.
func (h *feishuHub) feishuConvForJob(chat, root, user string) *conversation {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.lockedConversation("", h.cfg.Project, user, chat, root)
}

// notifyScopeCardsAfterRound reconciles the「开始开发」entry card against
// the conversation's durable facts after a discussion round: when the
// recorded card's round token is no longer the conversation's valid one
// (replaced by a newer converged round, cleared by a follow-up, or
// paused), the old card is patched once to its read-only expired
// rendering, so a superseded entry never keeps offering a dead button
// next to a live one. The entry card is the demand topic's own discussion
// artifact (#1142): execution-time cards never enter the demand topic, so
// no start-group progress card is reconciled here any more — each
// released item's progress lives on its dedicated auto topic.
//
// start entry card lives in the conversation's original topic; this
// function never writes to this job's own message root.
func (h *feishuHub) notifyScopeCardsAfterRound(chat, root, user string) {
	c := h.feishuConvForJob(chat, root, user)
	if c == nil {
		return
	}
	convID := c.ID
	h.eng.mu.Lock()
	var old *startCardSlot
	if c.StartCard != nil && validFsID(c.StartCard.ID) && c.StartCard.ID != fsScopeGroupSentinel && c.StartCard.Round != c.DevRound {
		if startCardRetiredLocked(c, *c.StartCard) {
			// The card left the start-entry role entirely (it was re-claimed
			// as an issue's progress card or journalled as the pending
			// start's recovery card, #954): retire the slot without ever
			// patching the now-authoritative progress display.
			c.StartCard = nil
			if err := h.eng.st.save(); err != nil {
				h.logf("intake: feishu 开工入口槽位退役未持久化: %s", errMessage(err, h.secrets))
			}
		} else {
			old = c.StartCard
			c.StartCard = nil
			if err := h.eng.st.save(); err != nil {
				// Nothing was patched yet: keep the recorded entry so the next
				// round still sees and invalidates the dead entry.
				c.StartCard = old
				old = nil
				h.logf("intake: feishu 旧开工入口失效记录未持久化: %s", errMessage(err, h.secrets))
			}
		}
	}
	h.eng.mu.Unlock()
	if old != nil {
		if err := h.expireStartCard(convID, *old); err != nil {
			// The old card may still be live: restore the entry so the next
			// round retries the invalidation instead of forgetting it.
			h.eng.mu.Lock()
			if c := h.eng.st.st.Convs[convID]; c != nil && c.StartCard == nil {
				c.StartCard = old
				_ = h.eng.st.save()
			}
			h.eng.mu.Unlock()
		}
	}
}

// startCardRetiredLocked reports that the recorded「开始开发」card has left
// the start-entry role entirely: it was at some point recorded as an issue's
// progress-card slot. Such a card is never patched to the expired
// rendering; the start-entry slot just retires. Caller holds eng.mu.
func startCardRetiredLocked(c *conversation, slot startCardSlot) bool {
	if slot.ID == "" {
		return false
	}
	if slot.ID == c.ProgressCardID {
		return true
	}
	for _, id := range c.ProgressCards {
		if id == slot.ID {
			return true
		}
	}
	return false
}

// expireStartCard patches one recorded「开始开发」card to its read-only
// expired rendering and records the write through the existing audit
// attempt helpers. A failed or unconfirmed patch never blocks the caller;
// the restored slot makes the next round retry the invalidation.
func (h *feishuHub) expireStartCard(convID string, slot startCardSlot) error {
	card := h.scopeStartCardExpired()
	key := "feishu-start-expired-" + slot.Round
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	f := auditFact{Project: h.cfg.Project, Entry: auditEntryStartCard, RequestID: key,
		MessageID: slot.ID, Version: cardVersion(card), Outcome: auditConfirmed,
		Effect: "expired round=" + slot.Round}
	att := h.beginAttempt(auditAttemptMeta{Kind: "start_card_expire", ConvID: convID,
		Target: slot.ID, RequestID: key}, f)
	err := h.cli.patchCard(ctx, slot.ID, card)
	if err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.logf("intake: feishu 旧开工入口失效未确认: %s", errMessage(err, h.secrets))
	}
	h.finishAttempt(att, f)
	return err
}


