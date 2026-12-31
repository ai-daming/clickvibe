package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// fsAutoUser marks auto-created topic-root conversations; they have no
	// original Feishu proposer.
	fsAutoUser = "auto"
	// fsRootWindow is the safe reuse window for the saved auto-root request.
	// Feishu only guarantees uuid dedup for one hour, so retries inside the
	// window reuse the same uuid while beyond it only reconciliation of the
	// original message may bind the root — never a resend.
	fsRootWindow = 45 * time.Minute
	// fsHistoryMaxPages bounds how many history pages one reconciliation
	// may walk, so looking an expired request up in a busy group never
	// runs unbounded I/O.
	fsHistoryMaxPages = 20
)

// fsRootPending is the saved but unconfirmed auto-root request: the stable
// dedup key of the first attempt, its exact message body (so every retry
// and reconciliation compares the same bytes) and its start time.
type fsRootPending struct {
	Key     string    `json:"key"`
	MsgType string    `json:"msg_type,omitempty"`
	Content string    `json:"content,omitempty"`
	First   time.Time `json:"first"`
}

// rootAttempt classifies what autoRootRequest decided about this notice's
// chance to anchor the auto topic root.
type rootAttempt int

const (
	rootBound   rootAttempt = iota // a root is already bound
	rootStart                      // first attempt: body persisted, POST now
	rootRetry                      // inside the uuid window: reuse the saved request
	rootExpired                    // past the uuid window: reconcile only, never resend
)

// autoTopic acquires eng.mu itself and returns autoTopicLocked.
func (h *feishuHub) autoTopic(project, issue string) *conversation {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.autoTopicLocked(project, issue)
}

// autoTopicLocked returns the issue's dedicated auto-topic conversation
// (#1142): same project, auto-created (or auto-adopted), non-reused, bound
// to a topic root, owned by the configured bot, and — when this hub serves a
// bound socket group — inside that group. Execution-time progress cards,
// approval cards, Lead questions and completion notices are delivered on
// this topic only; the original demand topic never receives them again.
// Selection is by the conversation's own primary IssueID (#1142 每单独立
// 话题): a weak secondary link (#954 keeps those) never routes one issue's
// notices onto another issue's dedicated topic — the secondary issue gets
// its own topic via ensureAutoRootConv when its release fact exists, or
// stays silent while still queued. The caller holds eng.mu.
func (h *feishuHub) autoTopicLocked(project, issue string) *conversation {
	for _, conv := range h.eng.st.st.Convs {
		if conv.Kind != "feishu" || !conv.Auto || conv.Reused || conv.Root == "" ||
			conv.Project != project || conv.IssueID != issue || !h.eng.fsBotMatch(conv) ||
			(h.cfg.socketChat != "" && conv.Chat != h.cfg.socketChat) {
			continue
		}
		return conv
	}
	return nil
}

// Execution notices gather on the issue's dedicated auto topic (#1142).
// Reading an existing Issue from a different topic never subscribes the
// group to notifications.
func (h *feishuHub) notifyIssue(it protocol.Item, c protocol.Comment) {
	h.notifyIssueTracked(it, c, nil)
}

// noticeNotSent reports a bounded audit fact for a tracked approval notice
// that left the delivery path before any provider-bound request and then
// marks the notice track not_sent: the exit is a provable non-send (a
// foreign project this hub never serves, a missing update target, or no
// available topic), so the Server's next reconciliation may safely retry.
// The untracked ordinary notification path (tr == nil) is untouched.
func (h *feishuHub) noticeNotSent(it protocol.Item, c protocol.Comment, tr *noticeTrack, reason string) {
	if tr == nil {
		return
	}
	auditProject, auditIssue := "", ""
	if it.Project == h.cfg.Project {
		auditProject, auditIssue = it.Project, it.Issue.ID
	}
	h.audit(auditFact{Project: auditProject, Issue: auditIssue, Entry: auditEntryTopicReply,
		RequestID: c.RequestID, Candidate: it.PR.Head, Outcome: auditSkipped, Reason: reason})
	tr.add(protocol.ReceiptNotSent)
}

