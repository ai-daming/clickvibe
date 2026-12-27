// Cross-entry action-card closure: when the same desk decision is made from
// the Web Console (or any non-Feishu entry), the pending Feishu action card
// must stop inviting clicks and the bound topic must show one visible
// receipt. Everything here is best effort with bounded, redacted audits:
// no Feishu failure ever surfaces to the action's HTTP response, and the
// claim gate below makes repeated triggers and restarts idempotent.
package connector

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// fsActionCardSentinel marks a card generation already folded (or
	// claimed for folding) by another entry; a later trigger neither
	// patches nor receipts again.
	fsActionCardSentinel = "-"
	// fsWebFoldTimeout bounds one fold's provider work (patch + receipt).
	fsWebFoldTimeout = fsNoticeTimeout
	// maxWebFoldedReqs bounds the persisted per-topic request-id ledger so a
	// long-lived issue cannot grow state forever while every recent operation
	// replay stays deduped across restarts.
	maxWebFoldedReqs = 64
)

// actionCardRef is the exact card generation captured before the desk
// write: patching by message id is generation-bound, so a card sent after
// the capture (a newer status announcement) is never folded by mistake.
type actionCardRef struct {
	convID, cardID, key, root string
	// issue is the card owner the capture resolved the slot for; the fold
	// consumes exactly that issue's slot, never another issue's (#954).
	issue string
}

// webFoldDeliveredOnAnyApplicable reports whether any conversation that is
// applicable to this project, bot and issue already recorded the fold and
// receipt for one desk operation request id. Binding shape (original or
// reused) and the continuation-chat switch are deliberately not filtered:
// once an operation delivered its receipt anywhere applicable, a replayed
// or concurrent trigger must never deliver it again on another binding
// (#954). Caller holds eng.mu.
func (h *feishuHub) webFoldDeliveredOnAnyApplicable(project, issue, requestID string) bool {
	if requestID == "" {
		return false
	}
	for _, c := range h.eng.st.st.Convs {
		if c.Kind != "feishu" || c.Root == "" || c.Project != project || !c.hasIssue(issue) ||
			!h.eng.fsBotMatch(c) || (h.cfg.socketChat != "" && h.cfg.socketChat != c.Chat) {
			continue
		}
		if c.webFoldDelivered(requestID) {
			return true
		}
	}
	return false
}

// webFoldDelivered reports whether this topic already recorded the fold and
// receipt for one desk operation request id.
func (c *conversation) webFoldDelivered(requestID string) bool {
	if requestID == "" {
		return false
	}
	for _, id := range c.WebFoldedReqs {
		if id == requestID {
			return true
		}
	}
	return false
}

// markWebFolded records one delivered desk operation request id on the topic,
// keeping only the most recent maxWebFoldedReqs entries. Caller holds eng.mu.
func (c *conversation) markWebFolded(requestID string) {
	if requestID == "" || c.webFoldDelivered(requestID) {
		return
	}
	c.WebFoldedReqs = append(c.WebFoldedReqs, requestID)
	if len(c.WebFoldedReqs) > maxWebFoldedReqs {
		c.WebFoldedReqs = append([]string(nil), c.WebFoldedReqs[len(c.WebFoldedReqs)-maxWebFoldedReqs:]...)
	}
}

