package server

// The terminal approval receipt of #1106. The afterMerge transition and the
// crash-window recovery converge on this one helper: the receipt goes out
// exactly once under its stable identifier at a record that proved its
// merge, its issue closure and its read-back. The identifier and the
// durable TerminalReceipt marker persist until every registered channel
// callback has returned — never as soon as the in-memory queue accepted
// the callback — so a process that dies while a deferred connector's
// callback is still queued or in flight leaves them armed, and the
// restarted Server replays the very same identifier; the channels' dedup
// on it never doubles the card, and the delivered state never moves. A
// pending in-process emission is never enqueued twice: a pass that finds
// one already running for the issue returns and lets the running clear
// settle the record — no polling, no duplicate callbacks.

import (
	"context"
	"log/slog"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (s *Server) emitTerminalReceipt(ctx context.Context, pr p.Project, i p.Issue, d *decision, receipt string) error {
	if receipt == "" || d.Delivery == nil {
		return nil
	}
	key := pr.Name + "/" + i.ID
	s.finishMu.Lock()
	if s.receiptPending == nil {
		s.receiptPending = map[string]bool{}
	}
	if s.receiptPending[key] {
		s.finishMu.Unlock()
		return nil
	}
	s.receiptPending[key] = true
	s.notifyBackgroundChanged()
	s.finishMu.Unlock()
	unmark := func() {
		s.finishMu.Lock()
		delete(s.receiptPending, key)
		s.finishMu.Unlock()
		s.notifyBackgroundChanged()
	}
	// The close was confirmed on the path that armed the receipt; the item
	// the receipt travels with renders the settled terminal state, never a
	// stale pre-close issue copy.
	i.Closed = true
	it := s.item(pr.Name, i, *d)
	notifyD := *d
	s.auditDelivery(pr, i, &notifyD, "notify", attemptOpen, "闭环回执发出（请求 "+receipt+"）：交付完成，工单已关闭", receipt)
	dones, deferred := s.emitAck(it, p.Comment{Role: "server", ID: receipt, Text: it.Reply(), At: s.now().UTC()})
	if len(dones) == 0 {
		unmark()
		s.auditDelivery(pr, i, d, "notify", attemptNoted, "闭环回执无已注册接收方（请求 "+receipt+"）", receipt)
		d.Delivery.ApprovalMessage = ""
		d.Delivery.TerminalReceipt = false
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
	if !deferred {
		// A fast in-process subscriber (tests, local sinks) usually settles
		// inside the grace, so the persisted identifier clears before the
		// pass returns. A deferred connector never waits here: its network
		// callback runs outside the project lock and settles asynchronously.
		timer := time.NewTimer(50 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-all:
			defer unmark()
			if d.Delivery.ApprovalMessage != receipt {
				return nil
			}
			s.auditDelivery(pr, i, d, "notify", attemptNoted, "闭环回执回调结束（请求 "+receipt+"）：平台受理以渠道审计为准", receipt)
			d.Delivery.ApprovalMessage = ""
			d.Delivery.TerminalReceipt = false
			return d.save(ctx, pr, i.ID)
		case <-timer.C:
		}
	}
	go func() {
		<-all
		// The clear carries its own bounded context: the goroutine outlives
		// the delivery pass, so the pass's ctx no longer applies.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		s.clearTerminalReceipt(ctx, pr.Name, i.ID, receipt, key, unmark)
	}()
	return nil
}

// clearTerminalReceipt settles the owed identifier once the asynchronous
// channel callbacks have returned: the receipt is no longer only sitting in
// an in-memory queue, so a crash from here replays nothing. It runs under
// the issue-keyed lock and clears only the exact identifier it observed, so
// a late callback from an older round never clears a newer record, and a
// canceled or expired context leaves the identifier armed for the next
// replay, never a half-written record.
func (s *Server) clearTerminalReceipt(ctx context.Context, project, issue, receipt, key string, unmark func()) {
	defer unmark()
	unlock, err := s.lockIssue(ctx, project, issue)
	if err != nil {
		slog.Error("lock issue to clear terminal receipt", "project", project, "issue", issue, "err", Safe(err))
		return
	}
	defer unlock()
	pr := s.projects[project]
	d, err := readDecision(ctx, pr, issue)
	if err != nil {
		slog.Error("read decision to clear terminal receipt", "project", project, "issue", issue, "err", Safe(err))
		return
	}
	if d.Delivery == nil || d.Delivery.ApprovalMessage != receipt {
		return
	}
	notifyD := d
	s.auditDelivery(pr, p.Issue{ID: issue}, &notifyD, "notify", attemptNoted, "闭环回执回调结束（请求 "+receipt+"）：平台受理以渠道审计为准", receipt)
	d.Delivery.ApprovalMessage = ""
	d.Delivery.TerminalReceipt = false
	if err := d.save(ctx, pr, issue); err != nil {
		slog.Error("clear terminal receipt", "project", project, "issue", issue, "err", Safe(err))
	}
}
