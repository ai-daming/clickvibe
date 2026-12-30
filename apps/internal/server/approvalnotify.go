package server

import (
	"context"
	"log/slog"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// approvalNotice dispatches the approval notice a candidate owes the moment
// its decision rests in Hold "approval" with the delivery settled (#783):
// the exact candidate passed its pre-approval hosted-CI gate, so the bound
// channels may send the approval card and run their attention (@) round.
// The emission goes out under the stable identifier the decision armed —
// a duplicate reconciliation pass or a restarted Server replays the very
// same identifier, and the channels dedupe on it, so the replay never
// doubles the card or the @ round.
//
// Routing contract: the notice is booked only on the receipt-carrying
// channels registered through OnApprovalNotice, so a channel registered for
// both subscriptions receives it exactly once. When no approval channel is
// registered at all, the notice falls back to the ordinary emit, so a
// legacy connector still sees the approval line and behaves as before; no
// receipt exists on that path and nothing is owed afterwards.
//
// Settlement follows the receipts, never the callback return alone: every
// registered channel must report ReceiptConfirmed before the persisted
// identifier clears; a not_sent or unknown receipt keeps it armed, so the
// next reconciliation replays the same identifier — the not_sent channel
// receives what it is still owed, and the unknown one keeps its fail-safe
// no-duplicate-@ behaviour on its own dedup. The callback runs outside
// every lock and the settlement runs under the issue-keyed lock with a
// bounded context, so channel I/O never holds the project lock.
func (s *Server) approvalNotice(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	notice := d.ApprovalNotice
	// The strict identity guard: a resting approval announces only under an
	// identifier that belongs to the candidate head the record carries now.
	// A stale identifier left over from an earlier head announces nothing —
	// the replay verifies the candidate's external facts first, and the
	// recovery or the next arm decides what the changed candidate owes.
	if !approvalNoticeOwed(d, pr.Name, i.ID) {
		return nil
	}
	key := "approval:" + pr.Name + "/" + i.ID
	s.finishMu.Lock()
	if s.finishPending == nil {
		s.finishPending = map[string]bool{}
	}
	if s.finishPending[key] {
		s.finishMu.Unlock()
		return nil
	}
	s.finishPending[key] = true
	s.notifyBackgroundChanged()
	s.finishMu.Unlock()
	unmark := func() {
		s.finishMu.Lock()
		delete(s.finishPending, key)
		s.finishMu.Unlock()
		s.notifyBackgroundChanged()
	}

	// The notice renders the resting approval hold itself, not the live
	// claim still finishing its round: the candidate has already entered
	// Hold "approval" with the delivery settled, so the channel must see
	// that status and its approval facts (reason, protected paths, CI)
	// exactly as the Web Console reads them after the release.
	it := s.displayItem(pr.Name, i, *d, lease{})
	// The delivery audit ties the notice emission to the stable request id
	// the decision persists: a replay under the same id never records twice,
	// and a deferred or lost delivery keeps its unconfirmed attempt visible.
	s.auditDelivery(pr, i, d, "notify", attemptOpen,
		"审批通知发出（请求 "+notice+"）：候选 "+d.Delivery.PR.Head+" 等待批准", notice)
	text := "候选 " + d.Delivery.PR.Head + " 已通过全部托管检查：#" + i.ID + " 等待批准合并。"
	if detail := strings.TrimSpace(it.Detail); detail != "" {
		text += "\n" + detail
	}
	c := p.Comment{Role: "server", RequestID: notice,
		Text: text,
		At:   s.now().UTC()}
	dones, receipts, _ := s.emitApprovalAck(it, c)
	if len(dones) == 0 {
		// No receipt-carrying channel is registered: the notice falls back
		// to the ordinary emit, so the channels that only subscribed the
		// ordinary route still see the approval line and keep today's
		// behaviour. No receipt exists on that path, so nothing stays owed —
		// leaving the identifier armed would replay the fallback line on
		// every later reconciliation pass.
		unmark()
		s.emit(it, c)
		d.ApprovalNotice = ""
		return d.save(ctx, pr, i.ID)
	}
	all := make(chan struct{})
	go func() {
		defer close(all)
		for _, done := range dones {
			if done != nil {
				<-done
			}
		}
	}()
	go func() {
		<-all
		// The settlement goroutine outlives the delivery pass: it carries
		// its own bounded context, so the lock wait, decision read and save
		// never hang forever on a contended issue lock or a wedged record.
		got := make([]p.NoticeReceipt, 0, len(receipts))
		for _, rc := range receipts {
			if rc == nil {
				// A channel that produced no receipt at all provides no
				// evidence of a confirmed send: it counts as unknown, so
				// a missing receipt can never clear the identifier.
				got = append(got, p.NoticeReceipt{Notice: notice, Status: p.ReceiptUnknown})
				continue
			}
			select {
			case r := <-rc:
				got = append(got, r)
			case <-time.After(10 * time.Second):
				// A receipt the channel never produced stays unconfirmed;
				// the identifier stays armed and the replay dedupes.
				got = append(got, p.NoticeReceipt{Notice: notice, Status: p.ReceiptUnknown})
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		s.settleApprovalNotice(ctx, pr.Name, i.ID, notice, key, unmark, got)
	}()
	return nil
}

// settleApprovalNotice settles the owed approval identifier under the
// issue-keyed lock once every registered channel's callback returned: it
// clears the persisted identifier only when every receipt reported
// ReceiptConfirmed, and keeps it armed with a bounded, single-line audit
// record otherwise. It reads the current decision and clears only the exact
// identifier it observed, so a late callback from an older round never
// clears a newer notice, and a concurrent state change is never
// overwritten.
func (s *Server) settleApprovalNotice(ctx context.Context, project, issue, notice, key string, unmark func(), receipts []p.NoticeReceipt) {
	defer unmark()
	unlock, err := s.lockIssue(ctx, project, issue)
	if err != nil {
		slog.Error("lock issue to settle approval notice", "project", project, "issue", issue, "err", Safe(err))
		return
	}
	defer unlock()
	pr := s.projects[project]
	d, err := readDecision(ctx, pr, issue)
	if err != nil {
		slog.Error("read decision to settle approval notice", "project", project, "issue", issue, "err", Safe(err))
		return
	}
	if d.ApprovalNotice != notice {
		return
	}
	// Fail-safe receipt matching: only a receipt that names exactly this
	// identifier and reports confirmed counts as settled evidence. A
	// missing receipt (the channel produced none), an empty identifier or
	// a receipt naming another identifier provides no evidence about this
	// notice — each keeps the identifier armed, never clears it.
	confirmed := len(receipts) > 0
	notSent := false
	for _, r := range receipts {
		if r.Notice != notice {
			confirmed = false
			continue
		}
		switch r.Status {
		case p.ReceiptConfirmed:
		case p.ReceiptNotSent:
			confirmed = false
			notSent = true
		default:
			confirmed = false
		}
	}
	if confirmed {
		s.auditDelivery(pr, p.Issue{ID: issue}, &d, "notify", attemptNoted,
			"审批通知回执确认（请求 "+notice+"）：候选受理以渠道审计为准，标识落位", notice)
		d.ApprovalNotice = ""
		if err := d.save(ctx, pr, issue); err != nil {
			slog.Error("clear approval notice", "project", project, "issue", issue, "err", Safe(err))
		}
		return
	}
	if notSent {
		s.auditDelivery(pr, p.Issue{ID: issue}, &d, "notify", attemptNoted,
			"审批通知未送达（请求 "+notice+"）：渠道明确未发出，保留标识待补发", notice)
		return
	}
	s.auditDelivery(pr, p.Issue{ID: issue}, &d, "notify", attemptNoted,
		"审批通知回执未确认（请求 "+notice+"）：保留标识待对账，补发不重复 @ 提醒", notice)
}