// captureActionCard records the pending action card of the issue's original
// topic before the caller's desk write. The requestID is the desk operation
// this fold belongs to: when any applicable conversation (same project,
// bot and issue, any binding shape) already delivered the fold for the same
// request (persisted WebFoldedReqs), the whole capture returns nil, so an
// idempotent replay after a restart, after the provider uuid window or after
// a newer operation stays silent while a fresh request still receipts. A nil
// result means nothing to sync (no binding, already folded, or this operation
// already delivered — the persistent claims keep a restart from receipting
// again). A non-empty cardID names the exact foldable generation; an empty
// cardID marks a legacy binding: the fold then receipts the topic without
// patching, never an error.
func (h *feishuHub) captureActionCard(project, issue, requestID string) *actionCardRef {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	// This operation already delivered its fold and receipt on one
	// applicable topic: the whole operation is done, and a replayed or
	// concurrent trigger must never deliver it again on any other applicable
	// binding (#954). The full-range check runs before any candidate is
	// selected — a conversation that recorded the request can be reached in
	// any order, so an in-loop stop at a card-bearing session would miss it.
	if h.webFoldDeliveredOnAnyApplicable(project, issue, requestID) {
		return nil
	}
	// Continuation chat (#952) lets a reused binding host this issue's
	// pending card, so it folds like any other owning topic; with the
	// capability off the legacy non-reused-only rule stays in force.
	multi := h.eng.discussionEnabled("feishu")
	var plain, plainReused, with, withReused, unproven, unprovenReused *conversation
	for _, c := range h.eng.st.st.Convs {
		if c.Kind != "feishu" || c.Root == "" || c.Project != project || !c.hasIssue(issue) ||
			!h.eng.fsBotMatch(c) || (h.cfg.socketChat != "" && h.cfg.socketChat != c.Chat) {
			continue
		}
		if !multi && c.Reused {
			continue
		}
		slot, proven := c.actionCardFor(issue)
		if !proven {
			// Multi-issue topic whose state predates the per-issue map: the
			// shared legacy slot may hold another issue's card, so folding it
			// could fold the wrong issue's card (#954). Degrade to the
			// receipt-only path, never a patch from an unproven slot.
			if unproven == nil && !c.Reused && c.ActionCardID != "" && c.ActionCardID != fsActionCardSentinel {
				unproven = c
				continue
			}
			if unprovenReused == nil && c.Reused && c.ActionCardID != "" && c.ActionCardID != fsActionCardSentinel {
				unprovenReused = c
			}
			continue
		}
		if slot.ID != "" && slot.ID != fsActionCardSentinel {
			// Both an original and a reused binding can carry proven slots
			// for the same issue (an old topic binding later reused). The
			// original binding stays authoritative: whichever original
			// session is seen first wins over any reused one. Convs is a map,
			// so sibling sessions of the same class are reached in
			// non-deterministic order — the priority rules pin only the
			// original-over-reused preference, never a cross-topic fold.
			if !c.Reused {
				with = c
				break
			}
			if withReused == nil {
				withReused = c
			}
			continue
		}
		if slot.ID == "" {
			if c.Reused {
				if plainReused == nil {
					plainReused = c
				}
			} else if plain == nil {
				plain = c
			}
		}
	}
	if with == nil {
		with = withReused
	}
	if plain == nil {
		plain = plainReused
	}
	if unproven == nil {
		unproven = unprovenReused
	}
	if with == nil {
		if plain == nil && unproven == nil {
			return nil
		}
		if unproven != nil {
			// Bound multi-issue topic but the pending card's owner cannot be
			// proven from old shared-slot state: receipt only, never a patch.
			h.audit(auditFact{Project: project, Issue: issue, Entry: auditEntryCardPatch,
				Outcome: auditSkipped, Reason: "action_card_ownership_unproven",
				Effect: "legacy shared slot may hold another issue's card"})
			return &actionCardRef{convID: unproven.ID, root: unproven.Root, issue: issue}
		}
		// Bound topic but no recorded card id: legacy binding degrade —
		// receipt only, never a patch. A sentinel-only binding (already
		// folded) is neither: it stays silent.
		h.audit(auditFact{Project: project, Issue: issue, Entry: auditEntryCardPatch,
			Outcome: auditSkipped, Reason: "no_pending_action_card",
			Effect: "legacy binding without action card id"})
		return &actionCardRef{convID: plain.ID, root: plain.Root, issue: issue}
	}
	slot, _ := with.actionCardFor(issue)
	return &actionCardRef{convID: with.ID, cardID: slot.ID, key: slot.Key, root: with.Root, issue: issue}
}

// webActionLabel names one desk action in the receipt line.
func webActionLabel(action string) string {
	switch action {
	case "resume":
		return "恢复执行"
	case "pause":
		return "暂停"
	case "cancel":
		return "取消"
	case "approve":
		return "批准当前候选"
	case "reply":
		return "提交补充要求"
	default:
		return "处理操作"
	}
}

// webFoldReceiptText is the topic receipt line shared by the card fold and
// the legacy degrade: it confirms the web-side outcome without claiming the
// old card's buttons are dead (that is the patch audit's job).
func webFoldReceiptText(a protocol.Action) string {
	return "✅ #" + a.Issue + " 已由 Web Console 处理：" + webActionLabel(a.Action) +
		"。无需在飞书重复操作，请在本话题查看后续进展。"
}

// webActionResult renders the terminal card that replaces the pending
// action card: plain text only, no buttons, no form.
func webActionResult(a protocol.Action) cardResult {
	return cardResult{title: "#" + a.Issue + " " + webActionLabel(a.Action) + "（Web 端已处理）",
		body:  "该操作已在 Web Console 生效，本卡片的按钮已失效，无需在飞书重复操作。请在原话题查看后续进展。",
		color: "grey"}
}

