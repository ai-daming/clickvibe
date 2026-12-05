package app

// Production app tests for issue #222 F5: an ambiguous journaled claimed
// preflight evidence final PATCH — a real local Feishu HTTP disconnect
// after the PATCH landed, or a dispatch checkpoint journaled by a prior
// process — parks the original notice (journaled target kept, remote
// receipt empty, never replayed remotely) and stages ONE distinct
// plain-text recovery row in the separate exact recovery namespace, in the
// same atomic transaction. Later polls deliver that recovery on the
// ordinary text path (its stable key is the Feishu idempotency UUID, one
// POST, no extra GET), and only its nonempty genuine POST remote id marks
// it sent and commits the matching handled internal receipt. The
// acknowledged control keeps the original successful-card behavior: one
// PATCH, one original receipt, no recovery row at all.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	preflightNoticeText  = "点点核对了当前分支的代码，发现已经有对应的功能。\n核对到的依据：\n- web/src/export.ts：导出入口已实装\n\n如果不需要再建 Issue，请回复确认关闭；如果还有没覆盖到的差异，请描述具体差异。"
	preflightTestIntake  = "in_244"
	preflightTestThrough = "om_user"
)

// queuePreflightNoticeRow enqueues the durable preflight evidence/question
// notice exactly as enqueuePreflightNotice persists it: finished Intake
// card on the expected same-batch anchor, nonempty trusted text, and the
// intake topic as the reply target.
func queuePreflightNoticeRow(t *testing.T, ctx context.Context, h *harness) string {
	t.Helper()
	noticeKey := store.PreflightNoticeKey(preflightTestIntake, preflightTestThrough)
	queueIntakeCardRow(t, ctx, h, noticeKey, preflightNoticeText,
		&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})
	return noticeKey
}

// preflightReceiptCount counts handled internal delivery receipts matching
// exactly the given receipt message id.
func preflightReceiptCount(t *testing.T, ctx context.Context, h *harness, receiptID string) int {
	t.Helper()
	rows, err := h.db.Messages(ctx, preflightTestIntake)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.Intent == store.PreflightReceiptIntent && r.MessageID == receiptID && r.Handled {
			n++
		}
	}
	return n
}

