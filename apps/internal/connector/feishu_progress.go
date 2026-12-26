package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// One progress status card per issue, maintained in the issue's original
// Feishu topic. The Server serializes ticks per issue and invokes the
// callback outside every lock, so onProgress simply renders one bounded
// synchronous update: it never holds eng.mu or the delivery lock across a
// network request and never retries on its own.

const (
	fsProgressThrottle   = 30 * time.Second // minimum spacing for same-stage pulse updates
	fsProgressSentinel   = "-"              // persisted before the first POST; a restart can never repost
	fsProgressStageRunes = 64               // stage is a short protocol label
	fsProgressPulseRunes = 600              // one bounded pulse line

	fsProgressMemberRunes = 96 // one bounded member line
	fsProgressIDRunes     = 40 // a member id on the card
	fsProgressAtRunes     = 32 // the compact activity time
	// fsProgressMilestoneRunes bounds one milestone line (time + actor +
	// summary); fsProgressPanelMax bounds the whole recent flow, so the
	// folded panel can never flood the card however chatty the stream is.
	fsProgressMilestoneRunes = 96
	fsProgressPanelMax       = 8
	fsPanelHeading           = "里程碑动态"
	// fsProgressEndedLines is the bounded cap on ended history rows. The
	// issue requires every active member — Lead, each independent Worker,
	// every queued Worker and the Reviewer — to render individually, so
	// active rows are never capped by a row count; only the ended history
	// folds into a remaining-count line once this cap is spent.
	fsProgressEndedLines = 12
	// fsProgressCardBytes is the provider's published size budget for one
	// interactive card's JSON: Feishu rejects a card whose content exceeds
	// 30000 bytes (消息卡片 30KB 上限, open.feishu.cn message-card docs).
	// The renderer marshals its own exact card JSON — skeleton, header,
	// escaping, both omission notices and the footer links included — and
	// folds member rows until the payload fits, so the card stays
	// representable whatever the roster. The live HTTP boundary was not
	// measured in this sandbox — the provider host is unreachable from the
	// test network — so the enforcement sits at the documented value.
	fsProgressCardBytes = 30000
)

