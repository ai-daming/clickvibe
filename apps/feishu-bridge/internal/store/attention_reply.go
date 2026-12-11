package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// AttentionNoticeReceipt is the durable identity of one delivered
// human-attention message, read straight from the outbox receipt the Bridge
// itself wrote when Feishu acknowledged the send: a sent row whose payload
// carries the attention journal and whose notify key encodes the attention
// identity. It is the sole source for the inbound fence that keeps a
// superseded notice's reply from answering a newer attention (issue #440):
// receipt and reply binding share one durable record, so they survive crash
// gaps and restarts together, and already-sent legacy attention cards are
// covered because every completed attention row has always recorded its
// receipt this way.
type AttentionNoticeReceipt struct {
	Key      string // the notify outbox key; the Bridge decodes the attention identity from it
	Bot      string
	ChatID   string
	IssueKey string
	// RootMessageID and ThreadID are the topic aliases recorded at enqueue
	// time; a root attention row completes before its topic binding exists,
	// so its RootMessageID stays empty and the receipt's MessageID is the
	// topic root itself.
	RootMessageID string
	ThreadID      string
	MessageID     string
	// CreatedAt is the enqueue instant of the notice row (local clock,
	// diagnostic only — ordering facts never rest on it).
	CreatedAt time.Time
}

// attentionNoticePayload probes one outbox payload for the attention
// journal: absent, null or wrongly shaped attention_card members never
// fence a reply, so ordinary notify, hint, progress and digest rows are
// filtered before any identity is decoded.
func attentionNoticePayload(payload []byte) bool {
	var probe struct {
		AttentionCard *json.RawMessage `json:"attention_card"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return false
	}
	return probe.AttentionCard != nil && string(*probe.AttentionCard) != "null"
}

// AttentionNoticeReceiptByMessage resolves one confirmed Feishu parent
// message to its attention notice receipt, scoped to the effective bot and
// chat. Only rows the Bridge itself completed (status sent) whose payload
// carries the attention journal count: a dispatch checkpoint, a parked row,
// an ordinary notify row or a hint never fences a reply. Rows are scanned
// newest-first, so an exact index hit answers without a table scan; each
// delivered message id is written once, so the first hit is the receipt.
func (s *Store) AttentionNoticeReceiptByMessage(ctx context.Context, bot, chatID, messageID string) (AttentionNoticeReceipt, error) {
	if bot == "" || chatID == "" || messageID == "" {
		return AttentionNoticeReceipt{}, errors.New("attention receipt lookup requires bot, chat id and message id")
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT key, chat_id, issue_key, root_message_id, thread_id, message_id, created_at, payload"+
			" FROM outbox WHERE bot=? AND chat_id=? AND message_id=? AND status=? AND message_id != ''"+
			" ORDER BY id DESC", bot, chatID, messageID, OutboxSent)
	if err != nil {
		return AttentionNoticeReceipt{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r       AttentionNoticeReceipt
			created int64
			payload []byte
		)
		if err := rows.Scan(&r.Key, &r.ChatID, &r.IssueKey, &r.RootMessageID, &r.ThreadID,
			&r.MessageID, &created, &payload); err != nil {
			return AttentionNoticeReceipt{}, err
		}
		if !attentionNoticePayload(payload) {
			continue
		}
		r.Bot = bot
		r.CreatedAt = fromMS(created)
		return r, nil
	}
	if err := rows.Err(); err != nil {
		return AttentionNoticeReceipt{}, err
	}
	return AttentionNoticeReceipt{}, ErrNotFound
}

// CancelStaleAttentionNotice atomically cancels one pending, never-sent
// attention notify row that a live detail read proved stale (issue #440).
// The row stays under its semantic key with a blank receipt — a local
// cancellation of a notice that never entered dispatch, never an uncertain
// remote effect — so the key keeps deduping any replayed re-enqueue of the
// same notification and the suppressed payload stays inspectable. The
// expected pending delivery checkpoint (mode and cooldown, compared exactly
// like the dispatch checkpoint) and the blank receipt are exact guards: a
// journaled dispatch checkpoint or a recorded receipt refuses the
// cancellation, so uncertain sends keep their checkpoint and
// reconciliation untouched.
func (s *Store) CancelStaleAttentionNotice(ctx context.Context, key string, expected AttentionDelivery, notBeforeMS int64) error {
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if !attentionNoticePayload(item.Payload) {
			return fmt.Errorf("%w: row carries no attention journal", ErrConflict)
		}
		var checkpoint struct {
			AttentionDelivery    AttentionDelivery `json:"attention_delivery"`
			AttentionNotBeforeMS int64             `json:"attention_not_before_ms"`
		}
		if err := json.Unmarshal(item.Payload, &checkpoint); err != nil {
			return fmt.Errorf("%w: undecodable attention payload", ErrConflict)
		}
		if checkpoint.AttentionDelivery.Dispatching() ||
			checkpoint.AttentionDelivery != expected || checkpoint.AttentionNotBeforeMS != notBeforeMS {
			return fmt.Errorf("%w: attention delivery checkpoint changed", ErrConflict)
		}
		if item.Status != OutboxPending || item.MessageID != "" {
			return fmt.Errorf("%w: attention notice already entered dispatch", ErrConflict)
		}
		res, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=? AND message_id=?",
			OutboxSent, key, OutboxPending, "")
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return fmt.Errorf("%w: attention notice changed concurrently", ErrConflict)
		}
		return nil
	})
}
