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

// TestRootAttentionJournalAndEligibility pins the unbound-issue root
// journals introduced with root attention delivery: a root attention row
// (the first notification that creates the topic itself) carries the same
// dispatch checkpoint, throttle and parked-status contract as a reply row,
// and PendingOutbox gates it on the cooldown before LIMIT exactly like
// reply rows — a cooled-down root row is filtered out, a recovered
// mid-dispatch root checkpoint stays pickable for local reconciliation,
// and parked root rows never re-enter the batch.
func TestRootAttentionJournalAndEligibility(t *testing.T) {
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
			const (
				issue = "octo/demo#239"
				key   = "notify:" + issue + ":needs_input:31"
			)
			raw := `{"attention_card":{"phase":"needs_input","core":"question"},"extra":12345678901234567890}`
			if tc.pending == AttentionTextPending {
				raw = `{"attention_card":{"phase":"needs_input","core":"question"},"attention_delivery":"text_pending","extra":12345678901234567890}`
			}
			// Seed the placeholder binding and the root attention row in one
			// transaction, exactly like the producer's first notification.
			if _, err := db.ReserveExternalBinding(ctx, Binding{IssueKey: issue, Bot: "main-bot", ChatID: "oc_group"},
				Outbox{Key: key, Payload: []byte(raw)}); err != nil {
				t.Fatal(err)
			}
			item, err := db.OutboxItem(ctx, key)
			if err != nil || !item.Root || item.Status != OutboxPending {
				t.Fatalf("seed root row: %+v err=%v", item, err)
			}
			if binding, err := db.BindingByIssue(ctx, issue); err != nil || binding.RootMessageID != "" {
				t.Fatalf("placeholder binding: %+v err=%v", binding, err)
			}
			// BeginOutbox stamps the attempt and admits the root row.
			if eligible, err := db.BeginOutbox(ctx, key); err != nil || !eligible {
				t.Fatalf("begin: eligible=%v err=%v", eligible, err)
			}
			claim := func(notBeforeMS int64) error {
				return db.UpdateAttentionDelivery(ctx, key, tc.pending, tc.dispatching, notBeforeMS)
			}
			if err := claim(0); err != nil {
				t.Fatalf("root dispatch claim: %v", err)
			}
			if err := claim(0); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale root claim succeeded: %v", err)
			}
			const delay = 3 * time.Second
			if err := db.DeferAttentionDelivery(ctx, key, tc.dispatching, 0, delay); err != nil {
				t.Fatalf("root throttle defer: %v", err)
			}
			retryAt := now.Truncate(time.Millisecond).Add(delay + time.Millisecond)
			stamp := retryAt.UnixMilli()
			read := func(mode AttentionDelivery, wantMS int64) {
				t.Helper()
				item, err := db.OutboxItem(ctx, key)
				var payload OutboundPayload
				if err != nil || json.Unmarshal(item.Payload, &payload) != nil || item.Status != OutboxPending ||
					payload.AttentionDelivery != mode || payload.AttentionNotBeforeMS != wantMS ||
					!bytes.Contains(item.Payload, []byte(`"extra":12345678901234567890`)) {
					t.Fatalf("unexpected persisted root journal: %+v, %+v, %v", item, payload, err)
				}
			}
			read(tc.pending, stamp)
			pick := func(want string) {
				t.Helper()
				items, err := db.PendingOutbox(ctx, 1)
				if err != nil || len(items) != 1 || items[0].Key != want {
					t.Fatalf("pending=%+v, want %s, err=%v", items, want, err)
				}
			}
			if queued, err := db.EnqueueOutbox(ctx, Outbox{Key: "ordinary", Payload: []byte(`{"text":"ready"}`)}); err != nil || !queued {
				t.Fatalf("enqueue ordinary: queued=%v err=%v", queued, err)
			}
			now = retryAt.Add(-time.Millisecond)
			pick("ordinary") // The cooled-down root row is filtered before LIMIT.
			if err := claim(stamp); !errors.Is(err, ErrConflict) {
				t.Fatalf("early root dispatch: %v", err)
			}
			now = retryAt
			pick(key)
			if err := claim(0); !errors.Is(err, ErrConflict) {
				t.Fatalf("old root snapshot claimed new attempt: %v", err)
			}
			if err := claim(stamp); err != nil {
				t.Fatalf("re-claim at cooldown: %v", err)
			}
			if err := db.DeferAttentionDelivery(ctx, key, tc.dispatching, 0, delay); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale root refusal released the checkpoint: %v", err)
			}
			if err := db.ParkAttentionDelivery(ctx, key, tc.dispatching, 0); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale root checkpoint parked: %v", err)
			}
			read(tc.dispatching, stamp)
			if err := db.ParkAttentionDelivery(ctx, key, tc.dispatching, stamp); err != nil {
				t.Fatalf("park root checkpoint: %v", err)
			}
			if err := db.ParkAttentionDelivery(ctx, key, tc.dispatching, stamp); err != nil {
				t.Fatalf("repeated park must be idempotent: %v", err)
			}
			if err := db.CompleteOutbox(ctx, "ordinary", "om_ordinary"); err != nil {
				t.Fatal(err)
			}
			if items, err := db.PendingOutbox(ctx, 10); err != nil || len(items) != 0 {
				t.Fatalf("parked root row re-entered the batch: %+v err=%v", items, err)
			}
			// A root row recovered mid-dispatch stays pickable so the next
			// process parks it locally before any Feishu call.
			recovered := `{"attention_card":{"phase":"ready_to_merge","core":"r"},"attention_delivery":"` + string(AttentionCardDispatching) + `"}`
			if queued, err := db.EnqueueOutbox(ctx, Outbox{Key: key + ":32", Root: true, IssueKey: issue, Payload: []byte(recovered)}); err != nil || !queued {
				t.Fatalf("enqueue recovered: queued=%v err=%v", queued, err)
			}
			pick(key + ":32")
		})
	}
}
