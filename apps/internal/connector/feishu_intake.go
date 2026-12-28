package connector

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// One pre-issue intake progress card per conversation, maintained in the
// conversation's original Feishu topic. The engine delivers round updates
// serially and in order (roundHub) and drops everything after the terminal
// state, so onRoundUpdate only renders: POST the first card on the opening
// notification, PATCH the same card in place for later steps, and fold the
// card once. Every failure degrades: it never interrupts the round, whose
// final reply still travels the ordinary reliable reply path.

const (
	fsIntakeThrottle    = 3 * time.Second // minimum spacing for in-round progress patches
	fsIntakeSentinel    = "-"             // persisted before the first POST; a restart can never repost
	fsIntakeRecordMax   = 20              // rendered steps in the expandable record; older collapse into a line
	fsIntakePhaseRunes  = 64              // one bounded phase label
	fsIntakeErrorRunes  = 400             // one bounded failure line
	fsIntakeFoldRetries = 2               // extra attempts after the first terminal fold patch fails
	fsIntakeFoldBackoff = 1 * time.Second // first backoff before a terminal fold retry; doubles per attempt
)

// intakePhaseLabel folds the engine's fixed safe phases into the few coarse
// human labels the card shows. The table never sees free-form input.
var intakePhaseLabel = map[string]string{
	roundPhaseReadFile:    "查看代码",
	roundPhaseViewFile:    "查看代码",
	roundPhaseSearch:      "查看代码",
	roundPhaseCode:        "查看代码",
	roundPhaseAttachment:  "查看附件",
	roundPhaseOrganizeAtt: "整理需求",
	roundPhaseOrganize:    "整理需求",
	roundPhaseCreate:      "创建工单",
}

// intakeLabel renders one event's fixed safe phase as a bounded human
// label. Known phases fold to their coarse label; anything else shows the
// generic label instead of being trusted.
func intakeLabel(phase string) string {
	if label, ok := intakePhaseLabel[phase]; ok {
		return label
	}
	return "处理中"
}

