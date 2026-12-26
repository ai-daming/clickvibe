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
	fsProgressThrottle    = 30 * time.Second // minimum spacing for same-stage pulse updates
	fsProgressSentinel    = "-"              // persisted before the first POST; a restart can never repost
	fsProgressStageRunes  = 64               // stage is a short protocol label
	fsProgressPulseRunes  = 600              // one bounded pulse line
	fsProgressMemberRunes = 96               // one bounded member line
	fsProgressIDRunes     = 40               // a member id on the card
	fsProgressAtRunes     = 32               // the compact activity time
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

// fsProgressHoldWait bounds how long onProgress waits behind the clicked
// start card's in-flight display patch before it proceeds anyway. It is a
// variable only so tests can trigger the expiry deterministically; product
// code never changes it.
var fsProgressHoldWait = fsNoticeTimeout + fsNoticeTimeout/2

// fsProgressSendKey derives the per-issue stable send key: each issue's
// progress card is a distinct provider message, so its dedup uuid — and the
// audit RequestID that records and later recovers the first send — must
// differ per card. Sharing "progress-<root>" across issues made the
// provider's uuid dedup collapse the second issue's first send onto the
// first issue's card.
func fsProgressSendKey(root, issue string) string {
	return "progress-" + root + "/" + issue
}

// claimStartProgressLocked reserves the issue's progress slot for the card
// the user actually clicked. It runs inside createGuarded's bind critical
// section (Engine.StartDevelopment passes the clicked card on the verified
// start request), in the same critical section that first publishes the
// confirmed local binding, so an asynchronous Server.started / snapshot
// onProgress(started=true) can never observe a bound issue with an empty
// slot and POST a second card into the original topic — however much of the
// round (statusItem read, remaining saves) still runs after the lock is
// released. A slot that is already reserved (sentinel or a racing first
// send) is left untouched. The claim persists with createGuarded's own
// saveLocked: a failed persist keeps the in-process claim (progress still
// patches the clicked card) but leaves nothing durable, so a restart falls
// back to the existing first-send path and the round reports the known
// created issue together with the persist failure.
func (e *Engine) claimStartProgressLocked(c *conversation, issue, msgID string) {
	if issue == "" || msgID == "" || c.progressCardIDFor(issue) != "" {
		return
	}
	c.setProgressCardIDFor(issue, msgID)
	c.progressAttemptFor(issue).hold = make(chan struct{})
}

// settleProgressHold closes the clicked start card's progress hold: the
// callback's own display patch has settled (confirmed, failed or unknown),
// so a waiting onProgress may now PATCH the claimed card — ordering the
// progress display after the start display in the ordinary case. The
// display outcome itself decides nothing here: an update failure only
// falls back to the topic notice and never produces a second card, because
// the slot was claimed for the clicked card regardless of the patch result.
func (h *feishuHub) settleProgressHold(convID, issue string) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := h.eng.st.st.Convs[convID]
	if c == nil {
		return
	}
	pt := c.progressAttemptFor(issue)
	if pt.hold != nil {
		close(pt.hold)
		pt.hold = nil
	}
}

