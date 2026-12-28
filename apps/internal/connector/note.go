package connector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// noteRequestIDPrefix marks a desk comment written by the controlled
// natural-language relay path (#999). The rest of the request id is a
// digest of the ORIGINAL send event (sender, scope, target, trigger
// message), so the same event always reconciles against its own precise
// receipt — and an independent later request of the same words is a new
// event that sends normally.
const noteRequestIDPrefix = "note-"

// noteTextMaxRunes mirrors the Intake-side relay bound; the Connector
// re-checks before any external write instead of trusting the round's
// tool-layer validation alone.
const noteTextMaxRunes = 64000

// noteRound derives the stable request identity of one relay event: the
// same (sender, project, issue, trigger message) hashes to the same id on
// every replay, and any other event — including a later independent relay
// of identical text — hashes to a different one.
func noteRound(user, project, issue, triggerID string) (key, round string) {
	key = sendKey(user, project, issue, triggerID)
	sum := sha256.Sum256([]byte(user + "\x00" + project + "\x00" + issue + "\x00" + triggerID))
	return key, noteRequestIDPrefix + hex.EncodeToString(sum[:16])
}

// relayNote performs the single controlled handoff write for one round's
// recorded note (#999). Entered with e.mu held from the round's result
// handling; external desk calls run outside the lock. Guarantees:
//   - authority: the target must be one of the conversation's persisted
//     associations — the same single source the round request carried;
//     Intake's check is re-verified here before any write;
//   - only the specified content is sent, verbatim, with no draft, todo
//     reply credential or other context attached;
//   - idempotency by event: the request identity is derived from the
//     original send event (trigger message), so a replayed or retried
//     event reconciles against its own precise receipt (RequestID match
//     on the desk) and never writes a second comment, while a genuinely
//     new request of the same words is a new event that sends normally;
//   - unknown outcome: the write is armed before dispatch, a failed
//     comment is reconciled by request id, and an unverifiable result
//     reports a bounded redacted 503 while the content stays in the
//     conversation — never a blind second comment.
func (e *Engine) relayNote(ctx context.Context, c *conversation, triggerID string, n *dialog.RelayNote) (string, error) {
	project, issueID := c.Project, n.Issue
	// Authority re-check under the lock, from the conversation's own
	// persisted associations.
	if !slices.Contains(c.issueIDs(), issueID) {
		return "", failStatus(403, "转交", "目标工单不在本会话关联内，已拒绝转交")
	}
	text := strings.TrimSpace(n.Text)
	if text == "" || len([]rune(text)) > noteTextMaxRunes {
		return "", failStatus(400, "转交", "转交内容为空或超限，未发送")
	}
	if triggerID == "" {
		// Without a stable event identity there is no reconcilable request:
		// refuse instead of writing an unreconcilable public comment.
		return "", failStatus(409, "转交", "缺少稳定的发送事件标识，未写入转交")
	}
	key, round := noteRound(c.User, project, issueID, triggerID)
	fp := sendFingerprint(text, nil)
	// The event's reconciliation state is read while the entry lock (from
	// the round's result handling) is still held; the desk reads below run
	// outside it. Only the pending send's own precise receipt (RequestID
	// == round) may conclude the outcome; the same words from another
	// author or another event never do.
	rec, hasRec := e.st.st.Sends[key]
	if !hasRec {
		// Real recovery entries (#999): a Web retry re-journals the retained
		// input under a fresh message id and a Feishu retry arrives as a new
		// message — a new trigger identity each time. A still-unresolved
		// pending relay of the same content to the same issue from this
		// conversation is the SAME send attempt, so its request identity is
		// adopted and reconciled instead of arming a second comment. A
		// committed record is never adopted: an independent later request of
		// the same words is a new event and sends normally.
		a, n, ok := e.adoptPendingNoteLocked(c, issueID, fp)
		if n > 1 {
			// Several unresolved candidates mean this send attempt already
			// raced twice; guessing between them could arm yet another
			// comment. The user is told to check the desk first and nothing
			// is written or armed here.
			return "", failStatus(409, "转交", "发现多条同内容的未核对转交记录，为避免重复发送未新增写入；请先在工单上核对是否已送达，再重试")
		}
		if ok {
			key, round, rec, hasRec = a.key, a.round, a.rec, true
		}
	}
	e.mu.Unlock()
	defer e.mu.Lock()
	if hasRec {
		switch {
		case rec.Fingerprint != fp:
			return "", failStatus(409, "转交", "同一发送事件已绑定不同内容，已拒绝")
		case rec.Status == sendCommitted:
			return e.commitRelayNote(c, key, "已转交：本次发送事件的回执此前已确认，未重复发送。")
		default:
			// Pending: an earlier attempt's outcome is not proven. A
			// successful desk read with the exact receipt proves delivery;
			// a successful read without it permits the retry write under
			// the SAME request id, so the desk can still dedup and a
			// later replay reconciles to the same identity.
			item, err := e.verifyRelaySend(ctx, project, issueID, round, text)
			if err != nil {
				return "", err
			}
			if item != nil {
				return e.commitRelayNote(c, key, "已转交：核对到本事件此前的发送已送达，未重复发送。")
			}
		}
	}
	if err := e.armPendingSend(key, fp, c.ID, nil, round, issueID); err != nil {
		return "", err
	}
	commentErr := e.desk.Comment(ctx, project, issueID, protocol.Comment{Role: "user", Text: text, RequestID: round})
	if commentErr != nil {
		// A locally decidable refusal wrote nothing: report the conflict
		// directly instead of probing for an unknown outcome.
		if errors.Is(commentErr, protocol.ErrReplyConflict) {
			return "", failStatus(409, "转交", "工单等待状态已变化，未写入转交，请稍后重试")
		}
		// Unknown outcome: the desk read decides — never a blind rewrite.
		item, verr := e.verifyRelaySend(ctx, project, issueID, round, text)
		if verr != nil {
			return "", verr
		}
		if item == nil {
			return "", failStatus(503, "转交", "转交结果尚未确认，转交内容已保留，请稍后重试以核对，未重复发送：%s", redact(commentErr.Error(), e.secrets))
		}
	}
	return e.commitRelayNote(c, key, "已按你的要求把指定内容转交到工单 #"+issueID+"（仅发送了你指定的内容）。")
}