// notifyIssueTracked delivers one notice and, when tr is non-nil or the
// notice is an approval notice (#783), accumulates the three-class send
// receipt of its parts into tr. A nil tr is replaced for an approval-shaped
// server notice so its parts dedupe on the persisted outbound claims; the
// receipt-bearing OnApprovalNotice subscription reads the same track out.
func (h *feishuHub) notifyIssueTracked(it protocol.Item, c protocol.Comment, tr *noticeTrack) {
	if tr == nil && approvalShaped(c, it) {
		tr = &noticeTrack{s: protocol.ReceiptConfirmed}
	}
	project, issue := it.Project, it.Issue.ID
	if project != h.cfg.Project {
		// A foreign project is provably never served by this hub: nothing
		// was sent, so a tracked approval notice must report not_sent and
		// keep the Server's identifier armed for a later retry.
		h.noticeNotSent(it, c, tr, "project_mismatch")
		return
	}
	h.delivery.Lock()
	var root string
	h.eng.mu.Lock()
	// A deferred approval result edits an existing message. Only its
	// receiving hub has the original click in the persisted dedup records.
	update := c.Role == "server" && c.ID != ""
	if update {
		if _, ok := h.eng.st.st.Events[fsDedupMid+c.ID]; !ok {
			h.eng.mu.Unlock()
			h.delivery.Unlock()
			h.noticeNotSent(it, c, tr, "update_target_missing")
			return
		}
	}
	// #1142: the original demand topic is never an execution-notice target.
	// Only the issue's dedicated auto topic (already bound) hosts the notice;
	// an issue without one — Feishu-origin, Web-origin or external alike —
	// opens one through ensureAutoRoot. The demand conversation keeps its
	// weak association (IssueID / Issues) for evidence, debugging and reads.
	bound := false
	if conv := h.autoTopicLocked(project, issue); conv != nil {
		root, bound = conv.Root, true
	}
	auto := !bound && (c.Role == "lead" || c.Role == "server")
	// ensureAutoRoot itself takes eng.mu (rootChatFor in webhook mode and
	// autoRootRequest both lock it), so it must run outside the hold above:
	// sync.Mutex is not reentrant, and the first notice for an issue without
	// a dedicated topic would deadlock the whole hub otherwise.
	h.eng.mu.Unlock()
	if root == "" && auto {
		// An issue without a dedicated topic yet (any origin, #1142): anchor
		// one auto topic root. The request is persisted and the anchor POST
		// must not interleave with a Team event reply on the same chat, so
		// opening stays inside the delivery lock.
		root = h.ensureAutoRoot(project, issue, it)
	}
	// The auto-root anchor must not interleave with a Team event reply on
	// the same chat, so opening stays inside the delivery lock; it is
	// released before any provider-bound request that has no shared state
	// with the process path. Every attention window re-acquires the lock
	// for the span of its snapshot mutation, send and rollback: the Lead-ask
	// round holds it from before the commit through the replies and any
	// restore, the server action card holds it across h.actions and its
	// own observation, and the done/deferred-receipt observations hold it
	// around the pure state mutation only — the terminal completion send,
	// the topic reaction, the terminal approval receipt and markDone keep
	// running outside it (#624).
	h.delivery.Unlock()
	if root == "" {
		// No topic was available and the notice never reached the provider:
		// a tracked approval notice reports not_sent so the Server retries
		// once a topic exists, while the ordinary path stays silent.
		h.noticeNotSent(it, c, tr, "no_topic_available")
		return
	}
	if update {
		// The deferred approval result observes the transition whichever
		// entry approved the candidate. Its producer identity is the
		// receipt Comment.ID (the server sets no RequestID on this path).
		// This observation is an attention writer, so it must not interleave
		// with a concurrent snapshot window's rollback on the same topic;
		// it is pure persisted state, so the hold is short and spans no
		// provider request (the card edit below stays outside the lock).
		key := c.RequestID
		if key == "" {
			key = "receipt:" + c.ID
		}
		h.delivery.Lock()
		h.observeAttention(root, project, issue, it, key, c.At)
		h.delivery.Unlock()
		b := cardBind{Root: root, Issue: issue, Head: it.PR.Head, Action: "approve"}
		result := h.approvalResult(b, it, nil, nil)
		if it.PR.Head == "" {
			// The server withdrew the candidate for another pass by Lead.
			result = cardResult{title: "#" + issue + " 已退回开发", body: protocol.Diagnostic(it.Detail), color: "orange"}
		}
		// #1106: only the actual closed-and-merged terminal receipt takes the
		// durable attempt barrier. Other deferred outcomes keep the ordinary
		// best-effort card update semantics.
		if terminalApprovalReceipt(it) {
			h.updateTerminalReceiptCard(b, c.ID, "finish-"+c.ID, result)
		} else {
			h.updateCard(b, c.ID, "finish-"+c.ID, result)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	body := c.Text
	askConvID, askTok, plainAsk := "", "", ""
	askVerified := false
	var askPrev attentionSnapshot
	if c.Role == "lead" && it.QuestionID != "" && it.QuestionID == c.RequestID {
		body = "🟠 等待你答复 · #" + issue + " · Lead\n" + body + "\n\n请使用下方答复卡片提交；普通话题留言仅记为补充，不视为答复。若卡片未启用或未显示，请前往 Web Console 这张工单答复，原 Team 会继续。"
		// #1065: the real-time ask text also lists the explicit choices and
		// marks the recommendation, so the entry stays readable even when
		// the interactive card cannot render; the card's signed buttons
		// remain the one-click entry.
		if opts := protocol.NormalizeOptions(c.Options); len(opts) > 0 {
			rec, _ := protocol.NormalizeRecommendedOption(opts, c.RecommendedOption)
			body += "\n" + askListLine(opts, rec)
		}
		plainAsk = body
		// An unseen Lead question carries no producer stamp. Confirm against
		// the connector's existing issue read that this exact question is
		// still the live unanswered one before opening a reminder round; a
		// delayed old ask or one already answered must stay silent, and a
		// transient read failure fails closed (plain question still sent).
		if h.questionCurrent(ctx, project, issue, c.RequestID) {
			askVerified = true
			// The round commit and its rollback snapshot must sit inside one
			// delivery-lock hold. Acquiring the lock only after the commit —
			// as an earlier revision did — leaves a gap in which a card window
			// holding the delivery lock commits or rolls back a round on the
			// same topic, and an unconditional snapshot restore then
			// resurrects the concurrently rolled-back round. The lock spans
			// the replies and any restore (the defer covers both the success
			// fall-through and the error return in the chunk loop); the lock
			// order stays delivery → eng.mu, and the desk read above remains
			// outside the lock.
			h.delivery.Lock()
			h.eng.mu.Lock()
			ids, convID, tok, prev, ok := h.attentionAskWithSnapshotLocked(root, project, issue, it.QuestionID)
			h.eng.mu.Unlock()
			if ok {
				body = mentionTextMarkup(ids) + "\n" + body
				askConvID, askTok, askPrev = convID, tok, prev
				defer h.delivery.Unlock()
			} else {
				h.delivery.Unlock()
			}
		}
	} else if c.Role == "lead" {
		body = "Lead · #" + issue + "\n" + body
	} else if c.Role == "server" && it.Status == "closed" && it.PR.Merged {
		branch := it.TargetBranch
		if branch == "" {
			branch = "目标分支"
		}
		body = "🎉 已完成：本次改动已合入 " + branch + "，任务关闭。\n" + body
	}
	done := c.Role == "server" && it.Status == "closed" && it.PR.Merged
	leadReply := c.Role == "lead" && plainAsk == "" && c.RequestID != ""
	guarded := done || leadReply
	replyParts := replyChunks(body)
	for n, ch := range replyParts {
		key := fmt.Sprintf("%s/%s/%s/%d", c.Role, root, c.RequestID, n)
		claim := guarded || tr != nil
		if claim {
			prior, res, claimErr := h.claimOutboundStatus(key)
			if res != claimProceed {
				if res == claimExists {
					// This exact chunk was already attempted and its attempt is
					// persisted: a replay of the same stable RequestID — a
					// terminal re-check after the Feishu uuid window, a repeated
					// state callback, a reconciliation replay or a restart —
					// never posts a second copy. An unknown prior outcome keeps
					// the receipt unknown: the part may or may not have landed,
					// so neither a resend nor a fresh @ is safe.
					h.audit(auditFact{Project: project, Issue: issue, Entry: auditEntryTopicReply,
						RequestID: c.RequestID, Outcome: auditDedup, Reason: "outbound_already_attempted",
						Effect: "chunk " + strconv.Itoa(n+1) + "/" + strconv.Itoa(len(replyParts)) + " not resent"})
					if prior == outboundUnknown {
						tr.add(protocol.ReceiptUnknown)
					} else {
						tr.add(protocol.ReceiptConfirmed)
					}
				} else {
					// The claim could not be persisted, so the send is cancelled
					// before the POST: nothing reached the provider and nothing
					// is recorded, which the receipt must name as not_sent — the
					// Server's next reconciliation retries the missing part. The
					// cause stays in the bounded audit record so a persistent
					// failure is diagnosable.
					outcome, reason := auditFailed, "claim_not_persisted"
					if claimErr != nil {
						reason = errMessage(claimErr, h.secrets)
						h.logf("intake: %s", reason)
					}
					h.audit(auditFact{Project: project, Issue: issue, Entry: auditEntryTopicReply,
						RequestID: c.RequestID, Outcome: outcome, Reason: reason,
						Effect: "chunk " + strconv.Itoa(n+1) + "/" + strconv.Itoa(len(replyParts)) + " not sent"})
					tr.add(protocol.ReceiptNotSent)
				}
				continue
			}
		}
		f := auditFact{Project: project, Issue: issue, Entry: auditEntryTopicReply,
			RequestID: c.RequestID, Outcome: auditSent,
			Effect: "chunk " + strconv.Itoa(n+1) + "/" + strconv.Itoa(len(replyParts)) + " role=" + c.Role}
		att := h.beginAttempt(auditAttemptMeta{Kind: "topic_reply", Target: root,
			RequestID: c.RequestID}, f)
		id, err := h.cli.replyReceipt(ctx, root, key, ch)
		if leadReply && err == nil && !validFsID(id) {
			id, err = "", unknownFailf("feishu reply", "响应缺少有效的 message_id")
		}
		f.MessageID = id
		if err == nil {
			h.finishAttempt(att, f)
			continue
		}
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		if claim {
			if fsOutcomeUnknown(err) {
				// An unknown outcome keeps the claim — no duplicate even when
				// the send landed — and records the class so a later replay
				// of the same notice neither resends nor re-@s.
				h.settleOutbound(key, outboundUnknown)
			} else {
				// A definite non-send released nothing to the provider, so
				// the redelivered notice may retry; the approval receipt
				// reports not_sent for exactly this missing part.
				h.releaseOutbound(key)
			}
		}
		if tr != nil {
			if fsOutcomeUnknown(err) {
				tr.add(protocol.ReceiptUnknown)
			} else {
				tr.add(protocol.ReceiptNotSent)
			}
		}
		h.logf("intake: 飞书话题通知未确认: %s", errMessage(err, h.secrets))
		if done {
			// The completion reply failed, but the topic still deserves its
			// terminal reaction mark; markDone is itself deduplicated.
			h.markDone(root, issue)
		}
		if n == 0 && askTok != "" && !fsOutcomeUnknown(err) {
			// A definite rejection of the first (mention-bearing) chunk
			// proves the reminder never left. Re-deliver the question as
			// plain text; once any plain chunk is confirmed the round stays
			// consumed (a partial or full plain ask must never re-mention).
			// If the fallback delivers nothing and is definitely rejected
			// too, restore the pre-ask state so a redelivery may remind.
			delivered, unknown := h.sendPlainAsk(ctx, root, project, issue, c, plainAsk)
			if delivered == 0 && !unknown {
				h.rollbackAttentionSnapshot(askConvID, askPrev)
			}
		}
		return
	}
	if plainAsk != "" && askVerified && it.Status == "running" && it.QuestionID != "" && it.QuestionID == c.RequestID {
		// The question was verified live above and its text is enough for the
		// answer card, but the emitted notification item carries only identity.
		// Give the card a private copy with the verified ask and the exact
		// displayed QuestionID bound into its signed reply button; ordinary
		// topic messages stay unbound comments.
		cardItem := it
		rf := protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: it.QuestionID, Question: c.Text}
		if it.Result != nil {
			rf = *it.Result
			if rf.Kind == "" {
				rf.Kind = protocol.ResultNeedsInput
			}
			if rf.WaitID == "" {
				rf.WaitID = it.QuestionID
			}
			if rf.Question == "" {
				rf.Question = c.Text
			}
		}
		cardItem.Result = &rf
		// #1065: the verified question's explicit choices travel with the
		// card, so the topic offers one-click answers bound to the exact
		// shown question; the recommendation is a display marker only.
		ch := questionChoices{QuestionID: it.QuestionID, Options: protocol.NormalizeOptions(c.Options)}
		ch.Recommend, _ = protocol.NormalizeRecommendedOption(ch.Options, c.RecommendedOption)
		h.questionActions(ctx, root, c.RequestID, cardItem, ch, c.At)
		return
	}
	if c.Role == "server" {
		if done {
			// The completion send, the topic reaction and the mark all run
			// outside the delivery lock so a slow or blocked Feishu request
			// never keeps Team events waiting (#624). The observation itself
			// is still an attention writer and must not interleave with a
			// concurrent snapshot window's rollback on the same topic, so it
			// takes the delivery lock after the provider I/O above, holding
			// only the pure persisted-state mutation. A closed item opens no
			// round and renders no card, so the observation never sits
			// inside a snapshot window itself; holding the lock here only
			// orders it against one.
			h.delivery.Lock()
			h.observeAttention(root, project, issue, it, c.RequestID, c.At)
			h.delivery.Unlock()
			// The completion reply failed, but the topic still deserves its
			// terminal reaction mark; markDone is itself deduplicated.
			h.markDone(root, issue)
			return
		}
		// The action card commits an attention round and holds its rollback
		// snapshot across the provider request. Serialize it against the
		// process path's card window and the Lead-ask round so same-topic
		// snapshots and restores never interleave.
		h.delivery.Lock()
		if it.Status == "approval" && strings.HasPrefix(c.Text, "本次执行结束。") {
			// The run-end line of a candidate resting in approval is not the
			// approval notice (#783): the stable approval notice already owns
			// the approval action card, its @ round and the round ledger.
			// Sending another approval card from this release summary would
			// double the card, and observing its later timestamp would push
			// the attention floor past the approval notice's own event so a
			// concurrent delivery could lose its @. Only the text line goes
			// out here.
			h.delivery.Unlock()
			return
		}
		h.actionsTracked(ctx, root, c.RequestID, it, c.At, tr)
		// Every delivered state announcement observes the item — after the
		// card marked it, so the round's own announcement cannot be mistaken
		// for a replay: once the item shows no open hold, approval or
		// unanswered Lead question, the round marker retires, whatever
		// supported path resolved it — card action, direct topic reply or Web
		// Console. Lead comments do not observe: their carried status is not
		// the state announcement.
		h.observeAttention(root, project, issue, it, c.RequestID, c.At)
		h.delivery.Unlock()
		return
	}
}

// questionCurrent confirms through the connector's existing issue read that
// qid is still the live unanswered Lead question. Any read error or missing
// lease/question fails closed: the ask text still delivers without a mention.
func (h *feishuHub) questionCurrent(ctx context.Context, project, issue, qid string) bool {
	if qid == "" {
		return false
	}
	it, err := h.eng.desk.Item(ctx, project, issue)
	if err != nil {
		h.logf("intake: 飞书 Lead 提问核对未确认，本轮不携带@: %s", errMessage(err, h.secrets))
		return false
	}
	return it.QuestionID == qid && attentionOpen(it)
}

// sendPlainAsk re-delivers a Lead question as plain text after the
// mention-bearing first chunk was definitely rejected: the ask itself must
// still reach the topic even when its mention cannot. It reports how many
// chunks were confirmed and whether any failure had an unknown outcome, so
// the caller preserves the consumed round after partial success and restores
// it only after a total definite failure.
func (h *feishuHub) sendPlainAsk(ctx context.Context, root, project, issue string, c protocol.Comment, plain string) (delivered int, unknown bool) {
	parts := replyChunks(plain)
	for m, ch := range parts {
		key := fmt.Sprintf("%s/%s/%s/%d", c.Role, root, c.RequestID, m)
		f := auditFact{Project: project, Issue: issue, Entry: auditEntryPlainAsk,
			RequestID: c.RequestID, Outcome: auditSent,
			Effect: "plain chunk " + strconv.Itoa(m+1) + "/" + strconv.Itoa(len(parts))}
		att := h.beginAttempt(auditAttemptMeta{Kind: "topic_plain_ask", Target: root,
			RequestID: c.RequestID}, f)
		id, err := h.cli.replyReceipt(ctx, root, key, ch)
		f.MessageID = id
		if err != nil {
			f.Outcome = auditFailed
			if fsOutcomeUnknown(err) {
				f.Outcome = auditUnconfirmed
			}
			f.Reason = errMessage(err, h.secrets)
			h.finishAttempt(att, f)
			h.logf("intake: 飞书话题纯文本重发未确认: %s", errMessage(err, h.secrets))
			return delivered, fsOutcomeUnknown(err)
		}
		h.finishAttempt(att, f)
		delivered++
	}
	return delivered, false
}

// replyChunks splits a reply into fsMaxReply-rune chunks, moving a boundary
// back before an unterminated <at> tag so a mention tag always travels
// whole in one chunk — a large approver list can never split one across
// chunks.
func replyChunks(body string) []string {
	r := []rune(body)
	var out []string
	for len(r) > 0 {
		cut := len(r)
		if cut > fsMaxReply {
			cut = fsMaxReply
			if lt := lastTagStart(r[:cut]); lt >= 0 {
				cut = lt
			}
			if cut == 0 {
				cut = fsMaxReply // pathological: a tag alone longer than a chunk
			}
		}
		out = append(out, string(r[:cut]))
		r = r[cut:]
	}
	return out
}

// lastTagStart returns the index of the last "<at" inside r whose tag is not
// closed within r, or -1 when every tag in r is complete (the first "<at"
// found from the end decides: if it closes, every earlier one closes too).
func lastTagStart(r []rune) int {
	for i := len(r) - 1; i >= 0; i-- {
		if r[i] != '<' || i+3 > len(r) || string(r[i:i+3]) != "<at" {
			continue
		}
		if strings.IndexRune(string(r[i:]), '>') >= 0 {
			return -1
		}
		return i
	}
	return -1
}

// claimOutbound is the completion-path wrapper: it reports only whether
// this caller may proceed. The completion path keeps its original boolean
// interface; the receipt-bearing approval path
// (#783) reads the outcome class via claimOutboundStatus.
func (h *feishuHub) claimOutbound(key string) bool {
	_, res, _ := h.claimOutboundStatus(key)
	return res == claimProceed
}

// outboundClaim is the result of claiming one notice part: proceed (the
// intent is durably persisted, the caller may POST), exists (this exact
// part was already attempted; prior carries its outcome class), or failed
// (the intent could not be persisted, so the caller must not send — a
// crash before the write would leave the send unrecorded and a redelivery
// would duplicate it).
type outboundClaim int

const (
	claimProceed outboundClaim = iota
	claimExists
	claimFailed
)

// claimOutboundStatus persists the intent to send one server notice part
// before its POST and reports whether this caller may proceed plus the
// prior outcome class recorded on an existing claim. The intent lives in
// the durable event table under fsDedupOut, so a restart reads back the
// same suppression and the same class. A failed save cancels the send and
// returns its wrapped cause: the Server's redelivery of the same stable
// RequestID retries once persistence recovers, while the bounded audit
// record keeps the failure diagnosable.
func (h *feishuHub) claimOutboundStatus(key string) (string, outboundClaim, error) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	k := fsDedupOut + key
	if rec, ok := h.eng.st.st.Events[k]; ok {
		return rec.Status, claimExists, nil
	}
	h.eng.st.st.Events[k] = eventRecord{At: h.eng.st.now()}
	if err := h.eng.st.save(); err != nil {
		delete(h.eng.st.st.Events, k)
		return "", claimFailed, causef("保存飞书话题发送记录", h.secrets, err)
	}
	return "", claimProceed, nil
}

