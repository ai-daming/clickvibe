package connector

// The explicit completion mark of one issue's original Feishu topic: a
// ✅ emoji reaction (emoji_type DONE) on the topic root message. The
// Reactions API carries no dedup uuid, so persistence is the only
// idempotency: the marker is saved BEFORE the POST, in the same
// sentinel discipline as the first progress card — a restart, an unknown
// outcome or a duplicate completion notice can never post the reaction a
// second time. A failed attempt logs one bounded redacted line and never
// blocks or rolls back the delivered terminal state; there is exactly one
// attempt per issue per process, and the persisted marker forbids one
// after a restart too.

import (
	"context"
)

// fsDoneEmoji is Feishu's emoji_type for the ✅ "完成" reaction.
const fsDoneEmoji = "DONE"

// markDone arms and fires the root-message completion reaction at most once
// per issue. It runs outside the delivery lock (notifyIssue releases the
// lock before its network steps); it takes only eng.mu for the persisted
// arm step, and the network step runs outside every lock within one
// bounded timeout.
func (h *feishuHub) markDone(root, issue string) {
	base := auditFact{Project: h.cfg.Project, Issue: issue, Entry: auditEntryReaction,
		RequestID: "done:" + issue, MessageID: root, Effect: "emoji=" + fsDoneEmoji}
	h.eng.mu.Lock()
	conv := h.cardConvLocked("", root, h.cfg.Project, issue)
	if conv == nil {
		h.eng.mu.Unlock()
		// The topic was bound when the completion reply landed; a missing
		// record now means the store lost the binding. One redacted line,
		// no retry: a reaction without a bound topic is not guessable.
		f := base
		f.Outcome, f.Reason = auditRejected, "已绑定话题根缺失绑定记录"
		h.audit(f)
		h.logf("intake: feishu 完成 reaction 已绑定话题根缺失绑定记录，跳过: root=%s", root)
		return
	}
	if conv.DoneMarked != "" {
		h.eng.mu.Unlock()
		f := base
		f.Outcome, f.Reason = auditDedup, "done_reaction_already_armed"
		h.audit(f)
		return
	}
	conv.DoneMarked = fsProgressSentinel
	if err := h.eng.st.save(); err != nil {
		// Nothing was sent; a later completion notice may arm the reaction
		// again once persistence recovers.
		conv.DoneMarked = ""
		h.eng.mu.Unlock()
		f := base
		f.Outcome, f.Reason = auditFailed, errMessage(err, h.secrets)
		h.audit(f)
		h.logf("intake: feishu 完成 reaction 未持久化，本次取消: %s", errMessage(err, h.secrets))
		return
	}
	h.eng.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	f := base
	f.Outcome = auditSent
	att := h.beginAttempt(auditAttemptMeta{Kind: "reaction", ConvID: conv.ID, Target: root,
		RequestID: base.RequestID}, f)
	if err := h.cli.react(ctx, "feishu 完成 reaction", root, fsDoneEmoji); err != nil {
		// The marker stays armed: one attempt ever, even across restarts —
		// an unknown outcome must never produce a duplicate reaction.
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		h.logf("intake: feishu 完成 reaction 未确认: %s", errMessage(err, h.secrets))
		return
	}
	h.finishAttempt(att, f)
}