// onProgress is the frozen OnProgress callback. Different issues may run
// concurrently; per-issue order is the Server's contract. Each call performs
// at most one bounded network step: POST the first card, or PATCH the single
// existing one.
func (h *feishuHub) onProgress(project, issue string, s protocol.ProgressSummary, started bool) {
	if project != h.cfg.Project || issue == "" {
		return
	}
	h.eng.mu.Lock()
	c := h.topicTargetLocked(project, issue)
	if c == nil || (c.ProgressCardID == "" && !started) || c.ProgressCardID == fsProgressSentinel {
		// No reachable original topic, nothing may create the card yet, or
		// a first send already happened (badly or well): never POST again.
		h.eng.mu.Unlock()
		return
	}
	cardID, cid, root := c.ProgressCardID, c.ID, c.Root
	// progLast is the last summary this card actually rendered (successful
	// sends and patches only); progAt is the last attempt time either way.
	// The throttle key includes the proposal brief: a proposal replaced or
	// cleared on an otherwise unchanged stage is a decision-relevant change
	// that must re-render at once, never be swallowed by the same-stage
	// pulse window while other todos coexist.
	last, shown, at := c.progLast, c.progShown, c.progAt
	uncertain := c.progUncertain
	now := h.eng.st.now()
	keyShown := s.Stage == shown.Stage && s.NeedsAction == shown.NeedsAction &&
		s.Terminal == shown.Terminal && protocol.EqualProposal(s.Proposal, shown.Proposal)
	// An unconfirmed patch outcome (fsOutcomeUnknown) leaves the card's real
	// content unknown: Feishu may have applied the attempted summary while
	// progShown still names the older one, so neither progShown nor the
	// same-stage key derived from it can vouch for the card. While uncertain,
	// only an identical re-attempt inside the throttle window is skipped —
	// bounded, content-identical, never a new business decision and never a
	// replacement card — and every other authoritative tick re-renders in
	// place, so the latest authoritative summary converges onto the card
	// even when it equals the stale progShown (a proposal ended through
	// another entry while the card may still carry its buttons), and even
	// when the summary changes again within 30s of the lost attempt (the
	// old attempt must not block the new proposal from rendering).
	if uncertain && s.Equal(last) && now.Sub(at) < fsProgressThrottle {
		h.eng.mu.Unlock()
		return
	}
	if !uncertain && (s.Equal(shown) || (now.Sub(at) < fsProgressThrottle && (s.Equal(last) || keyShown))) {
		// The card already shows this content, this exact content was just
		// attempted, or it is a same-stage pulse inside the throttle window:
		// nothing to render. A definitely failed patch never updates
		// progShown, so the next tick still sees the difference and recovers
		// the card in place after the throttle spacing.
		h.eng.mu.Unlock()
		return
	}
	if cardID == "" {
		// Persist the reserved sentinel before any network: from now on a
		// restart, an unknown outcome or a bad message id can never produce
		// a second card.
		c.ProgressCardID = fsProgressSentinel
		if err := h.eng.st.save(); err != nil {
			c.ProgressCardID = "" // nothing was sent; a later tick may try again
			h.eng.mu.Unlock()
			h.logf("intake: feishu 进展卡片未持久化，首发取消: %s", errMessage(err, h.secrets))
			return
		}
	}
	h.eng.mu.Unlock()

	// The single bounded network step runs outside every lock.
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	if cardID == "" {
		card := h.progressCard(issue, s, root)
		f := auditFact{Project: project, Issue: issue, Entry: auditEntryProgressSend,
			RequestID: "progress-" + root, Version: cardVersion(card),
			Outcome: auditSent, Effect: "stage=" + s.Stage}
		att := h.beginAttempt(auditAttemptMeta{Kind: "progress_send", ConvID: cid, Target: root,
			RequestID: "progress-" + root}, f)
		id, err := h.cli.sendCard(ctx, root, "progress-"+root, card)
		if err == nil && (!validFsID(id) || id == root) {
			err = failf("feishu 进展卡片首发", "服务返回非法消息号")
		}
		f.MessageID = id
		if err != nil {
			f.Outcome = auditFailed
			if fsOutcomeUnknown(err) {
				f.Outcome = auditUnconfirmed
			}
			f.Reason = errMessage(err, h.secrets)
			h.finishAttempt(att, f)
			h.logf("intake: feishu 进展卡片首发未确认: %s", errMessage(err, h.secrets))
			return
		}
		h.finishAttempt(att, f)
		h.eng.mu.Lock()
		defer h.eng.mu.Unlock()
		if c := h.eng.st.st.Convs[cid]; c != nil {
			c.ProgressCardID = id
			c.progLast, c.progShown, c.progAt = copyProgress(s), copyProgress(s), now
		}
		if err := h.eng.st.save(); err != nil {
			// The card exists with this id; in-memory updates keep patching
			// it until the process exits, and the persisted sentinel still
			// forbids a repost after a restart.
			h.logf("intake: feishu 进展卡片消息号未持久化: %s", errMessage(err, h.secrets))
		}
		return
	}
	card := h.progressCard(issue, s, root)
	f := auditFact{Project: project, Issue: issue, Entry: auditEntryProgressEdit,
		RequestID: "progress-" + root, MessageID: cardID, Version: cardVersion(card),
		Outcome: auditConfirmed, Effect: "stage=" + s.Stage}
	att := h.beginAttempt(auditAttemptMeta{Kind: "progress_patch", ConvID: cid, Target: cardID,
		RequestID: "progress-" + root}, f)
	if err := h.cli.patchCard(ctx, cardID, card); err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		h.logf("intake: feishu 进展卡片更新未确认: %s", errMessage(err, h.secrets))
		// A definite failure keeps the card content: progShown stays the last
		// rendered summary, so the next authoritative tick — even with the
		// identical summary — still sees a difference and recovers the card
		// in place after the throttle spacing. An unconfirmed outcome may
		// instead have applied the attempt on the provider: progUncertain
		// then suspends the identical-summary skip until one patch confirms
		// again, so the latest authoritative summary always corrects the
		// card in place.
		h.markProgressAttempt(cid, s, now, fsOutcomeUnknown(err))
		return
	}
	h.finishAttempt(att, f)
	h.markProgress(cid, s, now)
}