// webActionFold folds the captured pending action card after the Web
// Console action succeeded: one in-place patch to the terminal card and one
// deduped topic receipt. Dedup rests on the persisted WebFoldedReqs ledger
// (written before any provider POST, so a restart, a server-side idempotent
// replay or a replay after a newer operation cannot receipt twice) plus the
// provider uuid key for in-flight replays. When a newer card generation has
// taken over the binding's ActionCardID between the capture and this fold,
// only the captured card is folded — by its own message id — and the newer
// generation's pending record is left untouched.
func (h *feishuHub) webActionFold(ref *actionCardRef, a protocol.Action) {
	if ref == nil {
		return // no binding, already folded, or this request already delivered
	}
	// Claim this operation on the conversation BEFORE any provider POST:
	// only the conversation that still exists and has not delivered this
	// request proceeds. When the binding still carries the captured card id
	// it is consumed to the folded sentinel; when a newer generation has
	// taken over, the newer card's pending record stays untouched — the old
	// card is folded below purely by its own message id.
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[ref.convID]
	// The claim covers the whole applicable set, not only the captured
	// conversation: two concurrent triggers of the same operation can
	// capture different bindings before either fold claims under the lock,
	// and a stale ref must never deliver on a second topic (#954).
	if c == nil || c.webFoldDelivered(a.RequestID) ||
		h.webFoldDeliveredOnAnyApplicable(a.Project, a.Issue, a.RequestID) {
		h.eng.mu.Unlock()
		return
	}
	if ref.cardID != "" {
		if slot, ok := c.actionCardFor(ref.issue); ok && slot.ID == ref.cardID {
			c.setActionCardFor(ref.issue, fsActionCardSentinel, "")
		}
	}
	c.markWebFolded(a.RequestID)
	if err := h.eng.st.save(); err != nil {
		h.logf("intake: feishu 操作卡收尾标记未持久化: %s", errMessage(err, h.secrets))
	}
	h.eng.mu.Unlock()
	if ref.cardID == "" {
		// Legacy binding without a recorded action card: nothing to patch,
		// but the bound topic gets the one idempotent receipt.
		ctx, cancel := context.WithTimeout(context.Background(), fsWebFoldTimeout)
		defer cancel()
		key := "webfold-" + a.RequestID
		noticeID, err := h.cli.replyReceipt(ctx, ref.root, key, webFoldReceiptText(a))
		f := auditFact{Project: a.Project, Issue: a.Issue, Entry: auditEntryTopicReply,
			RequestID: key, MessageID: noticeID, Outcome: auditSent,
			Effect: "web action receipt (legacy binding, no card to fold)"}
		if err != nil {
			f.Outcome = auditFailed
			if fsOutcomeUnknown(err) {
				f.Outcome = auditUnconfirmed
			}
			f.Reason = errMessage(err, h.secrets)
			h.logf("intake: feishu Web 端操作回执未确认: %s", errMessage(err, h.secrets))
		}
		h.audit(f)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), fsWebFoldTimeout)
	defer cancel()
	base := auditFact{Project: a.Project, Issue: a.Issue, Entry: auditEntryCardPatch,
		RequestID: a.RequestID, MessageID: ref.cardID,
		Effect: "web fold action=" + a.Action}
	card := webActionResult(a)
	if err := h.cli.patchCard(ctx, ref.cardID, card.card()); err != nil {
		outcome := auditFailed
		if fsOutcomeUnknown(err) {
			outcome = auditUnconfirmed
		}
		f := base
		f.Outcome, f.Version = outcome, cardVersion(card.card())
		f.Reason = errMessage(err, h.secrets)
		f.Effect += " card patch failed; topic receipt still follows"
		h.audit(f)
		h.logf("intake: feishu 操作卡 Web 端收尾未确认: %s", errMessage(err, h.secrets))
	} else {
		f := base
		f.Outcome, f.Version = auditConfirmed, cardVersion(card.card())
		f.Effect += " card folded in place"
		h.audit(f)
	}
	// The receipt doubles as the patch's fallback, so it only confirms what
	// is always true — the web action itself took effect and no Feishu click
	// is needed; whether the old card's buttons were actually removed is
	// reported by the patch audit above, never pre-claimed here. It travels
	// with its own dedup key, so a provider-side replay of the same request
	// id never posts the line twice.
	text := webFoldReceiptText(a)
	key := "webfold-" + a.RequestID
	noticeID, err := h.cli.replyReceipt(ctx, ref.root, key, text)
	f := base
	f.Entry, f.RequestID, f.MessageID = auditEntryTopicReply, key, noticeID
	f.Outcome, f.Effect = auditSent, "web action receipt"
	if err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.audit(f)
		h.logf("intake: feishu Web 端操作回执未确认: %s", errMessage(err, h.secrets))
		return
	}
	h.audit(f)
}