// onRoundUpdate is the engine's OnRoundUpdate callback for one conversation.
// Updates arrive serially and in order; each call performs at most one
// bounded network step: POST the first card, or PATCH the single existing
// one. It never holds eng.mu across a network request and never retries on
// its own.
func (h *feishuHub) onRoundUpdate(convID string, rs RoundState) {
	// Every intake card write — scheduled flush, in-round patch or terminal
	// fold — runs wholly under intakeMu, check and network alike, so a flush
	// that already fired can never render after the terminal fold and the
	// fold always ends up as the card's last state.
	h.intakeMu.Lock()
	defer h.intakeMu.Unlock()

	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[convID]
	if c == nil || c.Kind != "feishu" || c.Root == "" {
		// Not a Feishu conversation (Web Console renders its own stream), or
		// no original topic to hold the card.
		h.eng.mu.Unlock()
		return
	}
	now := h.eng.st.now()
	if c.intakeSeq != rs.Seq {
		// A new round gets its own card: reset the in-place bookkeeping and
		// drop the previous round's pending flush — it must never patch a
		// stale round's content into the new card.
		h.stopIntakeLocked(c)
		c.intakeSeq = rs.Seq
		c.IntakeCardID = ""
		c.intakeAt, c.intakeLast, c.intakeFailed = time.Time{}, 0, false
	}
	terminal := rs.State != RoundRunning
	cardID := c.IntakeCardID
	if cardID == fsIntakeSentinel {
		// The first send already happened (badly or well): never POST again,
		// and without an id there is nothing to patch.
		h.eng.mu.Unlock()
		return
	}
	if cardID != "" && !terminal {
		unchanged := c.intakeLast == roundLastN(rs)
		switch {
		case c.intakeFailed || unchanged:
			// A failed patch suppresses same-round retries until the state
			// changes; unchanged content has nothing new to render. The
			// terminal fold always renders the full record, so nothing is
			// lost.
			h.eng.mu.Unlock()
			return
		case now.Sub(c.intakeAt) < h.intakeThrottle:
			// High-frequency event inside the throttle window: merge now and
			// schedule one flush at the window's end, so the latest action is
			// still patched even when no further event ever arrives.
			h.scheduleIntakeLocked(c, rs)
			h.eng.mu.Unlock()
			return
		}
	}
	// Whatever is pending is superseded: a plain patch renders newer
	// content, and the terminal fold is the card's final state — any armed
	// flush of this round is dropped here, never after it.
	h.stopIntakeLocked(c)
	cid, root, cardID := c.ID, c.Root, c.IntakeCardID
	auditProject, auditIssue, auditActor := c.Project, c.IssueID, feishuActor(fsProposerOpenID(c.User))
	if cardID == "" {
		// Persist the reserved sentinel before any network: from now on a
		// restart, an unknown outcome or a bad message id can never produce
		// a second card.
		c.IntakeCardID = fsIntakeSentinel
		if err := h.eng.st.save(); err != nil {
			c.IntakeCardID = "" // nothing was sent; a later update may try again
			h.eng.mu.Unlock()
			h.logf("intake: feishu 进展卡片未持久化，首发取消: %s", errMessage(err, h.secrets))
			return
		}
	}
	h.eng.mu.Unlock()

	// The single bounded network step runs outside every lock.
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	requestKey := "intake-" + cid + "-" + strconv.FormatInt(rs.Seq, 10)
	intakeAudit := auditFact{Project: auditProject, Issue: auditIssue, Actor: auditActor,
		RequestID: requestKey, Effect: "round=" + strconv.FormatInt(rs.Seq, 10) + " step=" + strconv.Itoa(roundLastN(rs))}
	if cardID == "" {
		card := intakeCard(rs)
		f := intakeAudit
		f.Entry, f.Version, f.Outcome = auditEntryIntakeSend, cardVersion(card), auditSent
		att := h.beginAttempt(auditAttemptMeta{Kind: "intake_send", ConvID: cid, Target: root,
			RequestID: requestKey}, f)
		id, err := h.cli.sendCard(ctx, root, requestKey, card)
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
			// Unknown outcome: the persisted sentinel forbids a repost. The
			// round itself is untouched; its final reply arrives reliably.
			// The card's step record was never (provably) disclosed to the
			// topic, so a shared topic's next round rebuilds the session
			// generation (#999); no-op for non-shared conversations.
			_ = h.eng.markSharedTopicRebuild(cid, "共享话题进展卡片未确认送达")
			h.logf("intake: feishu 进展卡片首发未确认: %s", errMessage(err, h.secrets))
			return
		}
		h.finishAttempt(att, f)
		// #954 shared fsRef ledger: the echoed intake card joins the topic's
		// reference scope with a bounded round locator, so a later message
		// can quote this exact pre-issue card. The Issue field keeps the
		// #954 round attribution (the persistent slot is the evidence); the
		// card itself renders only fixed stage labels, never the issue
		// number, so the entry stays undisclosed — a quoted reference is
		// not a disclosed binding fact (#999). Best effort: a ledger
		// failure never fails the delivered card.
		h.recordCardFSRef(cid, auditProject, auditIssue, id, "round:"+strconv.FormatInt(rs.Seq, 10), false)
		h.eng.mu.Lock()
		defer h.eng.mu.Unlock()
		if c := h.eng.st.st.Convs[cid]; c != nil {
			c.IntakeCardID = id
			c.intakeAt, c.intakeLast, c.intakeFailed = now, roundLastN(rs), false
		}
		if err := h.eng.st.save(); err != nil {
			// The card exists with this id; in-memory updates keep patching
			// it until the process exits, and the persisted sentinel still
			// forbids a repost after a restart.
			h.logf("intake: feishu 进展卡片消息号未持久化: %s", errMessage(err, h.secrets))
		}
		return
	}
	if terminal {
		h.foldIntake(ctx, cid, root, cardID, rs, now, intakeAudit)
		return
	}
	card := intakeCard(rs)
	f := intakeAudit
	f.Entry, f.MessageID, f.Version, f.Outcome = auditEntryIntakeEdit, cardID, cardVersion(card), auditConfirmed
	att := h.beginAttempt(auditAttemptMeta{Kind: "intake_patch", ConvID: cid, Target: cardID,
		RequestID: requestKey}, f)
	if err := h.cli.patchCard(ctx, cardID, card); err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		h.logf("intake: feishu 进展卡片更新未确认: %s", errMessage(err, h.secrets))
		h.markIntake(cid, now, roundLastN(rs), true)
		return
	}
	h.finishAttempt(att, f)
	h.markIntake(cid, now, roundLastN(rs), false)
}