// settleOutbound records the outcome class of an attempted notice part
// whose claim stays: only "unknown" is written, so a later replay of the
// same notice knows the part may have landed and must never resend it.
// (The terminal receipt attempt claim #1106 relies on the claim's existence
// alone and records no outcome class.)
func (h *feishuHub) settleOutbound(key, status string) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	k := fsDedupOut + key
	rec, ok := h.eng.st.st.Events[k]
	if !ok {
		return
	}
	rec.Status = status
	h.eng.st.st.Events[k] = rec
	if err := h.eng.st.save(); err != nil {
		// The claim itself is persisted, so the fail-safe no-resend already
		// holds; the lost class only degrades the receipt to confirmed.
		h.logf("intake: feishu 通知结果类别未持久化: %s", errMessage(err, h.secrets))
	}
}

// releaseOutbound drops one persisted outbound intent after a definite
// non-send: nothing reached the provider, so a later redelivery of the
// same stable RequestID may retry with the same key and uuid.
func (h *feishuHub) releaseOutbound(key string) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	delete(h.eng.st.st.Events, fsDedupOut+key)
	if err := h.eng.st.save(); err != nil {
		h.logf("intake: feishu 通知去重标识释放未持久化: %s", errMessage(err, h.secrets))
	}
}

// ensureAutoRoot returns the auto-created dedicated topic root for an
// issue — any origin (#1142) — anchoring it with at most one top-level
// message per issue and bound group.
// The caller holds h.delivery.Lock. The request — stable dedup uuid and its
// exact body — is persisted before the POST (sentinel discipline): the
// binding is written only after the provider echoes a valid message id. The
// saved request is cleared only when this very first attempt provably never
// left the process (definite non-send); any outcome after the request may
// have reached the provider — or any failure while an earlier attempt is
// still unconfirmed — keeps the request, and a retry inside the Feishu uuid
// validity window reuses the same uuid and body. Past that window the saved
// request drives a reconciliation: the original message is looked up in the
// bound chat's history and re-bound, never resent blindly.
func (h *feishuHub) ensureAutoRoot(project, issue string, it protocol.Item) string {
	_, root := h.ensureAutoRootConv(project, issue, it)
	return root
}