func TestReviewPreflightPatchAckLoss(t *testing.T) {
	for _, lost := range []bool{false, true} {
		name := "acknowledged"
		if lost {
			name = "connection_closed_after_dispatch"
		}
		t.Run(name, func(t *testing.T) {
			fx := &intakeCardFixture{dropFirstPatch: lost}
			h := newIntakeCardHarness(t, fx)
			ctx := t.Context()
			if _, err := h.db.CreateIntake(ctx, store.Intake{
				ID: preflightTestIntake, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
				RootMessageID: "om_root1", RequesterOpenID: testRequester,
				State: store.IntakeCollecting,
			}); err != nil {
				t.Fatal(err)
			}
			completeIntakeCardAnchor(t, ctx, h)
			noticeKey := queuePreflightNoticeRow(t, ctx, h)
			recoveryKey := store.PreflightRecoveryKey(preflightTestIntake, preflightTestThrough)
			// Later polls must settle the state and then stop touching
			// anything: no remote replay of the ambiguous PATCH, no duplicate
			// recovery text.
			for range 5 {
				h.pollOutbox(t, ctx)
			}
			status, remoteID, marker := intakeCardRowState(t, ctx, h, noticeKey)
			recovery, err := h.db.OutboxItem(ctx, recoveryKey)
			foundRecovery := err == nil
			originalReceipts := preflightReceiptCount(t, ctx, h,
				store.PreflightReceiptMessageID(noticeKey))
			recoveryReceipts := preflightReceiptCount(t, ctx, h,
				store.PreflightReceiptMessageID(recoveryKey))
			t.Logf("status=%s remote_id=%q marker=%q recovery=%d recovery_status=%s recovery_id=%q original_receipts=%d recovery_receipts=%d patch=%d text=%d GET=%d",
				status, remoteID, marker, oneIf(foundRecovery), recovery.Status, recovery.MessageID,
				originalReceipts, recoveryReceipts, fx.patches.Load(), fx.textReplies.Load(), fx.reads.Load())

			if fx.patches.Load() != 1 || fx.reads.Load() != 0 {
				t.Fatal("expected exactly one PATCH attempt and zero readbacks")
			}
			if !lost {
				if status != store.OutboxSent || remoteID != intakeCardMessage || originalReceipts != 1 ||
					foundRecovery || recoveryReceipts != 0 || fx.textReplies.Load() != 0 {
					t.Fatal("the acknowledged control must commit the original receipt without staging any recovery")
				}
				return
			}

			// The original stays parked on its journaled target with an empty
			// remote receipt and no original receipt.
			if status != store.OutboxParked || remoteID != "" || marker != intakeCardMessage ||
				originalReceipts != 0 {
				t.Fatalf("original must stay parked/journaled/receiptless: status=%s id=%q marker=%q receipts=%d",
					status, remoteID, marker, originalReceipts)
			}
			if !strings.Contains(fx.logs.String(), "intake card parked for human verification") {
				t.Fatal("expected the parked-notice diagnostic")
			}
			// Exactly ONE distinct plain-text recovery POST, keyed by the stable
			// recovery key's derived idempotency UUID (never the raw key).
			if fx.textReplies.Load() != 1 {
				t.Fatalf("recovery text sends = %d, want 1", fx.textReplies.Load())
			}
			fx.mu.Lock()
			uuids := append([]string(nil), fx.replyUUIDs...)
			targets := append([]string(nil), fx.replyTo...)
			fx.mu.Unlock()
			if len(uuids) != 1 || uuids[0] == "" || uuids[0] != idempotencyTestUUID(recoveryKey) || targets[0] != "om_root1" {
				t.Fatalf("recovery POST = uuid=%v target=%v, want one derived-from %q to om_root1", uuids, targets, recoveryKey)
			}
			// The recovery row is a plain text row (no card, no journal
			// marker) preserving the original evidence/question byte-exact.
			var rp store.OutboundPayload
			if err := json.Unmarshal(recovery.Payload, &rp); err != nil {
				t.Fatal(err)
			}
			if rp.IntakeCard != nil || rp.ExecutionCardPatchMessageID != "" ||
				rp.Text != preflightNoticeText || rp.ReplyTo != "om_root1" {
				t.Fatalf("recovery payload = %+v", rp)
			}
			// The transmitted reply must carry that same text on the intake
			// topic thread (reply_in_thread), not just the stored payload.
			fx.mu.Lock()
			threads := append([]bool(nil), fx.replyThread...)
			texts := append([]string(nil), fx.replyTexts...)
			fx.mu.Unlock()
			if len(texts) != 1 || texts[0] != preflightNoticeText {
				t.Fatalf("transmitted recovery text = %q, want the original notice text once", texts)
			}
			if len(threads) != 1 || !threads[0] {
				t.Fatalf("recovery must reply in the intake topic thread: %v", threads)
			}
			// Only the genuine POST remote id marks it sent and commits its
			// own matching receipt; the original notice keeps zero receipts.
			if recovery.Status != store.OutboxSent || recovery.MessageID != "om_fallback_reply" ||
				recoveryReceipts != 1 {
				t.Fatalf("recovery completion = %s %q receipts=%d", recovery.Status, recovery.MessageID, recoveryReceipts)
			}
			requireIntakeCardLog(t, fx, nil, []string{preflightNoticeText})
		})
	}
}

// oneIf is the test-side 0/1 helper.
func oneIf(v bool) int {
	if v {
		return 1
	}
	return 0
}

