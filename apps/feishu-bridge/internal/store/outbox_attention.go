package store

import (
	"context"
	"encoding/json"
	"fmt"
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

// UpdateAttentionDelivery commits a dispatch checkpoint or selects text
// before it can be attempted. The sender may select text after local card
// validation fails or after a live, definitive refusal of the card write.
func (s *Store) UpdateAttentionDelivery(ctx context.Context, key string, from, to AttentionDelivery) error {
	switch {
	case from == AttentionCardPending && (to == AttentionCardDispatching || to == AttentionTextPending):
	case from == AttentionCardDispatching && to == AttentionTextPending:
	case from == AttentionTextPending && to == AttentionTextDispatching:
	default:
		return fmt.Errorf("%w: invalid attention delivery transition", ErrConflict)
	}
	return s.changeAttentionDelivery(ctx, key, from, &to)
}

// ParkAttentionDelivery leaves the checkpoint and receipt untouched for
// reconciliation. A repeated park of the same checkpoint is harmless.
func (s *Store) ParkAttentionDelivery(ctx context.Context, key string, from AttentionDelivery) error {
	if !from.Dispatching() {
		return fmt.Errorf("%w: attention delivery was not dispatched", ErrConflict)
	}
	return s.changeAttentionDelivery(ctx, key, from, nil)
}

func (s *Store) changeAttentionDelivery(ctx context.Context, key string, from AttentionDelivery, to *AttentionDelivery) error {
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(item.Payload, &fields) != nil || item.Root ||
			len(fields["attention_card"]) == 0 || string(fields["attention_card"]) == "null" {
			return fmt.Errorf("%w: invalid attention delivery row", ErrConflict)
		}
		var current AttentionDelivery
		if raw, ok := fields["attention_delivery"]; ok {
			if json.Unmarshal(raw, &current) != nil {
				return fmt.Errorf("%w: invalid attention delivery checkpoint", ErrConflict)
			}
		}
		if current != from {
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
