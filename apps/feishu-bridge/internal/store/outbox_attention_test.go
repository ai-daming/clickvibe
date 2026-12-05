package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestAttentionDeliveryCheckpoints(t *testing.T) {
	db := openTestStore(t)
	ctx := t.Context()
	const key = "attention:42"
	seedOutboxRow(t, db, key, []byte(`{"text":"fallback","attention_card":{"phase":"needs_input","core":"question"},"extra":12345678901234567890}`))
	seedOutboxRow(t, db, "legacy", []byte(`{"text":"historical"}`))
	if err := db.UpdateAttentionDelivery(ctx, "legacy", AttentionCardPending, AttentionCardDispatching, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy text should not be claimable: %v", err)
	}
	for _, step := range []struct{ from, to AttentionDelivery }{
		{AttentionCardPending, AttentionCardDispatching},
		{AttentionCardDispatching, AttentionTextPending},
		{AttentionTextPending, AttentionTextDispatching},
	} {
		if err := db.UpdateAttentionDelivery(ctx, key, step.from, step.to, 0); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateAttentionDelivery(ctx, key, step.from, step.to, 0); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale claim succeeded: %v", err)
		}
	}
	if err := db.ParkAttentionDelivery(ctx, key, AttentionCardDispatching, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale park succeeded: %v", err)
	}
	for range 2 {
		if err := db.ParkAttentionDelivery(ctx, key, AttentionTextDispatching, 0); err != nil {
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

func TestAttentionThrottleEligibilityAndCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		pending, dispatching AttentionDelivery
	}{
		{"card", AttentionCardPending, AttentionCardDispatching},
		{"text", AttentionTextPending, AttentionTextDispatching},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestStore(t)
			ctx := t.Context()
			now := time.UnixMilli(1700000000000).Add(time.Nanosecond)
			db.now = func() time.Time { return now }
			const key = "attention"
			for _, row := range []Outbox{
				{Key: key, Payload: []byte(`{"attention_card":{},"attention_delivery":"` + string(tc.pending) + `","extra":12345678901234567890}`)},
				{Key: "ordinary", Payload: []byte(`{"text":"ready","attention_not_before_ms":9999999999999}`)},
			} {
				if queued, err := db.EnqueueOutbox(ctx, row); err != nil || !queued {
					t.Fatalf("enqueue %s: queued=%v err=%v", row.Key, queued, err)
				}
			}
			if eligible, err := db.BeginOutbox(ctx, key); err != nil || !eligible {
				t.Fatalf("begin: eligible=%v err=%v", eligible, err)
			}
			firstAttempt := now.Truncate(time.Millisecond)
			claim := func(notBeforeMS int64) error {
				return db.UpdateAttentionDelivery(ctx, key, tc.pending, tc.dispatching, notBeforeMS)
			}
			if err := claim(0); err != nil {
				t.Fatal(err)
			}
			if err := db.DeferAttentionDelivery(ctx, key, tc.dispatching, 0, 0); !errors.Is(err, ErrConflict) {
				t.Fatalf("zero cooldown: %v", err)
			}
			const delay = 3 * time.Second
			if err := db.DeferAttentionDelivery(ctx, key, tc.dispatching, 0, delay); err != nil {
				t.Fatal(err)
			}
			read := func(mode AttentionDelivery, wantMS int64) {
				t.Helper()
				item, err := db.OutboxItem(ctx, key)
				var payload OutboundPayload
				if err != nil || json.Unmarshal(item.Payload, &payload) != nil || item.Status != OutboxPending ||
					payload.AttentionDelivery != mode || payload.AttentionNotBeforeMS != wantMS ||
					item.FirstAttemptAt != firstAttempt.UTC() || item.MessageID != "" ||
					!bytes.Contains(item.Payload, []byte(`"extra":12345678901234567890`)) {
					t.Fatalf("unexpected persisted attempt: %+v, %+v, %v", item, payload, err)
				}
			}
			pick := func(want string) {
				t.Helper()
				items, err := db.PendingOutbox(ctx, 1)
				if err != nil || len(items) != 1 || items[0].Key != want {
					t.Fatalf("pending=%+v, want %s, err=%v", items, want, err)
				}
			}
			retryAt := now.Truncate(time.Millisecond).Add(delay + time.Millisecond)
			stamp := retryAt.UnixMilli()
			read(tc.pending, stamp)
			now = retryAt.Add(-time.Millisecond)
			pick("ordinary") // The delayed older row must be filtered before LIMIT.
			if err := claim(stamp); !errors.Is(err, ErrConflict) {
				t.Fatalf("early dispatch: %v", err)
			}
			now = retryAt
			pick(key)
			if err := claim(0); !errors.Is(err, ErrConflict) {
				t.Fatalf("old pending snapshot claimed new attempt: %v", err)
			}
			if err := claim(stamp); err != nil {
				t.Fatal(err)
			}
			if err := db.DeferAttentionDelivery(ctx, key, tc.dispatching, 0, delay); !errors.Is(err, ErrConflict) {
				t.Fatalf("old refusal released the newer checkpoint: %v", err)
			}
			if err := db.ParkAttentionDelivery(ctx, key, tc.dispatching, 0); !errors.Is(err, ErrConflict) {
				t.Fatalf("old checkpoint parked the newer attempt: %v", err)
			}
			read(tc.dispatching, stamp)

			deadline := firstAttempt.Add(outboxRetryDeadline)
			if err := db.DeferAttentionDelivery(ctx, key, tc.dispatching, stamp, 2*time.Hour); err != nil {
				t.Fatal(err)
			}
			read(tc.pending, deadline.UnixMilli())
			now = deadline.Add(-time.Millisecond)
			pick("ordinary")
			now = deadline
			pick(key) // A cooldown beyond the deadline still permits local parking.
			if err := claim(deadline.UnixMilli()); !errors.Is(err, ErrConflict) {
				t.Fatalf("expired claim: %v", err)
			}
			if eligible, err := db.BeginOutbox(ctx, key); err != nil || eligible {
				t.Fatalf("expired attempt: eligible=%v err=%v", eligible, err)
			}
			item, err := db.OutboxItem(ctx, key)
			if err != nil || item.Status != OutboxParked || item.MessageID != "" {
				t.Fatalf("expired attempt did not park: %+v, %v", item, err)
			}
		})
	}
}
