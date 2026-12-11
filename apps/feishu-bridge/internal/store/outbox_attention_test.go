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

// TestAttentionNoticeReceiptLookup pins the sole identity source of the
// superseded-notice reply fence (issue #440): the confirmed outbox receipt.
// Only a sent attention row resolves; scope, status, payload and key-shape
// filters keep every other row class invisible, and legacy attention cards
// sent before this feature resolve identically because their receipts were
// always recorded the same way.
func TestAttentionNoticeReceiptLookup(t *testing.T) {
	db := openTestStore(t)
	ctx := t.Context()
	noticePayload, err := json.Marshal(OutboundPayload{
		Text: "旧待办", AttentionCard: &AttentionCard{Phase: "needs_input", Core: "旧问题"},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyCardPayload, err := json.Marshal(OutboundPayload{
		Text: "历史卡片回退", AttentionCard: &AttentionCard{Phase: "reconcile_required", Core: "旧对账"},
	})
	if err != nil {
		t.Fatal(err)
	}
	plainNotifyPayload, err := json.Marshal(OutboundPayload{Text: "开始处理"})
	if err != nil {
		t.Fatal(err)
	}
	seed := func(item Outbox) {
		t.Helper()
		if queued, err := db.EnqueueOutbox(ctx, item); err != nil || !queued {
			t.Fatalf("enqueue %s: queued=%v err=%v", item.Key, queued, err)
		}
	}
	seed(Outbox{Key: "notify:octo/demo#9:needs_input:41", Bot: "bot1", ChatID: "oc1",
		IssueKey: "octo/demo#9", Payload: noticePayload})
	seed(Outbox{Key: "notify:octo/demo#9:reconcile_required:7", Bot: "bot1", ChatID: "oc1",
		IssueKey: "octo/demo#9", Payload: legacyCardPayload}) // legacy card, still pending
	seed(Outbox{Key: "notify:octo/demo#9:start", Bot: "bot1", ChatID: "oc1",
		IssueKey: "octo/demo#9", Payload: plainNotifyPayload})
	seed(Outbox{Key: "notify:octo/demo#9:needs_input:42", Bot: "bot2", ChatID: "oc1",
		IssueKey: "octo/demo#9", Payload: noticePayload}) // other chat's notice
	if err := db.CompleteOutbox(ctx, "notify:octo/demo#9:needs_input:41", "om_notice_current", "ot_9"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, "notify:octo/demo#9:start", "om_start_ping"); err != nil {
		t.Fatal(err)
	}

	receipt, err := db.AttentionNoticeReceiptByMessage(ctx, "bot1", "oc1", "om_notice_current")
	if err != nil {
		t.Fatalf("confirmed receipt must resolve: %v", err)
	}
	if receipt.Key != "notify:octo/demo#9:needs_input:41" || receipt.IssueKey != "octo/demo#9" ||
		receipt.MessageID != "om_notice_current" || receipt.Bot != "bot1" || receipt.ChatID != "oc1" {
		t.Fatalf("receipt lost its identity: %+v", receipt)
	}

	for _, tc := range []struct {
		name              string
		bot, chat, parent string
	}{
		{"unknown parent", "bot1", "oc1", "om_progress_card"},
		{"other chat's notice", "bot1", "oc1", "om_notice_current_missing"},
		{"wrong bot scope", "bot2", "oc1", "om_notice_current"},
		{"wrong chat scope", "bot1", "oc2", "om_notice_current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.AttentionNoticeReceiptByMessage(ctx, tc.bot, tc.chat, tc.parent); !errors.Is(err, ErrNotFound) {
				t.Fatalf("lookup must be not-found, got %v", err)
			}
		})
	}
	t.Run("empty parent is a caller error, not a fence hit", func(t *testing.T) {
		if _, err := db.AttentionNoticeReceiptByMessage(ctx, "bot1", "oc1", ""); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("empty parent must be rejected, got %v", err)
		}
	})
	t.Run("dispatching checkpoint and plain notify never resolve", func(t *testing.T) {
		// The legacy card is still pending (checkpoint row): never a fence.
		// The start ping completed with a receipt but carries no attention
		// journal: the payload filter must exclude it. Complete a second
		// sent non-attention row under a resolvable message id.
		if err := db.CompleteOutbox(ctx, "notify:octo/demo#9:reconcile_required:7", "om_legacy_card"); err != nil {
			t.Fatal(err)
		}
		receipt, err := db.AttentionNoticeReceiptByMessage(ctx, "bot1", "oc1", "om_legacy_card")
		if err != nil {
			t.Fatalf("legacy attention card receipt must resolve: %v", err)
		}
		if receipt.Key != "notify:octo/demo#9:reconcile_required:7" {
			t.Fatalf("legacy receipt identity wrong: %+v", receipt)
		}
		if _, err := db.AttentionNoticeReceiptByMessage(ctx, "bot1", "oc1", "om_start_ping"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("plain notify receipt must never fence: %v", err)
		}
	})
}