// ensureAutoRootConv is ensureAutoRoot returning the dedicated conversation
// next to the root, so per-conversation delivery state (progress slots,
// attention windows) can key on it. The caller holds h.delivery.Lock.
func (h *feishuHub) ensureAutoRootConv(project, issue string, it protocol.Item) (*conversation, string) {
	chat := h.rootChatFor(project, issue)
	if chat == "" {
		return nil, ""
	}
	text := "#" + issue + " " + clipRunes(strings.TrimSpace(it.Issue.Title), 200)
	if it.Issue.URL != "" {
		text += "\n" + it.Issue.URL
	}
	text += "\n🚀 已开工，本话题播报该工单的进展，群内成员可直接回复。"
	content, _ := json.Marshal(map[string]string{"text": text})
	conv, p, state := h.autoRootRequest(project, issue, chat, string(content))
	if conv == nil {
		return nil, ""
	}
	h.eng.mu.Lock()
	if c := h.eng.st.st.Convs[conv.ID]; c != nil && c.IssueURL == "" && it.Issue.URL != "" {
		c.IssueURL = it.Issue.URL
	}
	h.eng.mu.Unlock()
	switch state {
	case rootBound:
		// The binding landed between the filter pass and here; the empty-key
		// postRoot branch must never run.
		return conv, conv.Root
	case rootStart, rootRetry:
		return conv, h.sendAutoRoot(p, conv, state == rootStart, project, issue, chat)
	case rootExpired:
		if p.Content == "" {
			h.audit(auditFact{Project: project, Issue: issue, Entry: auditEntryRootReconcile,
				RequestID: p.Key, Outcome: auditFailed, Reason: "自动开话题请求缺少正文，无法核对原消息，保留待查"})
			h.logf("intake: feishu 自动开话题请求缺少正文，无法核对原消息，保留待查")
			return conv, ""
		}
		return conv, h.reconcileAutoRoot(p, conv.Chat, project, issue)
	}
	return conv, ""
}

