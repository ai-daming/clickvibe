package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

type AttentionCard struct {
	Phase        string `json:"phase"`
	Core         string `json:"core"`
	Appendix     string `json:"appendix,omitempty"`
	Instructions string `json:"instructions,omitempty"`
	Link         string `json:"link,omitempty"`
}

// AttentionDelivery is journaled in the payload so the card and its text
// fallback each have a durable dispatch boundary.
type AttentionDelivery string

const (
	AttentionCardPending     AttentionDelivery = ""
	AttentionCardDispatching AttentionDelivery = "card_dispatching"
	AttentionTextPending     AttentionDelivery = "text_pending"
	AttentionTextDispatching AttentionDelivery = "text_dispatching"
)

func (d AttentionDelivery) Dispatching() bool {
	return d == AttentionCardDispatching || d == AttentionTextDispatching
}

// Select expired rows for parking even when Feishu's cooldown is longer
// than the attempt window. A dispatch checkpoint is always eligible for
// local reconciliation. Root attention rows (a first notification that
// creates the topic itself) carry the same journal and respect the same
// cooldown, checkpoint and parked-status gating as replies. CASE keeps
// malformed legacy payloads out of JSON functions, and leaves other outbox
// kinds on their existing read path.
const pendingOutboxAttentionReady = `CASE WHEN json_valid(CAST(o.payload AS TEXT)) THEN
	(json_extract(CAST(o.payload AS TEXT), '$.attention_card') IS NULL
	 OR COALESCE(json_extract(CAST(o.payload AS TEXT), '$.attention_delivery'), '') NOT IN ('', 'text_pending')
	 OR COALESCE(json_extract(CAST(o.payload AS TEXT), '$.attention_not_before_ms'), 0) <= ?
	 OR (o.first_attempt_at != 0 AND o.first_attempt_at <= ?))
	ELSE 1 END`

// UpdateAttentionDelivery commits a dispatch checkpoint or selects text
// before it can be attempted. The sender may select text after local card
// validation fails or after a live, definitive refusal of the card write.
func (s *Store) UpdateAttentionDelivery(ctx context.Context, key string, from, to AttentionDelivery, notBeforeMS int64) error {
	switch {
	case from == AttentionCardPending && (to == AttentionCardDispatching || to == AttentionTextPending):
	case from == AttentionCardDispatching && to == AttentionTextPending:
	case from == AttentionTextPending && to == AttentionTextDispatching:
	default:
		return fmt.Errorf("%w: invalid attention delivery transition", ErrConflict)
	}
	return s.changeAttentionDelivery(ctx, key, from, &to, notBeforeMS, 0)
}

// DeferAttentionDelivery records a confirmed pre-dispatch throttle. Mode
// and cooldown roll back together if the receipt cannot be persisted.
func (s *Store) DeferAttentionDelivery(ctx context.Context, key string, from AttentionDelivery, notBeforeMS int64, delay time.Duration) error {
	if !from.Dispatching() || delay <= 0 {
		return fmt.Errorf("%w: invalid attention throttle transition", ErrConflict)
	}
	to := AttentionCardPending
	if from == AttentionTextDispatching {
		to = AttentionTextPending
	}
	return s.changeAttentionDelivery(ctx, key, from, &to, notBeforeMS, delay)
}

// ParkAttentionDelivery leaves the checkpoint and receipt untouched for
// reconciliation. A repeated park of the same checkpoint is harmless.
func (s *Store) ParkAttentionDelivery(ctx context.Context, key string, from AttentionDelivery, notBeforeMS int64) error {
	if !from.Dispatching() {
		return fmt.Errorf("%w: attention delivery was not dispatched", ErrConflict)
	}
	return s.changeAttentionDelivery(ctx, key, from, nil, notBeforeMS, 0)
}

func (s *Store) changeAttentionDelivery(ctx context.Context, key string, from AttentionDelivery, to *AttentionDelivery, notBeforeMS int64, delay time.Duration) error {
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(item.Payload, &fields) != nil ||
			len(fields["attention_card"]) == 0 || string(fields["attention_card"]) == "null" {
			return fmt.Errorf("%w: invalid attention delivery row", ErrConflict)
		}
		var current AttentionDelivery
		if raw, ok := fields["attention_delivery"]; ok {
			if json.Unmarshal(raw, &current) != nil {
				return fmt.Errorf("%w: invalid attention delivery checkpoint", ErrConflict)
			}
		}
		var currentNotBeforeMS int64
		if raw, ok := fields["attention_not_before_ms"]; ok {
			if json.Unmarshal(raw, &currentNotBeforeMS) != nil || currentNotBeforeMS < 0 {
				return fmt.Errorf("%w: invalid attention delivery cooldown", ErrConflict)
			}
		}
		// Each throttle advances the cooldown. Comparing it alongside the
		// mode also prevents a stale receipt or snapshot from acting on a
		// later attempt that has since re-entered the same mode.
		if current != from || currentNotBeforeMS != notBeforeMS {
			return fmt.Errorf("%w: attention delivery checkpoint changed", ErrConflict)
		}
		if to == nil && item.Status == OutboxParked {
			return nil
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: attention delivery is no longer pending", ErrConflict)
		}
		if to == nil {
			_, err = tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=?", OutboxParked, key, OutboxPending)
			return err
		}
		now := s.now()
		if !from.Dispatching() && (now.Before(fromMS(notBeforeMS)) ||
			(!item.FirstAttemptAt.IsZero() && now.Sub(item.FirstAttemptAt) >= outboxRetryDeadline)) {
			return fmt.Errorf("%w: attention delivery is outside its attempt window", ErrConflict)
		}
		if delay > 0 {
			if item.FirstAttemptAt.IsZero() {
				return fmt.Errorf("%w: attention throttle without an attempt", ErrConflict)
			}
			// Never reopen the send window after its deadline. Round the
			// cooldown up so storing milliseconds cannot shorten the wait.
			retryAt := now.Add(delay)
			if floor := retryAt.Truncate(time.Millisecond); retryAt.After(floor) {
				retryAt = floor.Add(time.Millisecond)
			}
			if deadline := item.FirstAttemptAt.Add(outboxRetryDeadline); deadline.Before(retryAt) {
				retryAt = deadline
			}
			if ms(retryAt) <= notBeforeMS {
				// The previous attempt was already at the deadline, or the
				// clock moved back. Leave the checkpoint intact.
				return fmt.Errorf("%w: attention delivery cooldown did not advance", ErrConflict)
			}
			fields["attention_not_before_ms"], err = json.Marshal(ms(retryAt))
			if err != nil {
				return err
			}
		}
		fields["attention_delivery"], err = json.Marshal(*to)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND status=?", payload, key, OutboxPending)
		return err
	})
}