// compensateStartOvertook restores the progress display when a hold wait
// budget expired while the start display patch was still in flight: in that
// window onProgress already PATCHed (or is PATCHing) the claimed card, and
// the late start display can land on the provider after that newer progress.
// The compensation re-applies the NEWEST progress render dispatched to the
// claimed card (dispSeq/dispSummary, recorded by the normal progress chain
// at every render decision) — never an expiry-time snapshot. It first waits
// — bounded by fsNoticeTimeout — for every in-flight render to settle, so
// the re-applied content is provably the newest locally known progress and
// can never regress a newer stage that already went out. It is one bounded
// patch of the existing message, never a second POST and never a re-run of
// the start action.
//
// Local guarantees (#954): no second POST ever; the start callback
// dispatches its display PATCH at most once (a not-yet-dispatched display
// yields outright, startDisplayYields); and among locally known writes the
// stale start display never remains the final content — after every
// dispatched render has settled, the compensation always carries the newest
// one, and later ticks keep converging on the newest content. NOT
// guaranteed: the provider-side arrival order between two writes dispatched
// concurrently stays undetermined (each write's own outcome — confirmed,
// failed or unknown — is reported via the audit attempt; a failed or unknown
// start display falls back to the topic notice); if renders keep arriving
// without pause the bounded wait expires and a still-newer tick converges
// the card afterwards.
func (h *feishuHub) compensateStartOvertook(convID, issue string) {
	deadline := time.Now().Add(fsNoticeTimeout)
	for {
		h.eng.mu.Lock()
		c := h.eng.st.st.Convs[convID]
		if c == nil {
			h.eng.mu.Unlock()
			return
		}
		cardID, root, project := c.progressCardIDFor(issue), c.Root, c.Project
		pt := c.progressAttemptFor(issue)
		if !pt.startOvertook {
			h.eng.mu.Unlock()
			return
		}
		if pt.inflight > 0 && time.Now().Before(deadline) {
			// A dispatched render has not settled yet; give it its own bounded
			// budget so the re-applied snapshot below provably includes its
			// outcome (a newer stage must never be regressed by this patch).
			h.eng.mu.Unlock()
			time.Sleep(2 * time.Millisecond)
			continue
		}
		pt.startOvertook = false
		s := copyProgress(pt.dispSummary)
		pt.dispSummary = protocol.ProgressSummary{}
		if s.Stage == "" || cardID == "" || cardID == fsProgressSentinel || project == "" {
			h.eng.mu.Unlock()
			return
		}
		h.eng.mu.Unlock()
		h.patchProgressCompensation(convID, issue, cardID, root, project, s)
		return
	}
}

// startDisplayYields reports — and consumes — a decided yield: the hold wait
// expired while the callback had NOT yet dispatched its own display patch,
// so progress was already PATCHed (or is being PATCHed) onto the claimed
// card. The not-yet-dispatched start display then yields outright: no
// display write goes out at all, so the stale-start-display-over-progress
// race cannot even arise in this interleaving, and no compensation write is
// needed either — exactly one writer touches the card in this window. The
// start result is reported by the caller's topic fallback notice instead of
// overwriting the progress display (#954).
func (h *feishuHub) startDisplayYields(convID, issue string) bool {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := h.eng.st.st.Convs[convID]
	if c == nil {
		return false
	}
	pt := c.progressAttemptFor(issue)
	if !pt.startOvertook {
		return false
	}
	pt.startOvertook = false
	pt.dispSummary = protocol.ProgressSummary{}
	return true
}