// rootChatFor resolves the bound Feishu GROUP that hosts an issue's
// dedicated auto topic (#1142): the hub's socket group when one is bound,
// otherwise a group conversation the issue is bound to — the same group the
// issue was created from, so the auto topic stays a sibling of the demand
// topic and the (project, issue, group) uniqueness invariant holds. A P2P
// conversation is never a hosting group: topics anchor only into bound
// groups, so a p2p-origin issue in a webhook-only hub gets no topic. When
// several bound groups know the issue, the group whose conversation's own
// confirm record created the issue wins; otherwise the smallest chat id is
// returned, so the map iteration order can never pick a group arbitrarily.
func (h *feishuHub) rootChatFor(project, issue string) string {
	if h.cfg.socketChat != "" {
		return h.cfg.socketChat
	}
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	var candidates, creators []string
	seen := map[string]bool{}
	for _, c := range h.eng.st.st.Convs {
		if c.Kind != "feishu" || c.Auto || c.Reused || c.Root == "" ||
			c.Project != project || !c.hasIssue(issue) || !h.eng.fsBotMatch(c) ||
			!strings.HasPrefix(c.User, fsIDPre+fsChatGrp+":") {
			continue
		}
		if !seen[c.Chat] {
			seen[c.Chat] = true
			candidates = append(candidates, c.Chat)
			if c.createdIssue(issue) {
				creators = append(creators, c.Chat)
			}
		}
	}
	sort.Strings(candidates)
	sort.Strings(creators)
	if len(creators) > 0 {
		return creators[0]
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}

// sendAutoRoot POSTs the saved auto-root request once. The caller holds
// h.delivery.Lock.
func (h *feishuHub) sendAutoRoot(p *fsRootPending, conv *conversation, first bool, project, issue, chat string) string {
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	f := auditFact{Project: project, Issue: issue, Entry: auditEntryAutoRoot,
		RequestID: p.Key, Outcome: auditSent, Effect: "auto topic root"}
	att := h.beginAttempt(auditAttemptMeta{Kind: "auto_root", ConvID: conv.ID, Target: chat,
		RequestID: p.Key, LookupContent: p.Content, LookupSince: p.First}, f)
	id, err := h.cli.postRoot(ctx, "feishu 自动开话题", chat, p.Key, p.MsgType, p.Content)
	if err == nil && !validFsID(id) {
		// The provider accepted the body but the receipt is unusable: whether
		// the topic exists is unknown.
		err = unknownFailf("feishu 自动开话题", "服务未返回消息号")
	}
	f.MessageID = id
	if err == nil {
		h.finishAttempt(att, f)
		h.eng.mu.Lock()
		if c := h.eng.st.st.Convs[conv.ID]; c != nil {
			c.Root, c.RootPending = id, nil
			if e := h.eng.st.save(); e != nil {
				// The root exists with this id; the in-memory binding keeps the
				// topic alive until the process exits.
				h.logf("intake: feishu 自动开话题绑定未持久化: %s", errMessage(e, h.secrets))
			}
		}
		h.eng.mu.Unlock()
		return id
	}
	if fsOutcomeUnknown(err) || !first {
		// The provider may have anchored the topic — now or on an earlier
		// attempt: keep the saved request and its uuid, never resend on a
		// guess. Past the window reconciliation takes over.
		f.Outcome, f.Reason = auditUnconfirmed, errMessage(err, h.secrets)
		h.finishAttempt(att, f)
		h.logf("intake: feishu 自动开话题结果未确认: %s", errMessage(err, h.secrets))
		return ""
	}
	f.Outcome, f.Reason = auditFailed, errMessage(err, h.secrets)
	h.finishAttempt(att, f)
	// Definite non-send of the very first attempt: the message never left
	// the process, so the saved request clears for a fresh recovery.
	h.eng.mu.Lock()
	if c := h.eng.st.st.Convs[conv.ID]; c != nil {
		c.RootPending = nil
		if e := h.eng.st.save(); e != nil {
			h.logf("intake: feishu 自动开话题失败记录未持久化: %s", errMessage(e, h.secrets))
		}
	}
	h.eng.mu.Unlock()
	h.logf("intake: feishu 自动开话题未送达: %s", errMessage(err, h.secrets))
	return ""
}

// reconcileAutoRoot re-binds the original auto-root message after the uuid
// window: it looks the exact saved body up in the bound chat's recent
// history and binds the matched top-level text message. It never resends.
// The caller holds h.delivery.Lock.
func (h *feishuHub) reconcileAutoRoot(p *fsRootPending, chat, project, issue string) string {
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	id, err := h.cli.findChatMessage(ctx, "feishu 自动开话题核对", chat, p.Content, p.First.Add(-fsRootWindow))
	f := auditFact{Project: project, Issue: issue, Entry: auditEntryRootReconcile,
		RequestID: p.Key, MessageID: id, Outcome: auditReconciled, Effect: "auto root rebound from history"}
	if err != nil {
		f.Outcome, f.Reason = auditFailed, errMessage(err, h.secrets)
		h.audit(f)
		h.logf("intake: feishu 自动开话题核对失败: %s", errMessage(err, h.secrets))
		return ""
	}
	if id == "" {
		f.MessageID = ""
		f.Outcome, f.Reason = auditFailed, "未找到原消息，保留待查"
		h.audit(f)
		h.logf("intake: feishu 自动开话题核对未找到原消息，保留待查")
		return ""
	}
	h.eng.mu.Lock()
	bound := false
	for _, c := range h.eng.st.st.Convs {
		if c.Kind == "feishu" && c.Auto && c.RootPending == p && h.eng.fsBotMatch(c) {
			c.Root, c.RootPending = id, nil
			if e := h.eng.st.save(); e != nil {
				h.logf("intake: feishu 自动开话题绑定未持久化: %s", errMessage(e, h.secrets))
			}
			bound = true
			break
		}
	}
	h.eng.mu.Unlock()
	if !bound {
		f.Outcome, f.Reason = auditFailed, "找不到待绑定的自动话题"
		h.audit(f)
		return ""
	}
	h.audit(f)
	return id
}

// autoRootRequest finds or creates the auto conversation for an issue and
// returns it with the saved request for this notice and what may be done
// with it. The caller holds h.delivery.Lock; the returned conversation is
// only re-read by ID after the network step, outside every lock.
func (h *feishuHub) autoRootRequest(project, issue, chat, content string) (*conversation, *fsRootPending, rootAttempt) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	var conv *conversation
	for _, c := range h.eng.st.st.Convs {
		if c.Kind == "feishu" && c.Auto && !c.Reused && c.Project == project && c.IssueID == issue && c.Chat == chat && h.eng.fsBotMatch(c) {
			conv = c
			break
		}
	}
	if conv == nil {
		conv = h.eng.st.newConversation("feishu", fsAutoUser, project, chat)
		conv.Bot = h.cfg.AppID
		conv.Auto = true
		conv.IssueID = issue
	}
	if conv.Root != "" {
		return conv, nil, rootBound
	}
	now := h.eng.st.now()
	if p := conv.RootPending; p != nil {
		if now.Sub(p.First) > fsRootWindow || p.Content == "" {
			// The first attempt's outcome is unknown and its uuid is past the
			// provider's validity (or the request predates the saved body):
			// no resend; only reconciliation may bind the original message.
			return conv, p, rootExpired
		}
		return conv, p, rootRetry
	}
	key := "root-" + project + "-" + issue + "-" + strconv.FormatInt(now.UnixNano(), 36)
	p := &fsRootPending{Key: key, MsgType: "text", Content: content, First: now}
	conv.RootPending = p
	if err := h.eng.st.save(); err != nil {
		conv.RootPending = nil // nothing was sent; a later notice may try again
		h.logf("intake: feishu 自动开话题请求未持久化，首发取消: %s", errMessage(err, h.secrets))
		return nil, nil, rootExpired
	}
	return conv, p, rootStart
}