// TestReviewPreflightJournaledNoticeParksAndStagesRecovery covers the
// previously journaled checkpoint path: a prior process committed the
// dispatch claim and died before any HTTP call. The very first poll parks
// the row locally — zero Feishu I/O — and stages the recovery in the same
// transaction; a later poll delivers it; reopening the store keeps the
// settled state stable.
func TestReviewPreflightJournaledNoticeParksAndStagesRecovery(t *testing.T) {
	fx := &intakeCardFixture{failNextText: 1}
	h := newIntakeCardHarness(t, fx)
	ctx := t.Context()
	if _, err := h.db.CreateIntake(ctx, store.Intake{
		ID: preflightTestIntake, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: "om_root1", RequesterOpenID: testRequester,
		State: store.IntakeCollecting,
	}); err != nil {
		t.Fatal(err)
	}
	completeIntakeCardAnchor(t, ctx, h)
	noticeKey := queuePreflightNoticeRow(t, ctx, h)
	if claimed, err := h.db.BeginExecutionCardPatch(ctx, noticeKey, intakeCardMessage); err != nil || !claimed {
		t.Fatalf("prior-process claim: claimed=%v err=%v", claimed, err)
	}

	// First poll: local park + recovery staging only — no Feishu call.
	h.pollOutbox(t, ctx)
	if got := fx.auths.Load() + fx.patches.Load() + fx.reads.Load() + fx.textReplies.Load(); got != 0 {
		t.Fatalf("parked journal touched feishu: auth+PATCH+GET+text=%d, want 0", got)
	}
	notice := mustOutboxItem(t, ctx, h, noticeKey)
	if notice.Status != store.OutboxParked || notice.MessageID != "" {
		t.Fatalf("journaled notice = %+v, want parked with an empty receipt", notice)
	}
	if _, _, marker := intakeCardRowState(t, ctx, h, noticeKey); marker != intakeCardMessage {
		t.Fatalf("journaled marker = %q, want %q", marker, intakeCardMessage)
	}
	recoveryKey := store.PreflightRecoveryKey(preflightTestIntake, preflightTestThrough)
	if rec := mustOutboxItem(t, ctx, h, recoveryKey); rec.Status != store.OutboxPending {
		t.Fatalf("recovery after journal park = %+v, want pending", rec)
	}

	// The failed text attempt keeps the row pending without a receipt. The
	// ordinary text path uses the same UUID on its next eligible attempt.
	h.pollOutbox(t, ctx)
	if rec := mustOutboxItem(t, ctx, h, recoveryKey); rec.Status != store.OutboxPending || rec.MessageID != "" ||
		preflightReceiptCount(t, ctx, h, store.PreflightReceiptMessageID(recoveryKey)) != 0 {
		t.Fatalf("failed text delivery recorded proof: %+v", rec)
	}
	requireIntakeCardLog(t, fx, []string{"phase=preflight:card-patch",
		"phase=preflight:recovery-text", "feishu send text: non-json reply"}, []string{"busy"})
	for range 3 {
		h.pollOutbox(t, ctx)
	}
	rec := mustOutboxItem(t, ctx, h, recoveryKey)
	if rec.Status != store.OutboxSent || rec.MessageID != "om_fallback_reply" ||
		preflightReceiptCount(t, ctx, h, store.PreflightReceiptMessageID(recoveryKey)) != 1 {
		t.Fatalf("recovery = %+v receipts=%d", rec,
			preflightReceiptCount(t, ctx, h, store.PreflightReceiptMessageID(recoveryKey)))
	}
	if fx.textReplies.Load() != 2 || fx.patches.Load() != 0 || fx.reads.Load() != 0 {
		t.Fatalf("text attempts=%d PATCH=%d GET=%d", fx.textReplies.Load(), fx.patches.Load(), fx.reads.Load())
	}
	fx.mu.Lock()
	uuids := append([]string(nil), fx.replyUUIDs...)
	fx.mu.Unlock()
	wantUUID := idempotencyTestUUID(recoveryKey)
	if len(uuids) != 2 || uuids[0] != wantUUID || uuids[1] != wantUUID {
		t.Fatalf("recovery UUIDs = %v, want %s on both attempts", uuids, wantUUID)
	}
	notice = mustOutboxItem(t, ctx, h, noticeKey)
	if notice.Status != store.OutboxParked || notice.MessageID != "" {
		t.Fatalf("settled notice = %+v, want still parked/receiptless", notice)
	}
	if !strings.Contains(fx.logs.String(), "dispatch checkpoint journaled by a prior process") {
		t.Fatal("expected the journaled-checkpoint diagnostic")
	}

	// The settled state survives a reopen without any further delivery.
	reopenStoreForTest(t, h)
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 2 {
		t.Fatalf("reopened store re-delivered: text attempts=%d, want 2", fx.textReplies.Load())
	}
}