// patchProgressCompensation performs the one bounded compensation PATCH of
// the already-claimed progress card outside every lock (audit convention:
// beginAttempt/finishAttempt take their own locks).
func (h *feishuHub) patchProgressCompensation(convID, issue, cardID, root, project string, s protocol.ProgressSummary) {
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	card := progressCard(issue, s)
	key := fsProgressSendKey(root, issue)
	f := auditFact{Project: project, Issue: issue, Entry: auditEntryProgressEdit,
		RequestID: key, MessageID: cardID, Version: cardVersion(card),
		Outcome: auditConfirmed, Effect: "stage=" + s.Stage + " start_display_compensation"}
	att := h.beginAttempt(auditAttemptMeta{Kind: "progress_patch", ConvID: convID, Target: cardID,
		RequestID: key}, f)
	if err := h.cli.patchCard(ctx, cardID, card); err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		h.logf("intake: feishu 开工展示补偿更新未确认: %s", errMessage(err, h.secrets))
		return
	}
	h.finishAttempt(att, f)
}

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
	if c == nil || (c.progressCardIDFor(issue) == "" && !started) || c.progressCardIDFor(issue) == fsProgressSentinel {
		// No reachable original topic, nothing may create the card yet, or
		// a first send already happened (badly or well): never POST again.
		// The card slot is per issue, so a second started issue in the same
		// topic gets its own card instead of being blocked by (or patching
		// over) the first issue's card.
		h.eng.mu.Unlock()
		return
	}
	cardID, cid, root := c.progressCardIDFor(issue), c.ID, c.Root
	pt := c.progressAttemptFor(issue)
	last, at, failed, hold := pt.last, pt.at, pt.failed, pt.hold
	now := h.eng.st.now()
	unchanged := s.Stage == last.Stage && s.NeedsAction == last.NeedsAction && s.Terminal == last.Terminal
	if s.Equal(last) || (unchanged && (failed || now.Sub(at) < fsProgressThrottle)) {
		// Identical content, a failed stage without a key change, or a
		// same-stage pulse inside the throttle window: nothing to render.
		h.eng.mu.Unlock()
		return
	}
	if cardID == "" {
		// Persist the reserved sentinel before any network: from now on a
		// restart, an unknown outcome or a bad message id can never produce
		// a second card. The slot stays the issue's own.
		c.setProgressCardIDFor(issue, fsProgressSentinel)
		if err := h.eng.st.save(); err != nil {
			c.setProgressCardIDFor(issue, "") // nothing was sent; a later tick may try again
			h.eng.mu.Unlock()
			h.logf("intake: feishu 进展卡片未持久化，首发取消: %s", errMessage(err, h.secrets))
			return
		}
	} else {
		// Record this render decision on the normal progress chain: the
		// monotonic seq, the exact content about to be dispatched, and one
		// in-flight marker. The settling start callback re-applies this
		// newest dispatched content when its own late display overtook it
		// (compensateStartOvertook), so a compensation can never regress a
		// newer stage (#954).
		pt.seq++
		pt.dispSeq = pt.seq
		pt.dispSummary = copyProgress(s)
		pt.inflight++
	}
	h.eng.mu.Unlock()

	// The clicked「开始开发」callback patches this same card after the claim
	// (see createGuarded / claimStartProgressLocked and settleProgressHold).
	// Wait — outside every lock, bounded by the start patch's own budget plus
	// margin. In the ordinary case this progress PATCH reaches the provider
	// after the start display has settled. If the wait budget expires while
	// the start patch is still in flight, the provider-side order between
	// the two writes is NOT determined — no local mechanism can guarantee
	// remote ordering — and each outcome is reported as it lands: both
	// writes target the same card, later ticks keep converging on it, and a
	// failed or unknown start patch is reported with its fallback topic
	// notice and the known created issue. When the wait budget does expire,
	// the provider-side order between the start display and this PATCH stays
	// undetermined, so the settling start callback compensates by re-applying
	// the newest known progress after its own display
	// (compensateStartOvertook) — the stale start display never remains the
	// card's final content. What is guaranteed locally: no second POST ever,
	// and the start callback's display PATCH is dispatched exactly once
	// before the hold closes.
	if hold != nil {
		timer := time.NewTimer(fsProgressHoldWait)
		select {
		case <-hold:
			timer.Stop()
		case <-timer.C:
			// The start display patch has not settled within budget. Mark the
			// attempt so the settling start callback reacts: a display not yet
			// dispatched yields to the progress render that is about to go
			// out (startDisplayYields); a display already in flight is
			// followed by a compensation that re-applies the newest dispatched
			// progress (compensateStartOvertook). This PATCH may still race
			// the start display at the provider — that remote order is not
			// determined locally; both writes target the same claimed card and
			// later ticks keep converging on the newest content.
			h.eng.mu.Lock()
			if c := h.eng.st.st.Convs[cid]; c != nil {
				if pt := c.progressAttemptFor(issue); pt.hold == hold {
					pt.startOvertook = true
				}
			}
			h.eng.mu.Unlock()
		}
	}

	// The single bounded network step runs outside every lock.
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	if cardID == "" {
		card := progressCard(issue, s)
		key := fsProgressSendKey(root, issue)
		f := auditFact{Project: project, Issue: issue, Entry: auditEntryProgressSend,
			RequestID: key, Version: cardVersion(card),
			Outcome: auditSent, Effect: "stage=" + s.Stage}
		att := h.beginAttempt(auditAttemptMeta{Kind: "progress_send", ConvID: cid, Target: root,
			RequestID: key}, f)
		id, err := h.cli.sendCard(ctx, root, key, card)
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
		if c := h.eng.st.st.Convs[cid]; c != nil {
			c.setProgressCardIDFor(issue, id)
			pt := c.progressAttemptFor(issue)
			pt.last, pt.at, pt.failed = copyProgress(s), now, false
		}
		saveErr := h.eng.st.save()
		h.eng.mu.Unlock()
		if saveErr != nil {
			// The card exists with this id; in-memory updates keep patching
			// it until the process exits, and the persisted sentinel still
			// forbids a repost after a restart.
			h.logf("intake: feishu 进展卡片消息号未持久化: %s", errMessage(saveErr, h.secrets))
		}
		// The shared fsRef ledger entry records outside eng.mu: recordFSRef
		// takes the lock itself (the hub's standing lock convention).
		h.recordCardFSRef(cid, project, issue, id, "progress")
		return
	}
	card := progressCard(issue, s)
	key := fsProgressSendKey(root, issue)
	f := auditFact{Project: project, Issue: issue, Entry: auditEntryProgressEdit,
		RequestID: key, MessageID: cardID, Version: cardVersion(card),
		Outcome: auditConfirmed, Effect: "stage=" + s.Stage}
	att := h.beginAttempt(auditAttemptMeta{Kind: "progress_patch", ConvID: cid, Target: cardID,
		RequestID: key}, f)
	if err := h.cli.patchCard(ctx, cardID, card); err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		h.logf("intake: feishu 进展卡片更新未确认: %s", errMessage(err, h.secrets))
		h.markProgress(cid, issue, s, now, true)
		return
	}
	h.finishAttempt(att, f)
	h.markProgress(cid, issue, s, now, false)
}

