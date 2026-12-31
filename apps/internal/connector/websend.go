package connector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Keep the original references until both the external comment and the
// local attachment carrier are durable. A committed record needs only
// the scope, fingerprint and conversation binding to recognize a retry.
const (
	sendPending   = "pending"
	sendCommitted = "committed"
)

type sendRecord struct {
	Fingerprint string       `json:"fingerprint"`
	Status      string       `json:"status"`
	ConvID      string       `json:"conv_id"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

// The scoped key is also the host comment marker. Only strings and
// primitive fields enter these JSON encodings.
func sendKey(user, project, issue, reqID string) string {
	b, _ := json.Marshal([4]string{user, project, issue, reqID})
	sum := sha256.Sum256(b)
	return "web-" + hex.EncodeToString(sum[:16])
}

// Compute before registration assigns server-side material IDs and refs.
// Attachment.Data is excluded from JSON, so include its digest separately.
func sendFingerprint(text string, atts []Attachment) string {
	type part struct {
		Attachment
		Digest string
	}
	var parts []part
	for _, a := range atts {
		entry := part{Attachment: a}
		if a.Data != nil {
			sum := sha256.Sum256(a.Data)
			entry.Digest = hex.EncodeToString(sum[:])
		}
		parts = append(parts, entry)
	}
	b, _ := json.Marshal(struct {
		Text  string
		Parts []part
	}{text, parts})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sendOutcomeError is a classified desk-comment send refusal (#1144): the
// engine knows whether the comment provably did not land (verifiedMissing,
// the desk read succeeded and shows no such comment) or the outcome is
// genuinely unknown (the desk could not be read). The message stays the
// Web wording; the Feishu entrypoint re-renders its own state-specific
// guidance from the classification, and the Web boundary keeps the exact
// existing status and text.
type sendOutcomeError struct {
	*phaseErr
	// cause is the bounded, redacted desk failure for the longer channel
	// wording.
	cause string
	// verifiedMissing marks a desk read that proves nothing was written.
	verifiedMissing bool
}

// Unwrap exposes the PhaseError so the JSON boundary keeps the exact
// existing status and phase through errors.As.
func (e *sendOutcomeError) Unwrap() error { return e.phaseErr }

// Only a successful read with no matching marker permits a new write.
func (e *Engine) verifySend(ctx context.Context, project, issue, round, text string) (*protocol.Item, error) {
	item, cs, err := e.desk.Discussion(ctx, project, issue)
	if err != nil {
		cause := redact(err.Error(), e.secrets)
		return nil, &sendOutcomeError{phaseErr: failStatus(503, "talk", "发送结果未知且暂时无法核对，请稍后用同一 request_id 重试：%s", cause).(*phaseErr), cause: cause}
	}
	for _, c := range cs {
		if c.RequestID != round {
			continue
		}
		if c.Role != "user" || c.Text != text {
			return nil, failStatus(409, "talk", "同一 request_id 已用于不同内容，已拒绝")
		}
		return &item, nil
	}
	return nil, nil
}

// armPendingSend persists the write-ahead record before the desk write. A
// record whose fingerprint differs is a hard conflict; a failed save rolls
// the in-memory record back so memory and disk never disagree. The
// attachment list is cloned as it is — registered uploads and external
// references alike — so a later reconciliation can reuse every half.
func (e *Engine) armPendingSend(key, fp, convID string, atts []Attachment) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if rec, ok := e.st.st.Sends[key]; ok {
		if rec.Fingerprint != fp {
			return failStatus(409, "talk", "同一 request_id 已绑定不同内容，已拒绝")
		}
		return nil
	}
	rec := sendRecord{Fingerprint: fp, Status: sendPending, ConvID: convID, Attachments: slices.Clone(atts)}
	e.st.st.Sends[key] = rec
	if err := e.st.save(); err != nil {
		delete(e.st.st.Sends, key)
		return causef("保存待核对发送", e.secrets, err)
	}
	return nil
}

// A failed local save can leave messages in memory. Reuse each receipt
// by role so the server status cannot mask the attachment carrier.
func hasMessageRound(c *conversation, role, round string) bool {
	return slices.ContainsFunc(c.Messages, func(m message) bool {
		return m.Role == role && m.RequestID == round
	})
}
