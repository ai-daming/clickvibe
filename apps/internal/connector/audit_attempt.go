package connector

import (
	"context"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// auditAttemptMeta identifies one outbound provider write for restart
// reconciliation. The attempt fact + correlation are persisted before the
// provider request and closed with its outcome after it, so an interrupted
// process leaves an open attempt rather than silence.
type auditAttemptMeta struct {
	Kind          string
	ConvID        string
	Target        string
	RequestID     string
	MaterialID    string
	LookupContent string
	LookupSince   time.Time
}

type auditAttemptHandle struct {
	key  string
	meta auditAttemptMeta
}

func (e *Engine) now() time.Time {
	if e != nil && e.st != nil && e.st.now != nil {
		return e.st.now()
	}
	return time.Now()
}

func auditLocalCause(s string, secrets []string) string {
	s = redact(protocol.DiagnosticTail(s), secrets)
	if s == "" {
		s = "未知错误"
	}
	if r := []rune(s); len(r) > 240 {
		return "…" + string(r[len(r)-240:])
	}
	return s
}

func (e *Engine) logAuditLedgerFailure(err error, secrets []string) {
	if e == nil || e.logf == nil || err == nil {
		return
	}
	e.logf("intake: 审计本地账本未落盘: %s", auditLocalCause(err.Error(), secrets))
}

// preserveAuditEvent writes one fact into the connector's local durable
// ledger first, then hands it to the required Server AuditPreserver. A
// confirmed or Server-spooled fact closes the local entry; an unpreserved
// fact stays here as the durable copy for later replay.
func (e *Engine) preserveAuditEvent(ev protocol.Event, secrets []string, logf func(string, ...any), label string) protocol.AuditWriteResult {
	if e == nil {
		return protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved, EventID: ev.ID, Diagnostic: "审计入口未接入"}
	}
	if ev.ID == "" {
		ev.ID = auditHash("audit-event", ev.Project, ev.Issue, ev.Role, ev.Agent, ev.Kind, ev.To, ev.Text, ev.Candidate)
		if ev.Audit != nil {
			ev.ID = auditHash("audit-event", ev.ID, ev.Audit.Source, ev.Audit.Entry, ev.Audit.Actor,
				ev.Audit.RequestID, ev.Audit.MessageID, ev.Audit.Version, ev.Audit.Outcome, ev.Audit.Reason, ev.Audit.Effect)
		}
	}
	if e.auditLedger == nil {
		res := preserveAuditResult(context.Background(), e.auditPreserver(), ev)
		logAuditResult(res, ev, secrets, logf, label)
		return res
	}
	if _, err := e.auditLedger.addPending(ev, e.now()); err != nil {
		e.logAuditLedgerFailure(err, secrets)
	}
	return e.flushAuditLedger(ev.ID, secrets, logf, label, auditFlushPerCall, false)
}

func (e *Engine) flushAuditLedger(priority string, secrets []string, logf func(string, ...any), label string, limit int, startup bool) protocol.AuditWriteResult {
	out := protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved}
	if e == nil || e.auditLedger == nil {
		return out
	}
	preserver := e.auditPreserver()
	recs := e.auditLedger.pendingSnapshot(priority, limit)
	for _, rec := range recs {
		if rec.Permanent {
			if rec.Event.ID == priority && out.EventID == "" {
				out = protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved, EventID: rec.Event.ID, Diagnostic: rec.Cause}
			}
			continue
		}
		if !startup && rec.Attempts >= auditRetryLimit {
			if rec.Event.ID == priority && out.EventID == "" {
				out = protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved, EventID: rec.Event.ID, Diagnostic: rec.Cause}
			}
			continue
		}
		var res protocol.AuditWriteResult
		if preserver == nil {
			res = protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved, EventID: rec.Event.ID, Diagnostic: "审计入口未接入"}
		} else {
			res = preserveAuditResult(context.Background(), preserver, rec.Event)
		}
		if rec.Event.ID == priority {
			out = res
		}
		switch res.Outcome {
		case protocol.AuditArchived, protocol.AuditPreservedPending:
			logAuditResult(res, rec.Event, secrets, logf, label)
			e.auditLedger.removePending(rec.Event.ID)
		default:
			e.auditLedger.markPending(rec.Event.ID, res.Diagnostic, ledgerConflictPermanent(res))
			logAuditResult(res, rec.Event, secrets, logf, label)
		}
	}
	return out
}

func (e *Engine) flushAuditLedgerAll(secrets []string, logf func(string, ...any), label string) {
	if e == nil || e.auditLedger == nil {
		return
	}
	e.flushAuditLedger("", secrets, logf, label, 0, true)
}

