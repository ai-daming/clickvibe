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
func (h *feishuHub) scopeGroupCard(root string, g StartGroup, retryRound string) map[string]any {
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
		line += scopeItemStateLabel(it)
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

// lastGroup reads the conversation's newest durable start group under the
// engine lock: the fact source for every partial-success display (#957).
func (h *feishuHub) lastGroup(convID string) (StartGroup, bool) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := h.eng.st.st.Convs[convID]
	if c == nil || len(c.StartGroups) == 0 {
		return StartGroup{}, false
	}
	return c.StartGroups[len(c.StartGroups)-1], true
}

// feishuConvForJob resolves the conversation TalkByFeishu would route this
// job to, with exactly the same lookup, or "" when none exists yet.
func (h *feishuHub) feishuConvForJob(chat, root, user string) *conversation {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.lockedConversation("", h.cfg.Project, user, chat, root)
}

// notifyNewScopeGroupCard sends the per-start progress card when this round
// produced a durable start group the conversation did not have before —
// including the first natural-language authorized start, which has no
// previous card to patch at all (#957). The stable group key keeps exactly
// one card per group; an unchanged newest group sends nothing, so ordinary
// follow-up messages never re-deliver an old start's card.
func (h *feishuHub) notifyNewScopeGroupCard(chat, root, user, before string) {
	c := h.feishuConvForJob(chat, root, user)
	if c == nil {
		return
	}
	h.eng.mu.Lock()
	var gid string
	if len(c.StartGroups) > 0 {
		gid = c.StartGroups[len(c.StartGroups)-1].ID
	}
	h.eng.mu.Unlock()
	if gid == "" || gid == before {
		return
	}
	h.sendScopeGroupCard(c.ID, root, "")
}

// sendScopeGroupCard delivers the stable per-start progress card for the
// conversation's newest durable start group, if any, and records the send
// through the existing audit attempt helpers. The stable key keeps one card
// per group across restarts and replays; a failed send keeps its fact and
// never blocks the caller's own display path. Called outside every lock.
func (h *feishuHub) sendScopeGroupCard(convID, root, eventID string) {
	h.eng.mu.Lock()
	var g *StartGroup
	var retry string
	if c := h.eng.st.st.Convs[convID]; c != nil && len(c.StartGroups) > 0 {
		last := c.StartGroups[len(c.StartGroups)-1]
		g = &last
		if !last.WithdrawnOnly() && c.DevRound != "" && c.DevRound == last.Round {
			retry = c.DevRound
		}
	}
	h.eng.mu.Unlock()
	if g == nil || len(g.Items) == 0 {
		return
	}
	key := fsScopeGroupSendKey(root, g.ID)
	card := h.scopeGroupCard(root, *g, retry)
	f := auditFact{Project: h.cfg.Project, Entry: auditEntryStartCard, RequestID: key,
		Version: cardVersion(card), Outcome: auditSent, Effect: "scopegroup=" + g.ID}
	att := h.beginAttempt(auditAttemptMeta{Kind: "card_send", ConvID: convID, Target: root, RequestID: key}, f)
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	id, err := h.cli.sendCard(ctx, root, key, card)
	f.MessageID = id
	if err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		h.logf("intake: feishu 开工进度卡片发送失败：%s", errMessage(err, h.secrets))
		return
	}
	h.finishAttempt(att, f)
	h.recordCardFSRef(convID, h.cfg.Project, "", id, "start", false)
}
