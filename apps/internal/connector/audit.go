package connector

// Connector channel audit (#638, #706): every observed Feishu entry, ignore,
// rejection, routing decision, reply segment, attachment transfer, card
// version and reaction records the known facts — entry, identified actor,
// correlated request/message/platform receipt, outcome and bounded redacted
// cause — through the connector's durable local ledger and the Server's
// protocol.AuditPreserver (PreserveAudit): audit is a required dependency,
// not an optional hookup. Outbound provider writes persist their attempt and
// correlation before the request and reconcile only from authoritative facts
// after restart, never repeating the write. Records land in the #636 event
// archive; an event whose project/issue was not established keeps only what
// was observed, never a guessed route. The audit is evidence only and never
// triggers or repeats an external operation.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Channel audit Entry values: the concrete step that produced each fact.
const (
	auditEntryWebhook         = "feishu_webhook"
	auditEntryCardCallback    = "feishu_card_callback"
	auditEntryCardAction      = "card_action"
	auditEntryRoute           = "feishu_route"
	auditEntryReply           = "reply_segment"
	auditEntryMediaIn         = "media_download"
	auditEntryMediaOut        = "media_send"
	auditEntryMediaNotice     = "media_send_notice"
	auditEntryCardSend        = "card_send"
	auditEntryStartCard       = "start_card"
	auditEntryCardResponse    = "card_response"
	auditEntryCardPatch       = "card_patch"
	auditEntryCardNotice      = "card_notice"
	auditEntryProgressSend    = "progress_card_send"
	auditEntryProgressEdit    = "progress_card_patch"
	auditEntryScopeGroupSend  = "scope_group_card_send"
	auditEntryScopeGroupPatch = "scope_group_card_patch"
	auditEntryDeliverySend    = "delivery_summary_send"
	auditEntryDeliveryPatch   = "delivery_summary_patch"
	auditEntryIntakeSend      = "intake_card_send"
	auditEntryIntakeEdit      = "intake_card_patch"
	auditEntryIntakeFold      = "intake_card_fold"
	auditEntryIntakeRecall    = "intake_card_recall"
	auditEntryIntakeClose     = "intake_card_close_notice"
	auditEntryTopicReply      = "topic_reply"
	auditEntryPlainAsk        = "topic_plain_ask"
	auditEntryAutoRoot        = "auto_root_send"
	auditEntryRootReconcile   = "auto_root_reconcile"
	auditEntryReaction        = "topic_reaction"
)

// Channel audit outcome vocabulary.
const (
	auditAccepted       = "accepted"
	auditRejected       = "rejected"
	auditIgnored        = "ignored"
	auditDedup          = "dedup"
	auditEnqueued       = "enqueued"
	auditRouted         = "routed"
	auditDiscussion     = "discussion"
	auditSent           = "sent"
	auditConfirmed      = "confirmed"
	auditUnconfirmed    = "unconfirmed"
	auditFailed         = "failed"
	auditReconciled     = "reconciled"
	auditReturned       = "returned"
	auditSkipped        = "skipped"
	auditReceived       = "received"
	auditAttemptOutcome = "attempt"
)

// auditFact is one connector-observed fact before it becomes an archived
// protocol.Event. Text stays empty unless a short safe fact summary is
// needed; message bodies and credentials never enter the audit.
type auditFact struct {
	Project   string
	Issue     string
	Entry     string
	Actor     string
	RequestID string
	MessageID string
	Version   string
	Outcome   string
	Reason    string
	Effect    string
	Candidate string
	Text      string
}

func auditHash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// event builds the archived event with a deterministic ID derived from the
// authored facts (never the clock), so a replayed callback or restart
// re-deriving the same fact is idempotent on the Server.
func (f auditFact) event(now time.Time) protocol.Event {
	e := protocol.Event{
		Project:   f.Project,
		Issue:     f.Issue,
		Time:      now.UTC().Format(time.RFC3339Nano),
		Agent:     "feishu",
		Role:      "connector",
		Kind:      "channel",
		To:        f.Entry,
		Text:      f.Text,
		Candidate: f.Candidate,
		Audit: &protocol.Audit{
			Source:    "feishu",
			Entry:     f.Entry,
			Actor:     f.Actor,
			RequestID: f.RequestID,
			MessageID: f.MessageID,
			Version:   f.Version,
			Outcome:   f.Outcome,
			Reason:    f.Reason,
			Effect:    f.Effect,
		},
	}
	e.ID = auditHash(f.Project, f.Issue, f.Entry, f.Actor, f.RequestID, f.MessageID, f.Version, f.Outcome, f.Reason, f.Effect, f.Candidate, f.Text)
	return e
}

