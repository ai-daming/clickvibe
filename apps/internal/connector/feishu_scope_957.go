package connector

// Feishu presentation of the #957 durable start groups: one stable per-start
// progress card in the original topic, rendered purely from the
// conversation's durable StartGroups receipt (connector-owned facts; this
// adapter owns display and delivery only). The stable send key derives from
// the group ID, so a restart, a replayed callback or a lost first send can
// never produce a second card for the same start — the provider's uuid
// dedup plus the audit recovery ledger keep exactly one card per group,
// like the per-issue progress card (#954).
//
// Every send is recorded through the existing audit attempt helpers: a
// failed or unconfirmed send keeps its fact and recovers through the same
// first-send ledger path as every other card, never repeating a delivered
// write.

import (
	"context"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fsScopeGroupSendKey derives the per-group stable send key: each start
// group's progress card is one distinct provider message with its own dedup
// uuid and audit RequestID, stable across restarts and callback replays.
func fsScopeGroupSendKey(root, group string) string {
	return "scopegroup-" + root + "/" + group
}

// fsScopeGroupSentinel is reserved in the group's card slot before any
// network step, exactly like the per-issue progress card: a restart or an
// unknown outcome can never produce a second send slot. Unlike the per-issue
// card, the first send itself is rebuilt by resending under the same stable
// uuid key — the provider dedups a replayed uuid to the already delivered
// message, so a lost or unknown first send recovers as the same card.
const fsScopeGroupSentinel = "-"

// scopeGroupCardFor reads the group's persisted card slot under eng.mu.
func (c *conversation) scopeGroupCardFor(groupID string) scopeCardSlot {
	if c.ScopeGroupCards == nil {
		return scopeCardSlot{}
	}
	return c.ScopeGroupCards[groupID]
}

// setScopeGroupCardFor writes the group's card slot under eng.mu.
func (c *conversation) setScopeGroupCardFor(groupID string, s scopeCardSlot) {
	if c.ScopeGroupCards == nil {
		c.ScopeGroupCards = map[string]scopeCardSlot{}
	}
	c.ScopeGroupCards[groupID] = s
}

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

// scopeItemStateLabel maps the shared Desk item vocabulary onto the bounded
// display label. Withdrawn is rendered separately: a withdrawn item never
// releases, whether it was already created or never attempted.
func scopeItemStateLabel(it ScopeItemOutcome) string {
	if it.Withdrawn {
		return "已撤回（不放行）"
	}
	switch it.State {
	case protocol.DeskItemPending:
		return "待开工"
	case protocol.DeskItemCreated:
		return "已创建"
	case protocol.DeskItemReused:
		return "已沿用"
	case protocol.DeskItemReleased:
		return "已放行"
	case protocol.DeskItemPartiallyReleased:
		return "部分放行"
	case protocol.DeskItemBlocked:
		return "受阻"
	default:
		return "状态未知"
	}
}

// scopeGroupCard renders one start group's progress card. retryRound is the
// conversation's current, still-valid round token when this group's own
// failed or interrupted round may be retried (StartDevelopment keeps the
// token valid on failure); a completed group carries no button. One button
// only, bound exactly like the original「开始开发」entry, so the existing
// ownership, signature, replay and expiry checks all apply unchanged.
// runtime maps each item's actual issue ID to its runtime display label
// (scopeRuntimeLabel, derived only from the durable progress facts); an
// issue with no entry falls back to its Desk opening-state label.
func (h *feishuHub) scopeGroupCard(root string, g StartGroup, retryRound string, runtime map[string]string) map[string]any {
	// A fully withdrawn group has nothing to resume: no retry entry, even
	// on a still-valid token.
	if g.WithdrawnOnly() {
		retryRound = ""
	}
	total := len(g.Items)
	created := g.CountCreated()
	released := g.CountReleased()
	withdrawn := 0
	open := 0
	for _, it := range g.Items {
		switch {
		case it.Withdrawn:
			withdrawn++
		case it.IssueID == "" || it.State == protocol.DeskItemPending:
			open++
		}
	}
	summary := "**本次开工共 " + strconv.Itoa(total) + " 项：已建 " + strconv.Itoa(created) +
		"，已放行 " + strconv.Itoa(released)
	if open > 0 {
		summary += "，待开工 " + strconv.Itoa(open)
	}
	if withdrawn > 0 {
		summary += "，撤回 " + strconv.Itoa(withdrawn)
	}
	summary += "。**"

	lines := []string{summary}
	for _, it := range g.Items {
		line := "- " + clipRunes(it.LocalID, 40) + "："
		if it.IssueID != "" {
			line += "#" + clipRunes(it.IssueID, 40)
			if it.Reused {
				line += "（沿用）"
			}
			line += " "
		}
		// A released item's live state is the actual issue's authoritative
		// progress (#957): 待领取 before the first confirmed tick, then the
		// last stage (执行中，待拍板，已完成). The Desk opening label keeps
		// governing items not yet released and withdrawn ones.
		if label, ok := runtime[it.IssueID]; ok && it.State == protocol.DeskItemReleased && !it.Withdrawn {
			line += label
		} else {
			line += scopeItemStateLabel(it)
		}
		if len(it.DependsOn) > 0 {
			line += "｜依赖：" + clipRunes(strings.Join(it.DependsOn, "、"), 120)
		}
		lines = append(lines, line)
	}
	template := "green"
	switch g.Phase {
	case RoundFailed:
		template = "red"
	case RoundRunning:
		template = "orange"
	}
	if g.Reason != "" && g.Phase != RoundDone {
		lines = append(lines, "中断原因："+clipRunes(g.Reason, 300))
	}
	recovery := ""
	switch {
	case g.Phase == RoundDone:
		recovery = "本次开工已全部完成；各工单的后续进展在各自的进展卡片中更新。"
	case retryRound != "":
		recovery = "已建和已放行的结果保持不变；点击下方按钮按原范围继续，未完成的事项接着处理，已撤回的项不会放行。"
	default:
		recovery = "已建和已放行的结果保持不变；请在本话题继续发送消息，讨论收敛后会收到新的「开始开发」入口，未完成的事项按最新范围继续。"
	}
	lines = append(lines, recovery)

	elements := []any{map[string]any{"tag": "markdown", "content": strings.Join(lines, "\n\n")}}
	if g.Phase != RoundDone && retryRound != "" {
		bind := cardBind{App: h.cfg.AppID, Project: h.cfg.Project, Root: root,
			Round: retryRound, Action: "start"}.signed(h.cfg.AppSecret)
		elements = append(elements, cardButton("start_dev_btn", "继续开工", bind, false))
	}
	elements = append(elements, map[string]any{"tag": "markdown",
		"content": "若卡片未启用，请到 Web Console 该会话操作。"})
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "开工进度"},
			"template": template,
		},
		"body": map[string]any{"elements": elements},
	}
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

