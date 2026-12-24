package connector

import (
	"context"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// outboundUnknown is the persisted outcome class of a claimed notice part
// whose send ended with an undetermined result: a replay of the same notice
// must neither resend the part nor re-trigger the attention round (@).
const outboundUnknown = "unknown"

// approvalShaped reports whether one server comment is the owed approval
// notice of issue #783: a state announcement (no message edit), for an item
// resting in the approval hold with a live candidate head. Only such a
// notice is delivered under the receipt-bearing subscription and deduped
// part-by-part on the persisted outbound claims.
func approvalShaped(c protocol.Comment, it protocol.Item) bool {
	return c.Role == "server" && c.ID == "" && it.Status == "approval" &&
		it.PR.Head != "" && !it.PR.Merged && !it.PR.Closed
}

// noticeTrack accumulates the three-class send receipt of one approval
// notice. Every part (reply chunk, action card) adds its observed class;
// the receipt the connector reports is the worst of them, so the Server
// settles its persisted identifier only when every part confirmed, keeps
// and replays when a part definitely did not send (only that part is then
// missing), and keeps without re-@ when any outcome is unknown. add is
// nil-safe: a nil track simply discards.
type noticeTrack struct {
	s protocol.NoticeReceiptStatus
}

func noticeRank(s protocol.NoticeReceiptStatus) int {
	switch s {
	case protocol.ReceiptNotSent:
		return 1
	case protocol.ReceiptUnknown:
		return 2
	}
	return 0
}

func (t *noticeTrack) add(s protocol.NoticeReceiptStatus) {
	if t == nil {
		return
	}
	if noticeRank(s) > noticeRank(t.s) {
		t.s = s
	}
}

// notifyApproval is the receipt-bearing entry the Server's OnApprovalNotice
// subscription invokes for one owed approval notice. It delivers the notice
// through the ordinary path — the same topic reply, action card and
// attention @ semantics — while tracking each part's outcome, then reports
// one receipt bound to the stable notification identifier (the RequestID).
// The Server settles its armed identifier from this receipt's class and
// never from the callback's mere return.
func (h *feishuHub) notifyApproval(it protocol.Item, c protocol.Comment) protocol.NoticeReceipt {
	tr := &noticeTrack{s: protocol.ReceiptConfirmed}
	h.notifyIssueTracked(it, c, tr)
	return protocol.NoticeReceipt{Notice: c.RequestID, Status: tr.s}
}

// actionsTracked sends the state action card and records its outcome class
// on the notice track. The card claim is its own outbound key, independent
// of the reply chunks: when the topic reply succeeded but the card
// definitely failed, only the card's claim is released, so a replay of the
// same notice resends exactly the missing card — with its attention round,
// whose snapshot sendActions rolled back — and never duplicates the reply
// or the @.
func (h *feishuHub) actionsTracked(ctx context.Context, root, key string, it protocol.Item, at time.Time, tr *noticeTrack) {
	if tr == nil {
		h.actions(ctx, root, key, it, at)
		return
	}
	cardKey := "card/" + root + "/" + key
	prior, res, claimErr := h.claimOutboundStatus(cardKey)
	if res != claimProceed {
		if res == claimExists {
			// The card part was already attempted under this notice: a replay
			// neither sends a second card nor re-marks the attention round (the
			// persisted attention ledger already holds the event). An unknown
			// prior outcome keeps the receipt unknown — fail-safe, no re-@.
			auditProject, auditIssue := "", ""
			if it.Project == h.cfg.Project {
				auditProject, auditIssue = it.Project, it.Issue.ID
			}
			h.audit(auditFact{Project: auditProject, Issue: auditIssue, Entry: auditEntryCardSend,
				RequestID: key + "/actions", Candidate: it.PR.Head, Outcome: auditDedup,
				Reason: "outbound_already_attempted"})
			if prior == outboundUnknown {
				tr.add(protocol.ReceiptUnknown)
			} else {
				tr.add(protocol.ReceiptConfirmed)
			}
		} else {
			// The claim could not be persisted, so the card send is cancelled
			// before the POST: the part is provably not sent and the Server's
			// next reconciliation retries it once persistence recovers.
			auditProject, auditIssue := "", ""
			if it.Project == h.cfg.Project {
				auditProject, auditIssue = it.Project, it.Issue.ID
			}
			reason := "claim_not_persisted"
			if claimErr != nil {
				reason = errMessage(claimErr, h.secrets)
				h.logf("intake: %s", reason)
			}
			h.audit(auditFact{Project: auditProject, Issue: auditIssue, Entry: auditEntryCardSend,
				RequestID: key + "/actions", Candidate: it.PR.Head, Outcome: auditFailed,
				Reason: reason})
			tr.add(protocol.ReceiptNotSent)
		}
		return
	}
	delivered, err := h.sendActions(ctx, root, key, it, at)
	switch {
	case err == nil && delivered:
		tr.add(protocol.ReceiptConfirmed)
	case err == nil:
		// Skipped by a documented rule (no card for the status, no bound
		// topic, foreign project): nothing reached the platform, so the
		// part is not sent — the claim is released and a later
		// reconciliation may safely retry once the precondition holds.
		h.releaseOutbound(cardKey)
		tr.add(protocol.ReceiptNotSent)
	case fsOutcomeUnknown(err):
		h.settleOutbound(cardKey, outboundUnknown)
		tr.add(protocol.ReceiptUnknown)
	default:
		h.releaseOutbound(cardKey)
		tr.add(protocol.ReceiptNotSent)
	}
}
