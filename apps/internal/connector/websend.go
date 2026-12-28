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
	// Round is the request id the desk write carries (the key for web
	// development sends, the note- digest for controlled relays). Stored so
	// a recovery entry that no longer holds the original event identity can
	// still reconcile under the same id. Issue is the relay's target issue.
	Round string `json:"round,omitempty"`
	Issue string `json:"issue,omitempty"`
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

// Only a successful read with no matching marker permits a new write.
func (e *Engine) verifySend(ctx context.Context, project, issue, round, text string) (*protocol.Item, error) {
	item, cs, err := e.desk.Discussion(ctx, project, issue)
	if err != nil {
		return nil, failStatus(503, "talk", "发送结果未知且暂时无法核对，请稍后用同一 request_id 重试：%s", redact(err.Error(), e.secrets))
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
func (e *Engine) armPendingSend(key, fp, convID string, atts []Attachment, round, issue string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if rec, ok := e.st.st.Sends[key]; ok {
		if rec.Fingerprint != fp {
			return failStatus(409, "talk", "同一 request_id 已绑定不同内容，已拒绝")
		}
		return nil
	}
	rec := sendRecord{Fingerprint: fp, Status: sendPending, ConvID: convID, Attachments: slices.Clone(atts), Round: round, Issue: issue}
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