// markProgress records one attempt's outcome on the conversation. progLast
// drives the identical-summary skip and the throttle; progFailed suppresses
// same-stage retries until the stage or the action flag changes. State is
// per issue, so two issues' ticks in one topic stay independent. The
// in-flight marker of the recorded render is released here, so the start
// callback's compensation observes every dispatched render's outcome before
// it re-applies (#954).
func (h *feishuHub) markProgress(convID, issue string, s protocol.ProgressSummary, at time.Time, failed bool) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		pt := c.progressAttemptFor(issue)
		pt.last, pt.at, pt.failed = copyProgress(s), at, failed
		if pt.inflight > 0 {
			pt.inflight--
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
func progressCard(issue string, s protocol.ProgressSummary) map[string]any {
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
		return progressCardSize(issue, color, compose(block))
	}, fsProgressCardBytes))
	return renderProgressCard(issue, color, md, milestonePanel(issue, color, md, s.Milestones))
}

// milestonePanel renders the default-collapsed Feishu Schema 2.0
// collapsible_panel holding the recent milestone flow (latest first, at
// most fsProgressPanelMax lines). Every line is pre-sanitized, so the panel
// carries no markdown structure a hostile field could forge. The panel is
// sized against the exact encoded card JSON — skeleton, heading and the
// latest-milestone body line included — and folds from the tail; when even
// one line cannot fit, or every milestone sanitizes empty, the panel is
// omitted whole and the main progress card stays untouched.
func milestonePanel(issue, color, md string, milestones []protocol.ProgressMilestone) map[string]any {
	if len(milestones) == 0 {
		return nil
	}
	skeleton := cardJSON(renderProgressCard(issue, color, md, map[string]any{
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
func progressCardSize(issue, color, md string) int {
	skeleton := cardJSON(renderProgressCard(issue, color, "", nil))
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
func renderProgressCard(issue, color, md string, panel map[string]any) map[string]any {
	elements := []any{map[string]any{"tag": "markdown", "content": md}}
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
