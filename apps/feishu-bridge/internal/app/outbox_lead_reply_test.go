package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestLeadReplyOutboxRetryKeepsOriginalThreadAndUUID(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "retry"
		if expired {
			name = "expired"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fx := &intakeCardFixture{failNextText: 1}
			h := newIntakeCardHarness(t, fx)
			const issue, root, key = testRepo + "#7", "om_root1", "lead-reply:fixture:task:42"
			if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
				IssueKey: issue, Bot: testBotName, ChatID: testChatID, TaskID: testTaskID, DaemonNodeID: testNodeID,
			}, store.Outbox{Key: "fixture-root"}); err != nil {
				t.Fatal(err)
			}
			if err := h.db.CompleteOutbox(ctx, "fixture-root", root); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(store.OutboundPayload{Text: "Public Lead reply", LeadReply: &store.LeadReplyTarget{
				IssueKey: issue, NodeID: testNodeID, TaskID: testTaskID,
			}})
			if err != nil {
				t.Fatal(err)
			}
			item := store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID, RootMessageID: root, Payload: payload}
			if inserted, err := h.db.EnqueueOutbox(ctx, item); err != nil || !inserted {
				t.Fatalf("first enqueue = %v, %v", inserted, err)
			}
			h.pollOutbox(t, ctx)
			first := mustOutboxItem(t, ctx, h, key)
			if first.Status != store.OutboxPending || first.FirstAttemptAt.IsZero() {
				t.Fatalf("failed receipt did not leave an attempted row: %+v", first)
			}
			if inserted, err := h.db.EnqueueOutbox(ctx, item); err != nil || inserted {
				t.Fatalf("replayed enqueue = %v, %v", inserted, err)
			}
			if expired {
				if err := h.db.Change(ctx, func(tx *store.Tx) error {
					_, err := tx.Exec("UPDATE outbox SET first_attempt_at=? WHERE key=?", time.Now().Add(-56*time.Minute).UnixMilli(), key)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)

			final := mustOutboxItem(t, ctx, h, key)
			wantAttempts := 2
			if expired {
				wantAttempts = 1
			} else if final.Status != store.OutboxSent || final.MessageID == "" {
				t.Fatalf("bounded retry did not record a confirmed receipt: %+v", final)
			}
			fx.mu.Lock()
			defer fx.mu.Unlock()
			if len(fx.replyUUIDs) != wantAttempts {
				t.Fatalf("attempts = %d, want %d", len(fx.replyUUIDs), wantAttempts)
			}
			for i, uuid := range fx.replyUUIDs {
				if uuid != idempotencyTestUUID(key) || fx.replyTo[i] != root ||
					!fx.replyThread[i] || fx.replyTexts[i] != "Public Lead reply" {
					t.Fatalf("attempt %d changed the message, destination or UUID", i)
				}
			}
		})
	}
}