// foldIntake renders the terminal state on the existing card with a bounded
// retry. Every attempt writes the same terminal body, so patchCard is
// idempotent here and a retry converges even when one attempt's outcome is
// unknown. Past the bound the card may never fold, so a bounded degrade
// ladder follows: recall the misleading loading card; if the recall fails
// too, post one bounded closing note into the thread; if every write fails,
// keep one bounded single-line diagnostic. Either way the round's final
// reply still travels the ordinary reliable reply path.
func (h *feishuHub) foldIntake(ctx context.Context, cid, root, cardID string, rs RoundState, at time.Time, base auditFact) {
	card := intakeCard(rs)
	version := cardVersion(card)
	base.Entry, base.MessageID, base.Version = auditEntryIntakeFold, cardID, version
	var err error
	for attempt := 0; attempt <= h.foldRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(h.foldBackoff << (attempt - 1))
		}
		f := base
		f.Outcome = auditConfirmed
		f.Effect = "attempt " + strconv.Itoa(attempt+1) + "/" + strconv.Itoa(h.foldRetries+1) + " terminal fold"
		att := h.beginAttempt(auditAttemptMeta{Kind: "intake_fold", ConvID: cid, Target: cardID,
			RequestID: base.RequestID}, f)
		actx, cancel := context.WithTimeout(ctx, fsNoticeTimeout)
		err = h.cli.patchCard(actx, cardID, card)
		cancel()
		if err == nil {
			h.finishAttempt(att, f)
			h.markIntake(cid, at, roundLastN(rs), false)
			return
		}
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
	}
	// The terminal fold never confirmed, so the round's step record —
	// including everything the in-round patches may have missed — was not
	// provably disclosed to the topic. The shared session generation still
	// carries the round; the degrade ladder below tries to recall or close
	// the card, but the undisclosed fact stands and the next round of any
	// member rebuilds the shared session (#999). No-op for non-shared
	// conversations.
	h.eng.markSharedTopicRebuild(cid, "共享话题进展卡片终态未确认送达")
	actx, cancel := context.WithTimeout(ctx, fsNoticeTimeout)
	defer cancel()
	recall := auditFact{Project: base.Project, Issue: base.Issue, Actor: base.Actor,
		Entry: auditEntryIntakeRecall, RequestID: base.RequestID + "-recall", MessageID: cardID,
		Version: version, Outcome: auditSent, Effect: "terminal fold failed; recall card"}
	ratt := h.beginAttempt(auditAttemptMeta{Kind: "intake_recall", ConvID: cid, Target: cardID,
		RequestID: recall.RequestID}, recall)
	if recallErr := h.cli.recallMessage(actx, cardID); recallErr == nil {
		h.finishAttempt(ratt, recall)
		return
	} else {
		recall.Outcome = auditFailed
		if fsOutcomeUnknown(recallErr) {
			recall.Outcome = auditUnconfirmed
		}
		recall.Reason = errMessage(recallErr, h.secrets)
		h.finishAttempt(ratt, recall)
	}
	notice := auditFact{Project: base.Project, Issue: base.Issue, Actor: base.Actor,
		Entry: auditEntryIntakeClose, RequestID: "intake-close-" + cardID,
		Outcome: auditSent, Effect: "terminal card degraded to closing reply"}
	natt := h.beginAttempt(auditAttemptMeta{Kind: "intake_close", ConvID: cid, Target: root,
		RequestID: notice.RequestID}, notice)
	noticeID, replyErr := h.cli.replyReceipt(ctx, root, "intake-close-"+cardID,
		"本轮已结束：进度卡片未能正常收尾，结果以下方回复为准。")
	notice.MessageID = noticeID
	if replyErr == nil {
		h.finishAttempt(natt, notice)
		return
	}
	notice.Outcome = auditFailed
	if fsOutcomeUnknown(replyErr) {
		notice.Outcome = auditUnconfirmed
	}
	notice.Reason = errMessage(replyErr, h.secrets)
	h.finishAttempt(natt, notice)
	h.logf("intake: feishu 终态卡片收尾降级未确认: %s", errMessage(replyErr, h.secrets))
}