// markProgress records one successfully rendered summary: progLast and
// progShown then drive the identical-summary skip, progAt the throttle
// spacing, and a confirmed render ends any earlier uncertainty.
func (h *feishuHub) markProgress(convID string, s protocol.ProgressSummary, at time.Time) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		c.progLast, c.progShown, c.progAt = copyProgress(s), copyProgress(s), at
		c.progUncertain = false
	}
}

// markProgressAttempt records a failed attempt's time and content without
// touching the rendered summary. An unconfirmed outcome sets progUncertain,
// because the provider may have applied the attempt; a definite failure
// never clears an existing uncertainty — after an unknown answer the card's
// real content stays unknown no matter how many later attempts fail
// outright, and only a confirmed render (markProgress) may end it.
func (h *feishuHub) markProgressAttempt(convID string, s protocol.ProgressSummary, at time.Time, unknown bool) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		c.progLast, c.progAt = copyProgress(s), at
		if unknown {
			c.progUncertain = true
		}
	}
}

// copyProgress detaches the stored last summary from the caller's slice:
// the equivalence comparison must see the content as it was sent, never a
// view the next tick can mutate in place. An empty list normalizes to nil;
// ProgressSummary.Equal treats nil and empty as the same content.
func copyProgress(s protocol.ProgressSummary) protocol.ProgressSummary {
	if len(s.Members) == 0 {
		s.Members = nil
	} else {
		s.Members = append([]protocol.MemberProgress(nil), s.Members...)
	}
	if len(s.Milestones) == 0 {
		s.Milestones = nil
	} else {
		s.Milestones = append([]protocol.ProgressMilestone(nil), s.Milestones...)
	}
	return s
}

// progressCard renders the status card from safe business facts only: the
// issue number, stage, pulse, per-member display lines and the existing
// issue/PR links. No buttons, no free-form platform detail.
func (h *feishuHub) progressCard(issue string, s protocol.ProgressSummary, root string) map[string]any {
	color, action := "blue", "当前无需你操作"
	switch {
	case s.Terminal:
		// The closed end state must be unmistakable at a glance: a green
		// header and a plain completion banner.
		color, action = "green", "✅ 任务已完成"
	case s.NeedsAction:
		color, action = "orange", "需要你拍板"
	}
	md := "阶段：" + clipRunes(strings.TrimSpace(s.Stage), fsProgressStageRunes)
	if pulse := strings.TrimSpace(s.Pulse); pulse != "" {
		md += "\n" + clipRunes(pulse, fsProgressPulseRunes)
	}
	if at := clipRunes(strings.TrimSpace(s.ActiveAt), fsProgressAtRunes); at != "" {
		md += "\n最近活跃 " + at
	}
	md += "\n" + action
	// The open body proposal renders inline with its two signed decision
	// buttons, reusing the standalone proposal card's excerpt bounds, copy
	// and binding rules (digest = the proposal's own version token, the
	// original proposer authorizes at run time). Ordinary replies never
	// decide; the buttons live on this card only while this exact proposal
	// version is still the open one.
	extra := h.proposalButtons(issue, s, root, &md)
	// The newest milestone surfaces in the default body — compact one-liner:
	// time + actor + summary — never more than one line however many events
	// the Server projects.
	if len(s.Milestones) > 0 {
		if l := milestoneText(s.Milestones[0]); l != "" {
			md += "\n最新进展 " + l
		}
	}
	// The member block folds rows — ended history first, active rows only
	// as the last resort — until the exact encoded card JSON fits the
	// measured provider budget. compose is the single authoritative
	// composition: sizing and rendering assemble the identical markdown,
	// heading, both omission notices and footer links included, so the
	// measured bytes are the emitted bytes. Links render last so the
	// one-click destinations stay at the foot of the card.
	links := progressLinks(s)
	compose := func(block string) string {
		m := md
		if block != "" {
			m += "\n" + block
		}
		if links != "" {
			m += "\n" + links
		}
		return m
	}
	md = compose(memberBlock(s.Members, func(block string) int {
		return progressCardSize(issue, color, compose(block), extra)
	}, fsProgressCardBytes))
	return renderProgressCard(issue, color, md, extra, milestonePanel(issue, color, md, extra, s.Milestones))
}

