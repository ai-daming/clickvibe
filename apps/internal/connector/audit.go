package connector

// Connector channel audit (#638): every observed Feishu entry, ignore,
// rejection, routing decision, reply segment, attachment transfer, card
// version and reaction records the known facts — entry, identified actor,
// correlated request/message/platform receipt, outcome and bounded redacted
// cause — through the Server's optional protocol.AuditRecorder. Records land
// in the #636 event archive; an event whose project/issue was not
// established keeps only what was observed, never a guessed route. The audit
// is evidence only and never triggers or repeats an external operation.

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
	auditEntryWebhook       = "feishu_webhook"
	auditEntryCardCallback  = "feishu_card_callback"
	auditEntryCardAction    = "card_action"
	auditEntryRoute         = "feishu_route"
	auditEntryReply         = "reply_segment"
	auditEntryMediaIn       = "media_download"
	auditEntryMediaOut      = "media_send"
	auditEntryMediaNotice   = "media_send_notice"
	auditEntryCardSend      = "card_send"
	auditEntryStartCard     = "start_card"
	auditEntryCardResponse  = "card_response"
	auditEntryCardPatch     = "card_patch"
	auditEntryCardNotice    = "card_notice"
	auditEntryProgressSend  = "progress_card_send"
	auditEntryProgressEdit  = "progress_card_patch"
	auditEntryIntakeSend    = "intake_card_send"
	auditEntryIntakeEdit    = "intake_card_patch"
	auditEntryIntakeFold    = "intake_card_fold"
	auditEntryIntakeRecall  = "intake_card_recall"
	auditEntryIntakeClose   = "intake_card_close_notice"
	auditEntryTopicReply    = "topic_reply"
	auditEntryPlainAsk      = "topic_plain_ask"
	auditEntryAutoRoot      = "auto_root_send"
	auditEntryRootReconcile = "auto_root_reconcile"
	auditEntryReaction      = "topic_reaction"
)

// Channel audit outcome vocabulary.
const (
	auditAccepted    = "accepted"
	auditRejected    = "rejected"
	auditIgnored     = "ignored"
	auditDedup       = "dedup"
	auditEnqueued    = "enqueued"
	auditRouted      = "routed"
	auditDiscussion  = "discussion"
	auditSent        = "sent"
	auditConfirmed   = "confirmed"
	auditUnconfirmed = "unconfirmed"
	auditFailed      = "failed"
	auditReconciled  = "reconciled"
	auditReturned    = "returned"
	auditSkipped     = "skipped"
	auditReceived    = "received"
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

// audit emits one channel fact and reports a persistence failure as one
// bounded redacted line; recording is best-effort and never blocks or
// repeats the verified channel action.
func (h *feishuHub) audit(f auditFact) {
	if h == nil || h.eng == nil || h.eng.desk == nil {
		return
	}
	rec, ok := h.eng.desk.(protocol.AuditRecorder)
	if !ok {
		return
	}
	now := time.Now()
	if h.eng.st != nil && h.eng.st.now != nil {
		now = h.eng.st.now()
	}
	ev := f.event(now)
	if err := rec.RecordAudit(context.Background(), ev); err != nil && h.logf != nil {
		h.logf("intake: 渠道审计归档未确认: %s", errMessage(err, h.secrets))
	}
}

func feishuActor(openID string) string {
	if openID == "" {
		return ""
	}
	return "feishu:" + openID
}