// scheduleIntakeLocked arms the one flush timer of the current round. Caller
// holds intakeMu and eng.mu. The pending snapshot replaces any earlier one,
// and the timer is re-armed at the window's end, so exactly the latest
// merged action is flushed once — even with no further events.
func (h *feishuHub) scheduleIntakeLocked(c *conversation, rs RoundState) {
	if c.intakeTimer != nil {
		c.intakeTimer.Stop()
	}
	snap := rs.snapshot()
	c.intakePending = &snap
	cid, seq := c.ID, c.intakeSeq
	delay := h.intakeThrottle - h.eng.st.now().Sub(c.intakeAt)
	if delay <= 0 {
		delay = time.Millisecond
	}
	c.intakeTimer = time.AfterFunc(delay, func() { h.flushIntake(cid, seq) })
}

// flushIntake is the scheduled end-of-window flush. It patches the latest
// merged action onto the same card — only while the round it was armed for
// is still the current one, still running, and its fold has not rendered:
// every check and the network step itself sit under intakeMu, so the terminal
// fold is ordered against it and a later round is never touched.
func (h *feishuHub) flushIntake(cid string, seq int64) {
	h.intakeMu.Lock()
	defer h.intakeMu.Unlock()
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[cid]
	if c == nil || c.intakeSeq != seq || c.IntakeCardID == "" || c.IntakeCardID == fsIntakeSentinel ||
		c.intakeFailed || c.intakePending == nil {
		// The round moved on (folded, patched, failed or superseded) between
		// arming and firing: nothing is owed anymore.
		h.eng.mu.Unlock()
		return
	}
	rs, at := *c.intakePending, h.eng.st.now()
	cardID := c.IntakeCardID
	auditProject, auditIssue, auditActor := c.Project, c.IssueID, feishuActor(fsProposerOpenID(c.User))
	c.intakePending, c.intakeTimer = nil, nil
	h.eng.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	card := intakeCard(rs)
	reqKey := "intake-" + cid + "-" + strconv.FormatInt(seq, 10)
	f := auditFact{Project: auditProject, Issue: auditIssue, Actor: auditActor,
		Entry: auditEntryIntakeEdit, RequestID: reqKey,
		MessageID: cardID, Version: cardVersion(card), Outcome: auditConfirmed,
		Effect: "round=" + strconv.FormatInt(seq, 10) + " step=" + strconv.Itoa(roundLastN(rs)) + " flush"}
	att := h.beginAttempt(auditAttemptMeta{Kind: "intake_patch", ConvID: cid, Target: cardID,
		RequestID: reqKey}, f)
	if err := h.cli.patchCard(ctx, cardID, card); err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		h.logf("intake: feishu 进展卡片补发未确认: %s", errMessage(err, h.secrets))
		h.markIntake(cid, at, roundLastN(rs), true)
		return
	}
	h.finishAttempt(att, f)
	h.markIntake(cid, at, roundLastN(rs), false)
}