// proposalButtons renders the open body proposal's section onto the
// progress card body and returns the two signed decision buttons plus the
// fallback guidance as the card's extra elements. prop nil or tokenless
// means no decision entry: the markdown stays untouched and no button is
// ever rendered without an exact proposal token to bind to.
func (h *feishuHub) proposalButtons(issue string, s protocol.ProgressSummary, root string, md *string) []any {
	prop := s.Proposal
	if prop == nil || prop.ID == "" {
		return nil
	}
	var lines []string
	if prop.Reason != "" {
		lines = append(lines, "原因："+clipRunes(prop.Reason, protocol.ProgressProposalReasonRunes))
	}
	lines = append(lines,
		"提议标题："+clipRunes(prop.Title, protocol.ProgressProposalTitleRunes),
		"提议正文：\n"+clipRunes(prop.Body, protocol.ProgressProposalBodyRunes),
		"只有下方按钮会确认或拒绝；普通回复不构成确认。")
	*md += "\n\n**正文修改提案待确认**\n" + strings.Join(lines, "\n")
	sign := func(action string) cardBind {
		return cardBind{App: h.cfg.AppID, Project: h.cfg.Project, Issue: issue,
			Root: root, Status: clipRunes(prop.Status, protocol.ProgressProposalStatusRunes),
			Digest: prop.ID, Action: action}.signed(h.cfg.AppSecret)
	}
	return []any{
		cardButton("adopt_body_btn", "采纳修改", sign("adopt_body"), false),
		cardButton("reject_body_btn", "拒绝修改", sign("reject_body"), false),
		map[string]any{"tag": "markdown", "content": "若卡片未启用，请到 Web Console 这张工单操作。"},
	}
}

// milestonePanel renders the default-collapsed Feishu Schema 2.0
// collapsible_panel holding the recent milestone flow (latest first, at
// most fsProgressPanelMax lines). Every line is pre-sanitized, so the panel
// carries no markdown structure a hostile field could forge. The panel is
// sized against the exact encoded card JSON — skeleton, heading and the
// latest-milestone body line included — and folds from the tail; when even
// one line cannot fit, or every milestone sanitizes empty, the panel is
// omitted whole and the main progress card stays untouched.
func milestonePanel(issue, color, md string, extra []any, milestones []protocol.ProgressMilestone) map[string]any {
	if len(milestones) == 0 {
		return nil
	}
	skeleton := cardJSON(renderProgressCard(issue, color, md, extra, map[string]any{
		"tag": "collapsible_panel", "expanded": false,
		"header":   map[string]any{"title": map[string]any{"tag": "markdown", "content": ""}},
		"elements": []any{map[string]any{"tag": "markdown", "content": ""}},
	}))
	if skeleton == nil {
		return nil
	}
	head := encodedLen("**" + fsPanelHeading + "**")
	measure := func(content string) int {
		return len(skeleton) + head + encodedLen(content)
	}
	lines := make([]string, 0, len(milestones))
	for _, m := range milestones {
		if l := milestoneText(m); l != "" {
			lines = append(lines, "- "+l)
		}
	}
	shown := min(len(lines), fsProgressPanelMax)
	for shown > 0 && measure(strings.Join(lines[:shown], "\n")) > fsProgressCardBytes {
		shown--
	}
	if shown == 0 {
		return nil
	}
	return map[string]any{
		"tag":      "collapsible_panel",
		"expanded": false,
		"header":   map[string]any{"title": map[string]any{"tag": "markdown", "content": "**" + fsPanelHeading + "**"}},
		"elements": []any{map[string]any{"tag": "markdown", "content": strings.Join(lines[:shown], "\n")}},
	}
}