func (h *feishuHub) actions(ctx context.Context, root, key string, it protocol.Item, at ...time.Time) {
	if _, err := h.sendActions(ctx, root, key, it, at...); err != nil {
		h.logf("飞书工单操作卡片未确认送达 %s", errMessage(err, h.secrets))
	}
}

// questionActions sends one answer card carrying the active Lead question's
// explicit choices (#1065); the recommendation marker renders on its button.
func (h *feishuHub) questionActions(ctx context.Context, root, key string, it protocol.Item, ch questionChoices, at ...time.Time) {
	if _, err := h.sendCard(ctx, root, key, it, ch, at...); err != nil {
		h.logf("飞书提问答复卡片未确认送达 %s", errMessage(err, h.secrets))
	}
}

// Lifecycle notices stay in the original Web conversation. Lead replies
// already come from the Issue itself. A notice carries the server's stable
// request id: it is stored with the persisted message and a replay of the
// same id — a restarted server re-announcing an owed completion — never
// appends a duplicate line.
func (e *Engine) notifyWeb(it protocol.Item, c protocol.Comment) {
	if c.Role != "server" || c.ID != "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, conv := range e.st.st.Convs {
		if conv.Kind != "web" || conv.Project != it.Project || !conv.hasIssue(it.Issue.ID) {
			continue
		}
		if c.RequestID != "" {
			dup := false
			for _, m := range conv.Messages {
				if m.Role == "server" && m.RequestID == c.RequestID {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
		}
		e.appendMessageLocked(conv, message{Role: "server", Text: c.Text, At: c.At, RequestID: c.RequestID})
		trimMessages(conv)
		if err := e.saveLocked(); err != nil {
			e.logf("Web 工单通知保存失败 %s", errMessage(err, e.secrets))
		}
	}
}