// noteAdoption is one pending relay send found for recovery adoption.
type noteAdoption struct {
	key, round string
	rec        sendRecord
}

// adoptPendingNoteLocked finds this conversation's still-unresolved relay
// of the same content to the same issue, entered with e.mu held. Exactly
// one match is adopted; several would mean the same send attempt already
// raced twice, which is refused rather than guessed between — the caller
// reports the ambiguity instead of arming yet another candidate.
func (e *Engine) adoptPendingNoteLocked(c *conversation, issueID, fp string) (a noteAdoption, n int, ok bool) {
	var found []noteAdoption
	for k, r := range e.st.st.Sends {
		if r.ConvID == c.ID && r.Status == sendPending && r.Fingerprint == fp &&
			r.Issue == issueID && strings.HasPrefix(r.Round, noteRequestIDPrefix) {
			found = append(found, noteAdoption{k, r.Round, r})
		}
	}
	if len(found) != 1 {
		return noteAdoption{}, len(found), false
	}
	return found[0], 1, true
}

// commitRelayNote records the relay outcome's local facts under the lock:
// the send record state and the durable save. Entered with e.mu NOT held.
// The receipt is returned even when the local persist fails: the desk
// write is the authoritative fact and the user must see it.
func (e *Engine) commitRelayNote(c *conversation, key, receipt string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if key != "" {
		if prev, ok := e.st.st.Sends[key]; ok {
			committed := prev
			committed.Status, committed.Attachments = sendCommitted, nil
			e.st.st.Sends[key] = committed
		}
	}
	c.ArchivedAt = time.Time{}
	c.UpdatedAt = e.st.now()
	if err := e.saveLocked(); err != nil {
		return receipt, failStatus(503, "转交", "评论已发送，本地记录失败，请核对工单：%s", redact(err.Error(), e.secrets))
	}
	return receipt, nil
}

// relayTriggerID resolves the current round's stable event identity from
// the trigger the round was opened with. A start round has no user speech
// and never relays.
func relayTriggerID(q dialog.Request) string {
	if id := q.TriggerMessageID(); id != "" {
		return id
	}
	return ""
}

// verifyRelaySend reads the desk with the shared send reconciliation and
// rewords its failure for the relay's channels. A 409 from verifySend is a
// decidable conflict — the same request id is already bound to different
// role or content on the desk — and must stay a 409 with an actionable
// message; only an unreadable desk (503) is reported as an unknown outcome
// whose recovery is resending the same content, since the derived request
// id is an internal identity the user never sees and the event adoption
// converges a resend onto the same request id automatically.
func (e *Engine) verifyRelaySend(ctx context.Context, project, issue, round, text string) (*protocol.Item, error) {
	item, err := e.verifySend(ctx, project, issue, round, text)
	if err != nil {
		var pe *dialog.PhaseError
		if errors.As(err, &pe) && pe.Status == 409 {
			return nil, failStatus(409, "转交", "同一转交记录在工单上已对应不同的角色或内容，属于明确冲突，未新增写入；请先在工单上核对后再重试")
		}
		return nil, failStatus(503, "转交", "转交结果未知且暂时无法核对，转交内容已保留，请在原对话重发同一内容以核对，未重复发送")
	}
	return item, nil
}