// progressCardSize reports the exact encoded size of the card JSON for the
// given markdown body without marshalling the whole card: the skeleton's
// cost with an empty body plus the body's escaped cost. Map key order does
// not change the total length, so the arithmetic is exact.
func progressCardSize(issue, color, md string, extra []any) int {
	skeleton := cardJSON(renderProgressCard(issue, color, "", extra, nil))
	if skeleton == nil {
		return fsProgressCardBytes + 1
	}
	return len(skeleton) + encodedLen(md)
}

// encodedLen reports the exact number of bytes json.Marshal spends on the
// string's escaped contents, without the surrounding quotes. JSON string
// escaping is additive across newline-separated valid strings, so the
// costs of independently escaped lines add up to the cost of the joined
// markdown.
func encodedLen(s string) int {
	b, _ := json.Marshal(s)
	return len(b) - 2
}

var (
	fsMemberHeading     = "成员动态："
	fsMemberHeadingCost = encodedLen(fsMemberHeading)
	fsNewlineCost       = encodedLen("\n")
)

// cardJSON encodes the exact payload the connector would hand to the
// provider. A map of plain strings cannot fail to marshal; the nil result
// on an unexpected failure measures as over budget upstream.
func cardJSON(card map[string]any) []byte {
	b, err := json.Marshal(card)
	if err != nil {
		return nil
	}
	return b
}

// renderProgressCard assembles the fixed card skeleton around the composed
// markdown body. md carries only safe business facts; panel, when non-nil,
// is the pre-sized default-collapsed milestone collapsible_panel appended
// after the body markdown.
func renderProgressCard(issue, color, md string, extra []any, panel map[string]any) map[string]any {
	elements := []any{map[string]any{"tag": "markdown", "content": md}}
	elements = append(elements, extra...)
	if panel != nil {
		elements = append(elements, panel)
	}
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "#" + issue + " 开发进展"},
			"template": color,
		},
		"body": map[string]any{"elements": elements},
	}
}

// fsMemberStateCN and fsMemberRoleCN are the fixed Chinese display
// vocabulary; unknown values fall back to a fixed neutral label, never to
// raw platform detail.
var fsMemberStateCN = map[string]string{
	"queued": "排队中", "running": "进行中", "idle": "等待中", "stopped": "已结束",
}

var fsMemberRoleCN = map[string]string{
	"lead": "负责", "worker": "开发", "reviewer": "审查",
}

// memberBlock renders the member block. Every active member — queued,
// running or idle — renders individually, in snapshot order; the issue
// never allows an active row to be dropped while the card is physically
// representable. The ended history shows up to fsProgressEndedLines rows
// and folds into one remaining-count line. As a measured last resort,
// when the whole encoded card would still exceed the provider card
// payload budget, rows fold from the tail — ended rows first, active rows
// only after every ended row is folded — sized against the exact encoded
// card JSON the measure callback reports (heading, both omission notices
// and the footer links included). Row costs are cumulative exact encoded
// costs, so each drop step is the smallest one that helps and the card
// lands within one row of the budget edge; the final block renders once.
func memberBlock(members []protocol.MemberProgress, measure func(block string) int, budget int) string {
	roster := memberRosterOf(members)
	if len(roster.active) == 0 && len(roster.ended) == 0 {
		return ""
	}
	// base is the exact card size with no member block; the candidate's
	// cost adds the newline joining the block to the markdown, the
	// heading, each row's cumulative escaped cost with its separators and
	// the applicable omission notices — additive, so never re-marshalled
	// per candidate.
	base := measure("")
	size := func(activeShown, endedShown int) int {
		cost := fsMemberHeadingCost
		if activeShown > 0 {
			cost += roster.activeCost[activeShown]
		}
		if endedShown > 0 {
			cost += roster.endedCost[endedShown]
		}
		if n := len(roster.active) - activeShown; n > 0 {
			cost += fsNewlineCost + encodedLen(activeOmission(n))
		}
		if n := len(roster.ended) - endedShown; n > 0 {
			cost += fsNewlineCost + encodedLen(endedOmission(n))
		}
		return base + fsNewlineCost + cost
	}
	activeShown := len(roster.active)
	endedShown := min(len(roster.ended), fsProgressEndedLines)
	for size(activeShown, endedShown) > budget && activeShown+endedShown > 0 {
		if endedShown > 0 {
			endedShown--
		} else {
			activeShown--
		}
	}
	if size(activeShown, endedShown) > budget {
		return ""
	}
	return roster.block(activeShown, endedShown)
}

