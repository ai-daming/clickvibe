package store

import (
	"bytes"
	"errors"
	"testing"
)

func TestAttentionDeliveryCheckpoints(t *testing.T) {
	db := openTestStore(t)
	ctx := t.Context()
	const key = "attention:42"
	seedOutboxRow(t, db, key, []byte(`{"text":"fallback","attention_card":{"phase":"needs_input","core":"question"},"extra":12345678901234567890}`))
	seedOutboxRow(t, db, "legacy", []byte(`{"text":"historical"}`))
	if err := db.UpdateAttentionDelivery(ctx, "legacy", AttentionCardPending, AttentionCardDispatching); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy text should not be claimable: %v", err)
	}
	for _, step := range []struct{ from, to AttentionDelivery }{
		{AttentionCardPending, AttentionCardDispatching},
		{AttentionCardDispatching, AttentionTextPending},
		{AttentionTextPending, AttentionTextDispatching},
	} {
		if err := db.UpdateAttentionDelivery(ctx, key, step.from, step.to); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateAttentionDelivery(ctx, key, step.from, step.to); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale claim succeeded: %v", err)
		}
	}
	if err := db.ParkAttentionDelivery(ctx, key, AttentionCardDispatching); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale park succeeded: %v", err)
	}
	for range 2 {
		if err := db.ParkAttentionDelivery(ctx, key, AttentionTextDispatching); err != nil {
			t.Fatal(err)
		}
	}
	item, err := db.OutboxItem(ctx, key)
	if err != nil || item.Status != OutboxParked || item.MessageID != "" ||
		!bytes.Contains(item.Payload, []byte(`"attention_delivery":"text_dispatching"`)) ||
		!bytes.Contains(item.Payload, []byte(`"extra":12345678901234567890`)) {
		t.Fatalf("parked row did not preserve evidence or unknown fields: %+v, %v", item, err)
	}
}