// TestCancelStaleAttentionNoticeGuards pins the local cancellation of a
// proven-stale notice: atomic pending→sent under the semantic key with a
// blank receipt, exact expected checkpoint guards, and refusal for every
// row that entered dispatch or already carries a receipt.
func TestCancelStaleAttentionNoticeGuards(t *testing.T) {
	db := openTestStore(t)
	ctx := t.Context()
	textFirst, err := json.Marshal(OutboundPayload{
		Text: "待办文本", AttentionCard: &AttentionCard{Phase: "needs_input", Core: "问题"},
		AttentionDelivery: AttentionTextPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	cardFirst, err := json.Marshal(OutboundPayload{
		Text: "待办回退", AttentionCard: &AttentionCard{Phase: "needs_input", Core: "问题"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dispatching, err := json.Marshal(OutboundPayload{
		Text: "待办文本", AttentionCard: &AttentionCard{Phase: "needs_input", Core: "问题"},
		AttentionDelivery: AttentionTextDispatching,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []Outbox{
		{Key: "notify:octo/demo#1:needs_input:5", Bot: "b", ChatID: "c", IssueKey: "octo/demo#1", Payload: textFirst},
		{Key: "notify:octo/demo#1:needs_input:6", Bot: "b", ChatID: "c", IssueKey: "octo/demo#1", Payload: cardFirst},
		{Key: "notify:octo/demo#1:needs_input:7", Bot: "b", ChatID: "c", IssueKey: "octo/demo#1", Payload: dispatching},
	} {
		if queued, err := db.EnqueueOutbox(ctx, row); err != nil || !queued {
			t.Fatalf("enqueue %s: queued=%v err=%v", row.Key, queued, err)
		}
	}

	if err := db.CancelStaleAttentionNotice(ctx, "notify:octo/demo#1:needs_input:5", AttentionTextPending, 0); err != nil {
		t.Fatalf("text-first cancellation: %v", err)
	}
	item, err := db.OutboxItem(ctx, "notify:octo/demo#1:needs_input:5")
	if err != nil || item.Status != OutboxSent || item.MessageID != "" {
		t.Fatalf("cancellation must leave the semantic key with a blank receipt: %+v, %v", item, err)
	}
	// The cancelled key keeps deduping a replayed re-enqueue of the same
	// notification.
	if queued, err := db.EnqueueOutbox(ctx, Outbox{Key: "notify:octo/demo#1:needs_input:5", Bot: "b", ChatID: "c",
		IssueKey: "octo/demo#1", Payload: textFirst}); err != nil || queued {
		t.Fatalf("cancelled key must still dedup: queued=%v err=%v", queued, err)
	}
	if _, err := db.AttentionNoticeReceiptByMessage(ctx, "b", "c", ""); err == nil {
		t.Fatal("blank parent must not resolve")
	}

	// Legacy card-pending rows cancel under their own checkpoint.
	if err := db.CancelStaleAttentionNotice(ctx, "notify:octo/demo#1:needs_input:6", AttentionCardPending, 0); err != nil {
		t.Fatalf("card-pending cancellation: %v", err)
	}

	for _, tc := range []struct {
		name      string
		key       string
		expected  AttentionDelivery
		wantErrIs error
	}{
		{"checkpoint mismatch", "notify:octo/demo#1:needs_input:5", AttentionTextDispatching, ErrConflict},
		{"dispatching checkpoint", "notify:octo/demo#1:needs_input:7", AttentionTextDispatching, ErrConflict},
		{"unknown row", "notify:octo/demo#1:needs_input:99", AttentionTextPending, ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.CancelStaleAttentionNotice(ctx, tc.key, tc.expected, 0)
			if !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("cancellation must be refused with %v: %v", tc.wantErrIs, err)
			}
		})
	}

	// A row with a recorded receipt can never be cancelled as unsent.
	if _, err := db.BeginOutbox(ctx, "notify:octo/demo#1:needs_input:7"); err != nil {
		t.Fatal(err)
	}
	if err := db.ParkAttentionDelivery(ctx, "notify:octo/demo#1:needs_input:7", AttentionTextDispatching, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.CancelStaleAttentionNotice(ctx, "notify:octo/demo#1:needs_input:7", AttentionTextDispatching, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-pending row must refuse cancellation: %v", err)
	}
}