func (e *Engine) logAuditLedgerStatus(secrets []string) {
	if e == nil || e.auditLedger == nil || e.logf == nil {
		return
	}
	st := e.auditLedger.status()
	if st.Pending == 0 && st.PendingChecks == 0 {
		return
	}
	parts := make([]string, 0, 3)
	if st.Pending > 0 {
		parts = append(parts, "本地待补审计 "+itoa(st.Pending)+" 条")
	}
	if st.Permanent > 0 {
		parts = append(parts, "永久未保全 "+itoa(st.Permanent)+" 条")
	}
	if st.PendingChecks > 0 {
		parts = append(parts, "重启待核对 "+itoa(st.PendingChecks)+" 项（"+st.FirstCheck+"）")
	}
	e.logf("intake: 审计保全缺口：%s", clipRunes(redact(strings.Join(parts, "；"), secrets), 300))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// recoverAuditOnStartup replays durable inbound facts (queued message
// receipts and atomically recorded admission facts) and any local pending
// audit events before the hub accepts new work.
func (e *Engine) recoverAuditOnStartup() {
	if e == nil || e.auditLedger == nil {
		return
	}
	var events []protocol.Event
	e.mu.Lock()
	for _, ev := range e.st.st.AuditInbox {
		if ev.ID != "" {
			events = append(events, ev)
		}
	}
	for _, job := range e.st.st.Queue {
		if job.EventID == "" {
			continue
		}
		events = append(events, auditFact{Project: job.Project, Entry: auditEntryWebhook, Outcome: auditEnqueued,
			Actor: feishuActor(job.User), RequestID: job.EventID, MessageID: job.MsgID,
			Effect: "chat=" + job.Chat + " root=" + job.Root}.event(e.now()))
	}
	e.mu.Unlock()
	persisted := map[string]bool{}
	for _, ev := range events {
		ok, err := e.auditLedger.addPending(ev, e.now())
		if err != nil {
			e.logAuditLedgerFailure(err, e.secrets)
		}
		if ok {
			persisted[ev.ID] = true
		}
	}
	e.flushAuditLedgerAll(e.secrets, e.logf, "渠道审计")
	e.mu.Lock()
	changed := false
	for id := range e.st.st.AuditInbox {
		if persisted[id] || e.auditLedger.path == "" {
			delete(e.st.st.AuditInbox, id)
			changed = true
		}
	}
	if changed {
		if err := e.st.save(); err != nil {
			e.logf("intake: 审计接收事实清理未落盘: %s", auditLocalCause(err.Error(), e.secrets))
		}
	}
	e.mu.Unlock()
	e.logAuditLedgerStatus(e.secrets)
}

func (e *Engine) clearAuditInbox(id string) {
	if e == nil || id == "" {
		return
	}
	e.mu.Lock()
	delete(e.st.st.AuditInbox, id)
	e.mu.Unlock()
}

func (e *Engine) clearAuditInboxLocked(id string) {
	if e == nil || id == "" {
		return
	}
	delete(e.st.st.AuditInbox, id)
}

func (h *feishuHub) beginAttempt(meta auditAttemptMeta, f auditFact) *auditAttemptHandle {
	if h == nil || h.eng == nil {
		return nil
	}
	now := h.now()
	af := f
	af.Outcome = auditAttemptOutcome
	af.Reason = ""
	attEvent := af.event(now)
	rec := auditAttempt{
		Kind: meta.Kind, ConvID: meta.ConvID, Target: meta.Target, RequestID: meta.RequestID,
		MaterialID: meta.MaterialID, LookupContent: meta.LookupContent, LookupSince: meta.LookupSince,
		Fact: f, StartedAt: now.UTC().Format(time.RFC3339Nano),
	}
	if h.eng.auditLedger == nil {
		h.eng.preserveAuditEvent(attEvent, h.eng.secrets, h.eng.logf, "渠道审计")
		return &auditAttemptHandle{key: attEvent.ID, meta: meta}
	}
	if err := h.eng.auditLedger.beginAttempt(rec, attEvent, now); err != nil {
		h.eng.logAuditLedgerFailure(err, h.eng.secrets)
	}
	h.eng.flushAuditLedger(attEvent.ID, h.eng.secrets, h.eng.logf, "渠道审计", auditFlushPerCall, false)
	return &auditAttemptHandle{key: attEvent.ID, meta: meta}
}

func (h *feishuHub) finishAttempt(ah *auditAttemptHandle, f auditFact) {
	if h == nil || h.eng == nil {
		return
	}
	if ah == nil {
		h.audit(f)
		return
	}
	now := h.now()
	ev := f.event(now)
	res := preserveAuditResult(context.Background(), h.eng.auditPreserver(), ev)
	logAuditResult(res, ev, h.eng.secrets, h.eng.logf, "渠道审计")
	confirmed := res.Outcome == protocol.AuditArchived || res.Outcome == protocol.AuditPreservedPending
	if h.eng.auditLedger != nil {
		if err := h.eng.auditLedger.closeAttemptWithOutcome(ah.key, ev, confirmed, res.Diagnostic, now); err != nil {
			h.eng.logAuditLedgerFailure(err, h.eng.secrets)
		}
	}
}