func mustOutboxItem(t *testing.T, ctx context.Context, h *harness, key string) store.Outbox {
	t.Helper()
	item, err := h.db.OutboxItem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

// idempotencyTestUUID mirrors the transport's stable non-revealable UUID
// derivation (SHA-256 hex truncated to 50 chars) for assertions.
func idempotencyTestUUID(key string) string {
	sum := sha256.Sum256([]byte(key))
	uuid := hex.EncodeToString(sum[:])
	if len(uuid) > 50 {
		uuid = uuid[:50]
	}
	return uuid
}

// An oversized proof persisted by an older binary fails closed at the App
// boundary: the journaled claimed row still parks locally (no recovery is
// staged for oversized originals), BeginOutbox quarantines unclaimed rows
// into parked_outbox (including an already-staged oversized recovery row),
// and nothing ever reaches Feishu.
func TestReviewPreflightOversizedLegacyProofFailsClosed(t *testing.T) {
	oversized := strings.Repeat("预检", 2000) // 4000 runes > budget
	noticeKey := store.PreflightNoticeKey(preflightTestIntake, preflightTestThrough)
	recoveryKey := store.PreflightRecoveryKey(preflightTestIntake, preflightTestThrough)

	t.Run("journaled_parks_without_recovery", func(t *testing.T) {
		fx := &intakeCardFixture{}
		h := newIntakeCardHarness(t, fx)
		ctx := t.Context()
		if _, err := h.db.CreateIntake(ctx, store.Intake{
			ID: preflightTestIntake, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
			RootMessageID: "om_root1", RequesterOpenID: testRequester,
			State: store.IntakeCollecting,
		}); err != nil {
			t.Fatal(err)
		}
		completeIntakeCardAnchor(t, ctx, h)
		queueIntakeCardRow(t, ctx, h, noticeKey, oversized,
			&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})
		if claimed, err := h.db.BeginExecutionCardPatch(ctx, noticeKey, intakeCardMessage); err != nil || !claimed {
			t.Fatalf("prior-process claim: claimed=%v err=%v", claimed, err)
		}

		h.pollOutbox(t, ctx)
		status, remoteID, marker := intakeCardRowState(t, ctx, h, noticeKey)
		if status != store.OutboxParked || remoteID != "" || marker != intakeCardMessage {
			t.Fatalf("oversized claimed row = %s %q marker=%q, want parked on its journal", status, remoteID, marker)
		}
		if _, err := h.db.OutboxItem(ctx, recoveryKey); err == nil {
			t.Fatal("recovery staged for an oversized original")
		}
		if got := fx.auths.Load() + fx.patches.Load() + fx.reads.Load() + fx.textReplies.Load(); got != 0 {
			t.Fatalf("oversized proof touched feishu: auth+PATCH+GET+text=%d, want 0", got)
		}
		requireIntakeCardLog(t, fx, []string{"parked for human verification"}, nil)
	})

	t.Run("pending_quarantined_into_parked_outbox", func(t *testing.T) {
		fx := &intakeCardFixture{}
		h := newIntakeCardHarness(t, fx)
		ctx := t.Context()
		if _, err := h.db.CreateIntake(ctx, store.Intake{
			ID: preflightTestIntake, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
			RootMessageID: "om_root1", RequesterOpenID: testRequester,
			State: store.IntakeCollecting,
		}); err != nil {
			t.Fatal(err)
		}
		completeIntakeCardAnchor(t, ctx, h)
		queueIntakeCardRow(t, ctx, h, noticeKey, oversized,
			&store.IntakeCard{Anchor: intakeCardAnchor, Finished: true})

		for range 3 {
			h.pollOutbox(t, ctx)
		}
		status, remoteID, _ := intakeCardRowState(t, ctx, h, noticeKey)
		if status != store.OutboxParked || remoteID != "" {
			t.Fatalf("oversized pending row = %s %q, want parked before any attempt", status, remoteID)
		}
		parked, err := h.db.ListParkedOutbox(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range parked {
			if item.Key == noticeKey {
				found = true
			}
		}
		if !found {
			t.Fatal("oversized row missing from parked_outbox")
		}
		if got := fx.auths.Load() + fx.patches.Load() + fx.reads.Load() + fx.textReplies.Load(); got != 0 {
			t.Fatalf("oversized proof touched feishu: auth+PATCH+GET+text=%d, want 0", got)
		}
		requireIntakeCardLog(t, fx, []string{"oversized preflight proof parked before attempt"}, nil)
	})

	t.Run("already_staged_oversized_recovery", func(t *testing.T) {
		fx := &intakeCardFixture{}
		h := newIntakeCardHarness(t, fx)
		ctx := t.Context()
		if _, err := h.db.CreateIntake(ctx, store.Intake{
			ID: preflightTestIntake, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
			RootMessageID: "om_root1", RequesterOpenID: testRequester,
			State: store.IntakeCollecting,
		}); err != nil {
			t.Fatal(err)
		}
		// An oversized recovery-shaped row persisted by an older binary.
		queueIntakeCardRow(t, ctx, h, recoveryKey, oversized, nil)

		for range 3 {
			h.pollOutbox(t, ctx)
		}
		item, err := h.db.OutboxItem(ctx, recoveryKey)
		if err != nil || item.Status != store.OutboxParked || item.MessageID != "" {
			t.Fatalf("oversized recovery row = %+v (err=%v), want parked without receipt", item, err)
		}
		if got := fx.auths.Load() + fx.patches.Load() + fx.reads.Load() + fx.textReplies.Load(); got != 0 {
			t.Fatalf("oversized recovery touched feishu: auth+PATCH+GET+text=%d, want 0", got)
		}
		requireIntakeCardLog(t, fx, []string{"oversized preflight proof parked before attempt"}, nil)
	})
}