// notifyScopeCardsAfterRound reconciles every #957 card this round may
// have durably changed, against the conversation's durable facts:
//
//   - every durable start group whose rendered content differs from its
//     recorded card slot: the version-gated sendScopeGroupCard diffs the
//     freshly rendered card against the slot's confirmed version, so a
//     natural-language resume or withdrawal patches the previously sent
//     card in place, an unchanged receipt performs no write (no
//     re-delivery on ordinary follow-ups or replayed callbacks), and an
//     OLDER group whose withdrawal or retry validity changed after the
//     DevRound was cleared (replacement, pause) is still caught — the
//     durable diff over all groups never relies on a newest/still-active
//     lookup.
//   - the「开始开发」card slot: when the recorded card's round token is no
//     longer the conversation's valid one (replaced by a newer converged
//     round, cleared by a follow-up, or paused), the old card is patched
//     once to its read-only expired rendering, so a superseded entry never
//     keeps offering a dead button next to a live one.
//
// The send target is the conversation's durable root (a P2P conversation's
// first topic anchor), never this job's message root: every card of the
// conversation lives in the original topic.
func (h *feishuHub) notifyScopeCardsAfterRound(chat, root, user string) {
	c := h.feishuConvForJob(chat, root, user)
	if c == nil {
		return
	}
	if c.Root != "" {
		root = c.Root
	}
	convID := c.ID
	h.eng.mu.Lock()
	// The durable diff (#957): every group is re-rendered and version-gated
	// inside sendScopeGroupCard, so exactly the groups whose receipts (or
	// whose retry validity against the current DevRound) changed get
	// patched — including an older group a newest/still-active lookup
	// would miss after the DevRound was cleared.
	var gids []string
	for _, g := range c.StartGroups {
		if g.Single {
			continue // a classic single-item start owns no #957 start card (#958)
		}
		gids = append(gids, g.ID)
	}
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
	for _, gid := range gids {
		h.sendScopeGroupCard(convID, root, gid, "")
	}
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
// the start-entry role entirely: it was re-claimed as an issue's progress
// card — the start display's own promise — or journalled as the pending
// start's recovery card (#954). Such a card is never patched to the expired
// rendering; the start-entry slot just retires. Caller holds eng.mu.
func startCardRetiredLocked(c *conversation, slot startCardSlot) bool {
	if slot.ID == "" {
		return false
	}
	if slot.ID == c.ProgressCardID || slot.ID == c.PendingStartCard {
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

// sendScopeGroupCard delivers the exact named start group's progress card —
// never the conversation-wide newest group — under its stable uuid key, and
// records every write through the existing audit attempt helpers (#957).
// The persisted per-group slot keeps exactly one provider card per group:
// the first send reserves the slot before any network (a restart or an
// unknown outcome can never reserve twice); a confirmed card is only ever
// patched in place, and only when the durable receipt actually changed —
// a same-group natural-language resume or a replayed callback whose receipt
// is unchanged performs no write at all. A failed or unknown first send
// keeps the reserved slot and rebuilds by resending under the same stable
// key, which the provider dedups to the already delivered card; the open
// audit attempt reconciles through the existing delivery recovery. A failed
// send never blocks the caller's own display path. Called outside every
// lock. groupID names the group exactly; an unknown or empty group sends
// nothing.
func (h *feishuHub) sendScopeGroupCard(convID, root, groupID, eventID string) {
	h.eng.mu.Lock()
	g, ok := h.scopeGroupForLocked(convID, groupID)
	if !ok || len(g.Items) == 0 {
		h.eng.mu.Unlock()
		return
	}
	var retry string
	cardID, shown := "", ""
	var runtime map[string]string
	if c := h.eng.st.st.Convs[convID]; c != nil {
		if !g.WithdrawnOnly() && c.DevRound != "" && c.DevRound == g.Round {
			retry = c.DevRound
		}
		slot := c.scopeGroupCardFor(g.ID)
		cardID, shown = slot.ID, slot.Version
		// The runtime display labels derive only from the durable progress
		// facts (#957): 待领取 before the first confirmed tick, then each
		// issue's last authoritative stage. Derived under the same lock that
		// read the receipt, so the rendered card is self-consistent.
		for _, it := range g.Items {
			if it.IssueID == "" {
				continue
			}
			if runtime == nil {
				runtime = map[string]string{}
			}
			runtime[it.IssueID] = c.scopeRuntimeLabel(it.IssueID)
		}
		if cardID == "" {
			// Reserve the slot before any network, like the per-issue
			// progress card: from now on a restart, an unknown outcome or a
			// crash can never produce a second first-send slot for this
			// group; recovery resends under the same stable uuid key.
			c.setScopeGroupCardFor(g.ID, scopeCardSlot{ID: fsScopeGroupSentinel})
			if err := h.eng.st.save(); err != nil {
				c.setScopeGroupCardFor(g.ID, scopeCardSlot{}) // nothing was sent; a later trigger may try again
				h.eng.mu.Unlock()
				h.logf("intake: feishu 开工进度卡片未持久化，首发取消: %s", errMessage(err, h.secrets))
				return
			}
		}
	}
	h.eng.mu.Unlock()

	card := h.scopeGroupCard(root, g, retry, runtime)
	version := cardVersion(card)
	key := fsScopeGroupSendKey(root, g.ID)
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	if validFsID(cardID) && cardID != fsScopeGroupSentinel {
		// The card exists and is confirmed: patch it in place, and only when
		// the receipt changed. A callback retry or an unrelated message round
		// on an unchanged group performs no write at all (#957).
		if version == shown {
			return
		}
		f := auditFact{Project: h.cfg.Project, Entry: auditEntryScopeGroupPatch, RequestID: key,
			MessageID: cardID, Version: version, Outcome: auditConfirmed, Effect: "scopegroup=" + g.ID}
		att := h.beginAttempt(auditAttemptMeta{Kind: "scopegroup_patch", ConvID: convID, Target: cardID,
			RequestID: key}, f)
		err := h.cli.patchCard(ctx, cardID, card)
		if err != nil {
			f.Outcome = auditFailed
			if fsOutcomeUnknown(err) {
				f.Outcome = auditUnconfirmed
			}
			f.Reason = errMessage(err, h.secrets)
			h.finishAttempt(att, f)
			// shown keeps naming the last provably rendered content, so the
			// next trigger still sees the difference and recovers the card
			// in place — exactly like the per-issue progress patch.
			h.logf("intake: feishu 开工进度卡片更新未确认: %s", errMessage(err, h.secrets))
			return
		}
		h.finishAttempt(att, f)
		h.eng.mu.Lock()
		if c := h.eng.st.st.Convs[convID]; c != nil {
			c.setScopeGroupCardFor(g.ID, scopeCardSlot{ID: cardID, Version: version})
			_ = h.eng.st.save()
		}
		h.eng.mu.Unlock()
		return
	}
	// First send (or its rebuild): the stable uuid key rides the provider's
	// dedup, so even an unknown earlier attempt cannot turn this resend into
	// a second card — the same key resolves to the same message.
	f := auditFact{Project: h.cfg.Project, Entry: auditEntryScopeGroupSend, RequestID: key,
		Version: version, Outcome: auditSent, Effect: "scopegroup=" + g.ID}
	att := h.beginAttempt(auditAttemptMeta{Kind: "scopegroup_send", ConvID: convID, Target: root,
		RequestID: key}, f)
	id, err := h.cli.sendCard(ctx, root, key, card)
	if err == nil && (!validFsID(id) || id == root) {
		err = failf("feishu 开工进度卡片首发", "服务返回非法消息号")
	}
	f.MessageID = id
	if err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		// The reserved slot stays; the open attempt reconciles through the
		// existing delivery recovery and the next trigger rebuilds under the
		// same stable key. The caller's own display path is never blocked.
		h.logf("intake: feishu 开工进度卡片发送失败：%s", errMessage(err, h.secrets))
		return
	}
	h.finishAttempt(att, f)
	h.eng.mu.Lock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		c.setScopeGroupCardFor(g.ID, scopeCardSlot{ID: id, Version: version})
		if err := h.eng.st.save(); err != nil {
			// The card exists with this id; in-memory state keeps patching it,
			// and the persisted slot still forbids a second first-send slot
			// after a restart (the reconciler reads it for confirmation).
			h.logf("intake: feishu 开工进度卡片消息号未持久化: %s", errMessage(err, h.secrets))
		}
	}
	h.eng.mu.Unlock()
	h.recordCardFSRef(convID, h.cfg.Project, "", id, "start", false)
}

// refreshScopeGroupsForIssue re-renders exactly the start groups whose
// durable receipts contain this actual issue (#957), after a confirmed
// progress tick changed its runtime fact. Called outside every lock after
// onProgress's own bounded network step; each group's send is version-gated
// inside sendScopeGroupCard, so an unchanged group performs no write and a
// changed group is patched in place — never a second card. A reused issue
// shared by two starts patches every group that references it, so both
// cards stay truthful. The original per-issue progress cards are untouched:
// their own writer remains onProgress. Never blocks and never sends for an
// unknown conversation or an issue bound to no group.
func (h *feishuHub) refreshScopeGroupsForIssue(convID, issue string) {
	h.eng.mu.Lock()
	var root string
	var gids []string
	if c := h.eng.st.st.Convs[convID]; c != nil && issue != "" {
		root = c.Root
		for _, g := range c.StartGroups {
			if g.Single {
				continue // a classic single-item start owns no #957 start card (#958)
			}
			for _, it := range g.Items {
				if it.IssueID == issue {
					gids = append(gids, g.ID)
					break
				}
			}
		}
	}
	h.eng.mu.Unlock()
	if root == "" {
		return
	}
	for _, gid := range gids {
		h.sendScopeGroupCard(convID, root, gid, "")
	}
}