// stopIntakeLocked drops the current round's pending flush. Caller holds
// intakeMu and eng.mu.
func (h *feishuHub) stopIntakeLocked(c *conversation) {
	if c.intakeTimer != nil {
		c.intakeTimer.Stop()
	}
	c.intakeTimer, c.intakePending = nil, nil
}

// markIntake records one attempt's outcome on the conversation. intakeLast
// drives the unchanged-content skip; intakeFailed suppresses same-round
// retries until a state change; intakeAt drives the throttle.
func (h *feishuHub) markIntake(convID string, at time.Time, lastN int, failed bool) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		c.intakeAt, c.intakeLast, c.intakeFailed = at, lastN, failed
	}
}

// roundLastN is the round's latest event number, or 0 before the first step.
func roundLastN(rs RoundState) int {
	if len(rs.Events) == 0 {
		return 0
	}
	return rs.Events[len(rs.Events)-1].Seq
}

// intakeRecordLines renders the expandable per-step record: bounded fixed
// phase labels and engine-sanitized summaries only. Older steps beyond the
// cap collapse into one line so the card payload stays bounded.
func intakeRecordLines(rs RoundState) []string {
	events := rs.Events
	if len(events) > fsIntakeRecordMax {
		events = events[len(events)-fsIntakeRecordMax:]
	}
	lines := make([]string, 0, len(events)+1)
	if skipped := len(rs.Events) - len(events); skipped > 0 {
		lines = append(lines, "……更早的 "+strconv.Itoa(skipped)+" 步已省略")
	}
	for _, e := range events {
		lines = append(lines, strconv.Itoa(e.Seq)+". "+intakeLabel(e.Phase)+"："+clipRunes(e.Summary, fsIntakePhaseRunes))
	}
	return lines
}

// intakePanel renders the collapsed expandable record panel. The record is
// present on every card so the round's steps stay inspectable after the
// automatic fold.
func intakePanel(rs RoundState) map[string]any {
	lines := intakeRecordLines(rs)
	if len(lines) == 0 {
		lines = []string{"（本轮暂无已记录的步骤）"}
	}
	return map[string]any{
		"tag":      "collapsible_panel",
		"expanded": false,
		"header": map[string]any{
			"title": map[string]any{"tag": "plain_text",
				"content": "展开查看本轮动作记录（" + strconv.Itoa(len(rs.Events)) + " 步）"},
		},
		"elements": []any{map[string]any{"tag": "markdown", "content": strings.Join(lines, "\n")}},
	}
}

// intakeCard renders the single pre-issue progress card from safe business
// facts only: fixed phase labels, engine-sanitized bounded summaries and the
// terminal state. No credentials, no host paths, no buttons.
func intakeCard(rs RoundState) map[string]any {
	title, color, stateLine := "需求处理进行中", "blue", "正在处理，请稍候……最终结果以下方回复为准。"
	switch rs.State {
	case RoundDone:
		title, color, stateLine = "需求处理完成", "green", "本轮已完成，结果见下方回复。"
	case RoundFailed:
		title, color, stateLine = "本轮处理失败", "red", "本轮处理失败，原因见下方回复。"
	}
	line := stateLine
	if rs.State == RoundRunning && len(rs.Events) > 0 {
		last := rs.Events[len(rs.Events)-1]
		line = "当前步骤：" + intakeLabel(last.Phase) + "：" + clipRunes(last.Summary, fsIntakePhaseRunes)
	} else if rs.State == RoundFailed && rs.Error != "" {
		line = "原因：" + clipRunes(rs.Error, fsIntakeErrorRunes)
	}
	elems := []any{
		map[string]any{"tag": "markdown", "content": line},
	}
	if rs.State == RoundRunning {
		// A running card never reads as a finished state: even when every
		// later write fails and it stays put, its own copy points at the
		// reliable reply that closes the round below it.
		elems = append(elems, map[string]any{"tag": "markdown", "content": "最终结果以下方回复为准。"})
	}
	elems = append(elems, intakePanel(rs))
	body := map[string]any{"elements": elems}
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": title},
			"template": color,
		},
		"body": body,
	}
}