// memberRoster holds the pre-rendered member lines split into the active
// roster and the ended history, so folding re-joins only the shown slice.
type memberRoster struct {
	active []string
	ended  []string
	// activeCost and endedCost hold cumulative encoded row costs:
	// activeCost[i] is the escaped cost of the first i rows joined by
	// newlines, so any shown prefix costs O(1) to size.
	activeCost []int
	endedCost  []int
}

func memberRosterOf(members []protocol.MemberProgress) memberRoster {
	var r memberRoster
	r.activeCost = append(r.activeCost, 0)
	r.endedCost = append(r.endedCost, 0)
	for _, m := range members {
		line := progressMemberLine(m)
		cost := encodedLen(line) + fsNewlineCost
		if m.State == "stopped" {
			r.ended = append(r.ended, line)
			r.endedCost = append(r.endedCost, r.endedCost[len(r.endedCost)-1]+cost)
		} else {
			r.active = append(r.active, line)
			r.activeCost = append(r.activeCost, r.activeCost[len(r.activeCost)-1]+cost)
		}
	}
	return r
}

// activeOmission and endedOmission are the two omission notices; both are
// part of the measured block, never an unmeasured suffix.
func activeOmission(n int) string { return fmt.Sprintf("…另有 %d 名活跃成员未展示", n) }

func endedOmission(n int) string { return fmt.Sprintf("…另有 %d 人已结束", n) }

// block joins the heading, the shown rows and both applicable omission
// notices — the identical composition memberBlock sizes.
func (r memberRoster) block(activeShown, endedShown int) string {
	parts := make([]string, 0, activeShown+endedShown+2)
	parts = append(parts, r.active[:activeShown]...)
	parts = append(parts, r.ended[:endedShown]...)
	if n := len(r.active) - activeShown; n > 0 {
		parts = append(parts, activeOmission(n))
	}
	if n := len(r.ended) - endedShown; n > 0 {
		parts = append(parts, endedOmission(n))
	}
	return fsMemberHeading + "\n" + strings.Join(parts, "\n")
}

// progressMemberLine renders one member: the fixed Chinese role and state
// labels, the verbatim safe id, whitelisted activity and elapsed time.
// Unknown role or state values never render the raw platform detail; they
// fall back to fixed neutral labels. Every field is bounded and every id
// stays markdown-inert without losing its distinct characters.
func progressMemberLine(m protocol.MemberProgress) string {
	role, ok := fsMemberRoleCN[m.Role]
	if !ok {
		role = "成员"
	}
	state, ok := fsMemberStateCN[m.State]
	if !ok {
		state = "其他"
	}
	parts := []string{
		safeLabel(role, 16),
		safeID(memberIDLabel(m.ID), fsProgressIDRunes),
		safeLabel(state, 16),
	}
	if a := protocol.SafeActivity(m.Activity); a != "" {
		parts = append(parts, safeLabel(a, 32))
	}
	if d := memberElapsed(m); d != "" {
		parts = append(parts, d)
	}
	line := "- " + strings.Join(parts, " · ")
	return clipRunes(line, fsProgressMemberRunes)
}

// memberElapsed renders the bounded elapsed time in compact Chinese units;
// a non-positive reading stays silent.
func memberElapsed(m protocol.MemberProgress) string {
	if m.ElapsedSeconds <= 0 {
		return ""
	}
	sec := m.ElapsedSeconds
	if sec < 60 {
		return fmt.Sprintf("%d秒", sec)
	}
	min := sec / 60
	if min < 60 {
		return fmt.Sprintf("%d分%02d秒", min, sec%60)
	}
	return fmt.Sprintf("%d小时%02d分", min/60, min%60)
}

