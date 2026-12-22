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
)

// actionCardRef is the exact card generation captured before the desk
// write: patching by message id is generation-bound, so a card sent after
// the capture (a newer status announcement) is never folded by mistake.
type actionCardRef struct {
	convID, cardID, key, root string
}

// captureActionCard records the pending action card of the issue's original
// topic before the caller's desk write. A nil result means nothing to sync
// (no binding, or every bound conversation already folded — the persistent
// sentinel keeps a restart from receipting again). A non-empty cardID names
// the exact foldable generation; an empty cardID marks a legacy binding:
// the fold then receipts the topic without patching, never an error.
func (h *feishuHub) captureActionCard(project, issue string) *actionCardRef {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	var plain, with *conversation
	for _, c := range h.eng.st.st.Convs {
		if c.Kind != "feishu" || c.Reused || c.Root == "" || c.Project != project || c.IssueID != issue ||
			!h.eng.fsBotMatch(c) || (h.cfg.socketChat != "" && h.cfg.socketChat != c.Chat) {
			continue
		}
		if c.ActionCardID != "" && c.ActionCardID != fsActionCardSentinel {
			with = c
			break
		}
		if c.ActionCardID == "" && plain == nil {
			plain = c
		}
	}
	if with == nil {
		if plain == nil {
			return nil
		}
		// Bound topic but no recorded card id: legacy binding degrade —
		// receipt only, never a patch. A sentinel-only binding (already
		// folded) is neither: it stays silent.
		h.audit(auditFact{Project: project, Issue: issue, Entry: auditEntryCardPatch,
			Outcome: auditSkipped, Reason: "no_pending_action_card",
			Effect: "legacy binding without action card id"})
		return &actionCardRef{convID: plain.ID, root: plain.Root}
	}
	return &actionCardRef{convID: with.ID, cardID: with.ActionCardID, key: with.ActionCardKey, root: with.Root}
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
// deduped topic receipt (keyed by the action's request id, so the provider
// itself dedups a replay inside its uuid window). The claim below makes a
// repeated trigger, a concurrent sibling action or a restart fold and
// receipt exactly once per card generation.
func (h *feishuHub) webActionFold(ref *actionCardRef, a protocol.Action) {
	if ref == nil {
		return // no binding, or already folded: stay silent, never receipt twice
	}
	if ref.cardID == "" {
		// Legacy binding without a recorded action card: nothing to patch,
		// but the bound topic still gets one idempotent receipt (the
		// provider dedups replays inside its uuid window).
		key := "webfold-" + a.RequestID
		ctx, cancel := context.WithTimeout(context.Background(), fsWebFoldTimeout)
		defer cancel()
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
	// Claim this generation: only when the conversation still carries the
	// captured card id does this fold own it; a newer generation (or an
	// already-folded sentinel) stays untouched.
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[ref.convID]
	if c == nil || c.ActionCardID != ref.cardID {
		h.eng.mu.Unlock()
		return
	}
	c.ActionCardID, c.ActionCardKey = fsActionCardSentinel, ""
	if err := h.eng.st.save(); err != nil {
		h.logf("intake: feishu 操作卡收尾标记未持久化: %s", errMessage(err, h.secrets))
	}
	h.eng.mu.Unlock()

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