// cardVersion is the short content digest that correlates one exact card
// version across sends, patches and retries without storing the rendered
// content in the audit.
func cardVersion(card any) string {
	raw, err := json.Marshal(card)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func (h *feishuHub) now() time.Time {
	if h != nil && h.eng != nil && h.eng.st != nil && h.eng.st.now != nil {
		return h.eng.st.now()
	}
	return time.Now()
}

// audit emits one channel fact through the Engine's durable local ledger
// and the required Server AuditPreserver. The fact is stored locally first
// (so a process interruption before the Server call cannot lose it), the
// write context is detached from any request lifetime, and every
// non-archived outcome is surfaced as one bounded redacted diagnostic.
// Recording never blocks or repeats the verified channel action.
func (h *feishuHub) audit(f auditFact) protocol.AuditWriteResult {
	if h == nil || h.eng == nil {
		return protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved}
	}
	return h.auditEvent(f.event(h.now()))
}

func (h *feishuHub) auditEvent(ev protocol.Event) protocol.AuditWriteResult {
	if h == nil || h.eng == nil {
		return protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved}
	}
	return h.eng.preserveAuditEvent(ev, h.eng.secrets, h.eng.logf, "渠道审计")
}

// preserveAudit persists one audit fact through the required
// protocol.AuditPreserver. It reports archived, preserved_pending (the fact
// is durably held for replay once the archive is writable again) or
// unpreserved, and every non-archived outcome is surfaced as one bounded,
// redacted diagnostic line so a gap is observable instead of silent. The
// context is detached before the write: a canceled request, a lost response
// or a shutdown can never silently drop the fact, and only the audit record
// itself is ever written — never an external action.
func preserveAudit(ctx context.Context, preserver protocol.AuditPreserver, e protocol.Event, secrets []string, logf func(string, ...any), label string) {
	note := func(format string, args ...any) {
		if logf != nil {
			logf("intake: "+label+" "+format, args...)
		}
	}
	if preserver == nil {
		note("审计入口未接入，事实未留证 (event %s)", clipRunes(redact(e.ID, secrets), 16))
		return
	}
	res := preserveAuditResult(ctx, preserver, e)
	logAuditResult(res, e, secrets, logf, label)
}

// preserveAuditResult detaches the write from request cancellation and
// returns the Server's durable outcome.
func preserveAuditResult(ctx context.Context, preserver protocol.AuditPreserver, e protocol.Event) protocol.AuditWriteResult {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithoutCancel(ctx)
	if preserver == nil {
		return protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved, EventID: e.ID, Diagnostic: "审计入口未接入"}
	}
	res := preserver.PreserveAudit(ctx, e)
	if res.EventID == "" {
		res.EventID = e.ID
	}
	return res
}

// logAuditResult emits one bounded, redacted diagnostic for any outcome
// other than archived.
func logAuditResult(res protocol.AuditWriteResult, e protocol.Event, secrets []string, logf func(string, ...any), label string) {
	if logf == nil {
		return
	}
	note := func(format string, args ...any) {
		logf("intake: "+label+" "+format, args...)
	}
	id := redact(res.EventID, secrets)
	if id == "" {
		id = redact(e.ID, secrets)
	}
	diag := redact(res.Diagnostic, secrets)
	if diag == "" {
		diag = "未提供诊断"
	}
	switch res.Outcome {
	case protocol.AuditArchived:
		return
	case protocol.AuditPreservedPending:
		note("归档未确认，事实已保全待补 (event %s): %s", clipRunes(id, 16), diag)
	default:
		note("审计未落盘且未保全 (event %s): %s", clipRunes(id, 16), diag)
	}
}

func feishuActor(openID string) string {
	if openID == "" {
		return ""
	}
	return "feishu:" + openID
}