// safeLabel keeps one fixed-copy or whitelisted card field to display-safe
// runes: it drops the markdown structure characters and newlines so no
// label can break out of its line, then bounds the length.
func safeLabel(s string, n int) string {
	clean := strings.Map(func(c rune) rune {
		switch c {
		case '[', ']', '(', ')', '`', '*', '_', '~', '\\', '<', '>', '\n', '\r', '\t', '|', ':', '/':
			return -1
		}
		return c
	}, s)
	return clipRunes(clean, n)
}

// memberIDLabel hides a path-like identifier entirely: an id carrying a
// path or scheme separator never renders verbatim, not even without the
// separators, so no host path or URL can leak through the member block.
func memberIDLabel(id string) string {
	if strings.ContainsAny(id, "/\\") {
		return "成员"
	}
	return id
}

// safeID keeps a member identifier display-safe while preserving it
// verbatim: every ordinary identifier character — underscores, hyphens,
// dots, spaces and all letters and digits — survives untouched, so two
// distinct ids can never collapse into one rendering. Only the characters
// that could forge markdown structure, carry a path or scheme separator,
// or break the line are dropped.
func safeID(s string, n int) string {
	clean := strings.Map(func(c rune) rune {
		switch c {
		case '[', ']', '(', ')', '`', '*', '~', '<', '>', '|', ':', '/', '\\':
			return -1
		}
		if c < 0x20 || c == 0x7f {
			return -1
		}
		return c
	}, s)
	return clipRunes(clean, n)
}

// milestoneText renders one sanitized milestone line: time + actor +
// summary joined by the fixed separator, every field stripped of markdown
// structure characters, newlines and control bytes, the whole line bounded.
// A milestone whose every field sanitizes empty renders nothing, so no
// degenerate line or empty panel can reach the card.
func milestoneText(m protocol.ProgressMilestone) string {
	var parts []string
	for _, p := range []string{
		safeMilestoneTime(m.At, fsProgressAtRunes),
		safeMilestone(m.Actor, 24),
		safeMilestone(m.Summary, fsProgressMilestoneRunes),
	} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return clipRunes(strings.Join(parts, " · "), fsProgressMilestoneRunes)
}

// safeMilestone keeps one milestone field display-safe: markdown structure
// characters, scheme and path separators and every control byte are dropped,
// so no field can forge a link, a path, card structure or a line break, then
// the length is bounded.
func safeMilestone(s string, n int) string {
	clean := strings.Map(func(c rune) rune {
		switch c {
		case '[', ']', '(', ')', '`', '*', '_', '~', '\\', '<', '>', '|', ':', '/', '\n', '\r', '\t':
			return -1
		}
		if c < 0x20 || c == 0x7f {
			return -1
		}
		return c
	}, s)
	return clipRunes(clean, n)
}

// safeMilestoneTime keeps the server-rendered compact activity time: digits,
// the date separator, the clock colon and spaces survive, every other byte
// is dropped, and the length is bounded.
func safeMilestoneTime(s string, n int) string {
	clean := strings.Map(func(c rune) rune {
		if c >= '0' && c <= '9' || c == '-' || c == ':' || c == ' ' {
			return c
		}
		return -1
	}, s)
	return clipRunes(clean, n)
}

// progressLinks renders the existing issue and PR links. Each destination
// is re-validated with the shared SafeLink check at rendering time and
// passes through verbatim; a link that fails the check renders no link
// rather than a rewritten or truncated destination.
func progressLinks(s protocol.ProgressSummary) string {
	var links []string
	if u := protocol.SafeLink(s.IssueURL); u != "" {
		links = append(links, "[查看工单]("+u+")")
	}
	if u := protocol.SafeLink(s.PRURL); u != "" {
		links = append(links, "[查看 PR]("+u+")")
	}
	return strings.Join(links, " ")
}
