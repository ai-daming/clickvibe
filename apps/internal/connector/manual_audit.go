package connector

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// newManualRequestID derives a stable request correlation ID for a Web
// manual action when the console did not supply one. It matches the
// comment request-ID alphabet so a reply action can use it unchanged.
func newManualRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "web-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return "web-" + hex.EncodeToString(b[:])
}

// manualEntry names the channel entry for a Web/Feishu manual action.
func manualEntry(src string, action string) string {
	switch src {
	case "feishu":
		return "feishu_card"
	case "web":
		if action == "adopt_body" || action == "reject_body" {
			return "web_body"
		}
		return "web_actions"
	default:
		return ""
	}
}

// manualAuditEvent builds the human audit event the Server would record for
// this action, used when the channel itself refuses an attempt before
// desk.Act (a stale candidate/proposal/status). The Server remains the only
// archive writer through the optional AuditRecorder interface; an absent
// recorder (test doubles, older desks) simply records nothing.
func manualAuditEvent(a protocol.Action, outcome, reason, effect string) protocol.Event {
	text := a.Text
	version := ""
	switch a.Action {
	case "approve":
		text = a.Head
	case "adopt_body", "reject_body":
		text = a.Digest
		version = a.Digest
	}
	return protocol.Event{
		Project:   a.Project,
		Issue:     a.Issue,
		Role:      "human",
		Agent:     "operator",
		Kind:      a.Action,
		Text:      text,
		Candidate: a.Head,
		Audit: &protocol.Audit{
			Source:    a.Source,
			Entry:     manualEntry(a.Source, a.Action),
			Actor:     a.Actor,
			RequestID: a.RequestID,
			MessageID: a.MessageID,
			Version:   version,
			Outcome:   outcome,
			Reason:    reason,
			Effect:    effect,
		},
	}
}

func recordManualAudit(ctx context.Context, desk protocol.Desk, e protocol.Event, secrets []string, logf func(string, ...any)) {
	r, ok := desk.(protocol.AuditRecorder)
	if !ok {
		return
	}
	if err := r.RecordAudit(ctx, e); err != nil && logf != nil {
		logf("intake: 人工操作审计未持久化: %s", errMessage(err, secrets))
	}
}
