package app

// Issue #417 app-loop tests: the monotonic execution-card timeline. A newer
// visible topic message below the card stops open progress rows from
// PATCHing the covered card (they complete without the optional write and
// wait for eligible progress), while covered final and accepted-reply rows
// are replaced atomically with idempotent bottom-card creates so the status
// and the reply stay visible without depending on another event; closures
// with the card still at bottom keep patching in place. The failure paths
// keep their contracts: a definitively refused reply-card create resolves
// durably into an idempotent plain-text fallback (distinct delivery
// identity, replay-proof, no PATCH of the frozen old anchor), an uncertain
// create stays pending under the stable-UUID retry, and an uncertain PATCH
// parks without replay. Timeline ordering prefers comparable Feishu server
// creation facts — the inbound's normalized CreateTime and the create
// receipt's create_time — while rows without them keep the conservative
// dispatch baseline.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const timelineCardAnchor = "execution-card:" + testRepo + "#17"

// queueTimelineAnchor enqueues and delivers one open running execution card
// anchor so its message receipt (om_phase) becomes the timeline position of
// the card the tests cover.
func queueTimelineAnchor(t *testing.T, ctx context.Context, h *harness) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: timelineCardAnchor, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: timelineCardAnchor, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	if item, err := h.db.OutboxItem(ctx, timelineCardAnchor); err != nil || item.MessageID != execCardMessage {
		t.Fatalf("anchor receipt = %s, %v", item.MessageID, err)
	}
}

func timelineMessage(t *testing.T, ctx context.Context, h *harness, messageID string) {
	t.Helper()
	if err := h.db.RecordTopicMessage(ctx, store.TopicMessage{
		Bot: testBotName, ChatID: testChatID, RootID: "om_root1", ThreadID: "om_thread",
		MessageID: messageID, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// TestExecutionCardPatchStopsBelowVisibleMessage: a pending open progress
// row whose card gained a visible topic message after enqueue completes
// without the optional PATCH and waits for eligible progress.
func TestExecutionCardPatchStopsBelowVisibleMessage(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	progressKey := timelineCardAnchor + "/update/41"
	queueExecCardRow(t, ctx, h, progressKey, "", true)

	// The visible message lands after enqueue, before dispatch.
	timelineMessage(t, ctx, h, "om_user_reply")

	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, progressKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("covered progress row = %s %q %q, want completed without a PATCH", status, receipt, marker)
	}
	if fx.patches.Load() != 0 || fx.reads.Load() != 0 {
		t.Fatalf("PATCH=%d GET=%d, want 0/0", fx.patches.Load(), fx.reads.Load())
	}

	// Rows below newer conversation never grow: a fresh progress row on the
	// covered anchor still completes without a PATCH and waits for
	// eligible progress.
	fresh := timelineCardAnchor + "/update/42"
	queueExecCardRow(t, ctx, h, fresh, "", true)
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, fresh); status != store.OutboxSent || receipt != "" {
		t.Fatalf("fresh covered row = %s %q", status, receipt)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("covered anchor was PATCHed: %d", fx.patches.Load())
	}
}

// TestClosureStillPatchesWhenCardIsAtBottom preserves the first-closure
// contract: with no visible conversation below, the closure snapshot still
// patches the card it closes in place.
func TestClosureStillPatchesWhenCardIsAtBottom(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	closureKey := timelineCardAnchor + "/update/state/needs_input/7"
	queueExecCardRow(t, ctx, h, closureKey, "等待补充信息", true)
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, closureKey); status != store.OutboxSent || receipt != execCardMessage {
		t.Fatalf("eligible closure row = %s %q, want the patch receipt", status, receipt)
	}
	if fx.patches.Load() != 1 || !containsRunes(fx.lastPatchContent(), "等待补充信息") {
		t.Fatalf("PATCH=%d content=%q, want exactly the closure patch", fx.patches.Load(), fx.lastPatchContent())
	}
}

// TestCoveredClosureReplacedWithBottomCard: a closure whose row was
// enqueued while the card was still at bottom, but raced with a visible
// topic message before dispatch, must never PATCH the covered card. The
// first-claim transaction replaces it atomically with an idempotent bottom
// card create carrying the final state, so the status stays visible below
// the conversation even when no later event arrives.
func TestCoveredClosureReplacedWithBottomCard(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	closureKey := timelineCardAnchor + "/update/state/needs_input/7"
	queueExecCardRow(t, ctx, h, closureKey, "等待补充信息", true)
	timelineMessage(t, ctx, h, "om_user_reply")

	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, closureKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("covered closure row = %s %q %q, want completed without a PATCH", status, receipt, marker)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("covered card was PATCHed by the closure: %d", fx.patches.Load())
	}
	if !strings.Contains(fx.logs.String(), "replaced with a bottom card create") {
		t.Fatalf("replacement evidence missing: %q", fx.logs.String())
	}
	// No replacement card was delivered in this pass; deliver it now.
	h.pollOutbox(t, ctx)
	if fx.cardReplies.Load() == 0 {
		t.Fatal("bottom replacement card never posted")
	}
	if created := fx.createdCard(); !containsRunes(created, "等待补充信息") {
		t.Fatalf("replacement card lost the final status: %q", created)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("replacement delivery PATCHed anything: %d", fx.patches.Load())
	}
	// Delivery retries converge: no duplicate bottom card, no PATCH.
	delivered := fx.cardReplies.Load()
	h.pollOutbox(t, ctx)
	if fx.cardReplies.Load() != delivered || fx.patches.Load() != 0 {
		t.Fatalf("retry duplicated or patched: cards=%d patches=%d", fx.cardReplies.Load(), fx.patches.Load())
	}
}

// TestCoveredQueuedReplyReplacedWithBottomCard: an accepted queued reply
// whose patch row raced with a newer visible message keeps the reply and
// the queued phase visible at the bottom — the replacement create carries
// the reply step and the same-card reply marker, and nothing PATCHes the
// covered card.
func TestCoveredQueuedReplyReplacedWithBottomCard(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	replyKey := timelineCardAnchor + "/update/11"
	replyPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: timelineCardAnchor, CardOnly: true, Phase: "queued",
			ReplyCard: true, LastExecutionEvent: 11,
			ExecutionSteps: []store.ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}},
		ExecutionTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: replyKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: replyPayload}); err != nil {
		t.Fatal(err)
	}
	timelineMessage(t, ctx, h, "om_user_reply")

	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, replyKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("covered reply row = %s %q %q, want completed without a PATCH", status, receipt, marker)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("covered card was PATCHed by the reply: %d", fx.patches.Load())
	}
	h.pollOutbox(t, ctx)
	if fx.cardReplies.Load() == 0 {
		t.Fatal("bottom replacement card never posted")
	}
	created := fx.createdCard()
	if !containsRunes(created, "收到回复（飞书）：用方案A") {
		t.Fatalf("replacement card lost the reply: %q", created)
	}
	var rendered struct {
		Header struct {
			Title struct {
				Content string `json:"content"`
			} `json:"title"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(created), &rendered); err != nil {
		t.Fatal(err)
	}
	if rendered.Header.Title.Content != "等待调度" {
		t.Fatalf("replacement card header = %q, want the queued phase", rendered.Header.Title.Content)
	}
	// The replacement carries the same-card reply marker so running and
	// reviewing transitions keep updating it.
	var snapshot store.OutboundPayload
	row, err := h.db.OutboxItem(ctx, timelineCardAnchor+"/resume/"+strconv.FormatInt(replyRowID(t, ctx, h, replyKey), 10))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(row.Payload, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.IntakeCard == nil || !snapshot.IntakeCard.ReplyCard || snapshot.IntakeCard.Phase != "queued" ||
		snapshot.IntakeCard.Anchor != row.Key || snapshot.IntakeCard.LastExecutionEvent != 11 ||
		len(snapshot.IntakeCard.ExecutionSteps) != 1 {
		t.Fatalf("replacement snapshot = %s %+v", row.Key, snapshot.IntakeCard)
	}
	// Delivery retries converge.
	delivered := fx.cardReplies.Load()
	h.pollOutbox(t, ctx)
	if fx.cardReplies.Load() != delivered || fx.patches.Load() != 0 {
		t.Fatalf("retry duplicated or patched: cards=%d patches=%d", fx.cardReplies.Load(), fx.patches.Load())
	}
}

func replyRowID(t *testing.T, ctx context.Context, h *harness, key string) int64 {
	t.Helper()
	row, err := h.db.OutboxItem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	return int64(row.ID)
}

func containsRunes(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOfRunes(s, sub))
}

func indexOfRunes(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestReplyCardCreateFailureStaysPending: the accepted reply's new card
// create failing at the auth boundary keeps the row pending with the
// durable create semantics — the retry reuses the same client UUID
// (idempotent create) and never writes a fallback or a PATCH against the
// frozen old anchor.
func TestReplyCardCreateFailureStaysPending(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	// The reply card's create attempt fails once after dispatch. The
	// anchor's POST above already accounted for one successful create.
	fx.failNextCardReply.Store(true)
	createsBefore := fx.cardReplies.Load()

	// The closed waiting card row (needs_input, finished) is frozen; the
	// accepted reply must open its own card.
	replyKey := timelineCardAnchor + "/resume/2"
	card := store.IntakeCard{Anchor: replyKey, Phase: "queued", CardOnly: true, ReplyCard: true,
		ExecutionSteps: []store.ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}}
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", IntakeCard: &card, ExecutionTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: replyKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}

	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, replyKey); status != store.OutboxPending || receipt != "" {
		t.Fatalf("failed create row = %s %q, want pending without a receipt", status, receipt)
	}
	// The failure log stays bounded and single-line: phase and typed cause,
	// never the card payload.
	logs := fx.logs.String()
	if !strings.Contains(logs, "intake card create failed") || !strings.Contains(logs, "phase=queued") {
		t.Fatalf("create failure log missing bounded phase: %q", logs)
	}
	if strings.Contains(logs, "收到回复（飞书）：用方案A") {
		t.Fatalf("card payload reached the failure log: %q", logs)
	}
	if fx.cardReplies.Load() != createsBefore {
		t.Fatalf("create succeeded despite the injected outage: %d", fx.cardReplies.Load())
	}

	// Recovery: the retry posts the same card through the same durable key
	// (Feishu dedupes the stable client UUID, so a create that landed
	// despite the 500 can never double-post).
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, replyKey); status != store.OutboxSent || receipt == "" {
		t.Fatalf("recovered create row = %s %q", status, receipt)
	}
	if fx.cardReplies.Load() != createsBefore+1 {
		t.Fatalf("recovered create attempts = %d, want exactly one more", fx.cardReplies.Load())
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("card create failure patched the frozen anchor: %d", fx.patches.Load())
	}
}

// TestUncertainPatchOnNewAnchorParksWithoutRetry: a PATCH whose response is
// lost (connection torn after dispatch) parks the new anchor's update row
// against its journaled target for human verification and never replays the
// write — and never PATCHes the frozen old anchor.
func TestUncertainPatchOnNewAnchorParksWithoutRetry(t *testing.T) {
	fx := &execCardFixture{dropFirst: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	replyKey := timelineCardAnchor + "/resume/2"
	card := store.IntakeCard{Anchor: replyKey, Phase: "reviewing", CardOnly: true, ReplyCard: true}
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", IntakeCard: &card, ExecutionTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: replyKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, replyKey); status != store.OutboxSent || receipt == "" {
		t.Fatalf("reply card row = %s %q", status, receipt)
	}
	// The fixture answers every card POST with the same transport id, so
	// distinctness is pinned explicitly in TestExecutionReplyCardsFromSSE
	// (om_sent_reply_2 vs the closed card om_sent_reply). Here the binding
	// assertion is the durable one: the update row must claim and PATCH
	// exactly the message id the reply card row was completed with.
	newCardMessage := receiptOf(t, ctx, h, replyKey)

	updateKey := replyKey + "/update/30"
	updatePayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard:      &store.IntakeCard{Anchor: replyKey, CardOnly: true, Phase: "reviewing"},
		ExecutionTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: updateKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: updatePayload}); err != nil {
		t.Fatal(err)
	}
	// The PATCH handler drops the connection after dispatch: an uncertain
	// outcome that must park the claimed row.
	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, updateKey); status != store.OutboxParked || receipt != "" || marker != newCardMessage {
		t.Fatalf("uncertain patch row = %s %q %q, want parked against %s", status, receipt, marker, newCardMessage)
	}

	// A later poll never replays the parked write and never touches the
	// frozen old anchor.
	patchesBefore := fx.patches.Load()
	h.pollOutbox(t, ctx)
	if fx.patches.Load() != patchesBefore {
		t.Fatalf("parked patch was retried: %d -> %d", patchesBefore, fx.patches.Load())
	}
}

func receiptOf(t *testing.T, ctx context.Context, h *harness, key string) string {
	t.Helper()
	item, err := h.db.OutboxItem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	return item.MessageID
}

// TestClaimRefusesCoveredCardAfterPrecheck is the definitive dispatch-race
// guard (issue #417): a visible topic message admitted while the PATCH's
// tenant-token work runs — after the app precheck, before the durable
// claim — stops the write inside the first-claim transaction. The row
// resolves locally without a receipt, no PATCH reaches the covered card,
// and the persisted snapshot carries the dropped activity so the next
// eligible progress continues it on a fresh card.
func TestClaimRefusesCoveredCardAfterPrecheck(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	progressKey := timelineCardAnchor + "/update/41"
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: timelineCardAnchor, CardOnly: true, Phase: "reviewing",
			LastExecutionEvent: 41},
		ExecutionTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: progressKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}

	// Nothing is below the card when the app precheck runs — prove the
	// precheck passes, then admit the message in the gate window before the
	// durable claim (the deterministic equivalent of an inbound arriving
	// while the PATCH's auth/gate work runs).
	anchor, err := h.db.OutboxItem(ctx, timelineCardAnchor)
	if err != nil {
		t.Fatal(err)
	}
	precheckClear, err := h.db.TopicVisibleMessageBelowCard(ctx, testBotName, testChatID, "om_root1", "om_thread", anchor.MessageID, anchor)
	if err != nil || precheckClear {
		t.Fatalf("precheck must pass before the race: %v %v", precheckClear, err)
	}
	timelineMessage(t, ctx, h, "om_late_reply")
	h.pollOutbox(t, ctx)

	if status, receipt, marker := execCardRowState(t, ctx, h, progressKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("covered row = %s %q %q, want resolved locally without a receipt", status, receipt, marker)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("covered card was PATCHed: %d", fx.patches.Load())
	}
	if logs := fx.logs.String(); !strings.Contains(logs, "resolved locally without a receipt") &&
		!strings.Contains(logs, "superseded") {
		t.Fatalf("supersession log missing: %q", logs)
	}
	// The persisted snapshot keeps the activity: the next eligible progress
	// seeds its fresh card from it (status continuation).
	latest, err := h.db.LatestExecutionCardProgress(ctx, timelineCardAnchor)
	if err != nil {
		t.Fatal(err)
	}
	var snap store.OutboundPayload
	if err := json.Unmarshal(latest.Payload, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.IntakeCard == nil || snap.IntakeCard.LastExecutionEvent != 41 {
		t.Fatalf("covered activity lost from the persisted snapshot: %+v", snap.IntakeCard)
	}
}

// TestStaleProgressRowYieldsToClosure: a pending progress row created
// before the anchor closed resolves without a PATCH once newer conversation
// exists, while the covered closure itself is replaced with a bottom card
// create carrying the final state — the closed card is never re-opened by
// stale evidence and the lifecycle status stays visible.
func TestStaleProgressRowYieldsToClosure(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	staleKey := timelineCardAnchor + "/update/40"
	queueExecCardRow(t, ctx, h, staleKey, "", true)
	closureKey := timelineCardAnchor + "/update/state/needs_input/7"
	queueExecCardRow(t, ctx, h, closureKey, "等待补充信息", true)
	timelineMessage(t, ctx, h, "om_user_reply")

	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, staleKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("stale row = %s %q %q, want superseded without a receipt", status, receipt, marker)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, closureKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("covered closure row = %s %q, want completed without a PATCH", status, receipt)
	}
	h.pollOutbox(t, ctx)
	if fx.patches.Load() != 0 {
		t.Fatalf("PATCH count = %d, want zero", fx.patches.Load())
	}
	if created := fx.createdCard(); !containsRunes(created, "等待补充信息") {
		t.Fatalf("bottom replacement lost the final status: %q", created)
	}
}

// TestCoveredProgressWaitsWithoutNewCard: a covered plain progress row —
// heartbeat or ordinary checkpoint — resolves without a PATCH and without
// opening any new card; the persisted snapshot keeps the activity until
// eligible progress opens the continuation card.
func TestCoveredProgressWaitsWithoutNewCard(t *testing.T) {
	for _, tc := range []struct {
		name      string
		heartbeat bool
	}{
		{name: "ordinary checkpoint"},
		{name: "heartbeat checkpoint", heartbeat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{}
			h := newExecCardHarness(t, fx)
			ctx := t.Context()
			queueTimelineAnchor(t, ctx, h)

			progressKey := timelineCardAnchor + "/update/50"
			progressPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
				IntakeCard: &store.IntakeCard{Anchor: timelineCardAnchor, CardOnly: true, Phase: "reviewing",
					LastExecutionEvent: 50, Heartbeat: tc.heartbeat},
				ExecutionTaskID: "t1"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: progressKey, Bot: testBotName,
				ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: progressPayload}); err != nil {
				t.Fatal(err)
			}
			timelineMessage(t, ctx, h, "om_user_reply")

			cardsBefore := fx.cardReplies.Load()
			h.pollOutbox(t, ctx)
			if status, receipt, marker := execCardRowState(t, ctx, h, progressKey); status != store.OutboxSent || receipt != "" || marker != "" {
				t.Fatalf("covered progress row = %s %q %q, want completed without a PATCH", status, receipt, marker)
			}
			if fx.patches.Load() != 0 || fx.cardReplies.Load() != cardsBefore {
				t.Fatalf("covered progress created traffic: patches=%d cards=%d", fx.patches.Load(), fx.cardReplies.Load())
			}
			// No new card anywhere until the next eligible progress event.
			items, err := h.db.PendingOutbox(ctx, 50)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if strings.Contains(item.Key, "/resume/") {
					t.Fatalf("covered progress opened a new card: %s", item.Key)
				}
			}
			// The persisted snapshot keeps the activity for continuation.
			latest, err := h.db.LatestExecutionCardProgress(ctx, timelineCardAnchor)
			if err != nil {
				t.Fatal(err)
			}
			var snap store.OutboundPayload
			if err := json.Unmarshal(latest.Payload, &snap); err != nil {
				t.Fatal(err)
			}
			if snap.IntakeCard == nil || snap.IntakeCard.LastExecutionEvent != 50 {
				t.Fatalf("checkpoint activity lost from the persisted snapshot: %+v", snap.IntakeCard)
			}
		})
	}
}

// TestCoveredBacklogKeepsLatestStateAndReplyOnce is the deterministic
// backlog race (issue #417 review): an old queued reply row followed by a
// reviewing projection and a final, all pending when a visible topic
// message lands below the card. The claim replaces only the newest
// projection, so the final state and the accepted reply appear on exactly
// one bottom card — no phase regression, no second resume card, no PATCH
// to the covered card.
func TestCoveredBacklogKeepsLatestStateAndReplyOnce(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	replyKey := timelineCardAnchor + "/update/11"
	replyPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: timelineCardAnchor, CardOnly: true, Phase: "queued",
			ReplyCard: true, LastExecutionEvent: 11,
			ExecutionSteps: []store.ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}},
		ExecutionTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: replyKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: replyPayload}); err != nil {
		t.Fatal(err)
	}
	reviewingKey := timelineCardAnchor + "/update/state/reviewing/12"
	reviewPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: timelineCardAnchor, CardOnly: true, Phase: "reviewing",
			LastExecutionEvent: 12,
			ExecutionSteps:     []store.ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}},
		ExecutionTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: reviewingKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: reviewPayload}); err != nil {
		t.Fatal(err)
	}
	cardsBefore := fx.cardReplies.Load() // the anchor create above
	closureKey := timelineCardAnchor + "/update/state/needs_input/13"
	closurePayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", Text: "等待补充信息",
		IntakeCard: &store.IntakeCard{Anchor: timelineCardAnchor, CardOnly: true, Phase: "needs_input",
			Finished: true, WaitingForInput: true, LastExecutionEvent: 13,
			ExecutionSteps: []store.ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}},
		ExecutionTaskID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: closureKey, Bot: testBotName,
		ChatID: testChatID, RootMessageID: "om_root1", ThreadID: "om_thread", Payload: closurePayload}); err != nil {
		t.Fatal(err)
	}
	timelineMessage(t, ctx, h, "om_user_reply")

	h.pollOutbox(t, ctx)
	for _, key := range []string{replyKey, reviewingKey, closureKey} {
		if status, receipt, marker := execCardRowState(t, ctx, h, key); status != store.OutboxSent || receipt != "" || marker != "" {
			t.Fatalf("backlog row %s = %s %q %q, want completed without a PATCH", key, status, receipt, marker)
		}
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("covered card was PATCHed: %d", fx.patches.Load())
	}

	// Exactly one bottom card, carrying the final state and the reply.
	h.pollOutbox(t, ctx)
	if fx.cardReplies.Load() != cardsBefore+1 {
		t.Fatalf("bottom cards posted = %d, want exactly one beyond the anchor", fx.cardReplies.Load())
	}
	created := fx.createdCard()
	if !containsRunes(created, "等待补充信息") || !containsRunes(created, "收到回复（飞书）：用方案A") {
		t.Fatalf("replacement card lost the final state or the reply: %q", created)
	}
	// Delivery retries converge: one card stays one card.
	h.pollOutbox(t, ctx)
	if fx.cardReplies.Load() != cardsBefore+1 || fx.patches.Load() != 0 {
		t.Fatalf("retry duplicated or patched: cards=%d patches=%d", fx.cardReplies.Load(), fx.patches.Load())
	}
}

// queueReplyCardRow enqueues one reply-card row of a resumed round: a
// queued anchor create (key == anchor) or a later phase update of the new
// card. The shape mirrors the bridge's accepted-reply snapshot.
func queueReplyCardRow(t *testing.T, ctx context.Context, h *harness, key, anchor, phase string) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{
		ReplyTo: "om_root1", ExecutionTaskID: "t1",
		IntakeCard: &store.IntakeCard{Anchor: anchor, CardOnly: true, ReplyCard: true, Phase: phase,
			ExecutionSteps: []store.ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

// TestRefusedReplyCardCreateKeepsDurableTextFallback pins the F1 closure of
// the issue #417 review: Feishu definitively refuses the queued reply-card
// create (HTTP 400), which would strand the accepted reply's status because
// the ordinary acknowledgement was suppressed when the card owned it. The
// refusal is resolved durably first — the refused create completes without
// a fabricated receipt and is never re-attempted, and the stranded running
// update never PATCHes the frozen old card — and the derived plain-text row
// then delivers the accepted reply and the phase exactly once under its own
// deterministic identity. Replays never duplicate the fallback.
func TestRefusedReplyCardCreateKeepsDurableTextFallback(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	// Arms exactly one refused card create: the queued reply card's.
	fx.failNextCardReply.Store(true)
	key := timelineCardAnchor + "/resume/2"
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	queueReplyCardRow(t, ctx, h, key+"/update/state/running/3", key, "running")

	h.pollOutbox(t, ctx)
	// The refusal is resolved durably before anything user-visible happens:
	// no text yet, no PATCH of the frozen old card, no re-attempted create.
	if status, receipt, _ := execCardRowState(t, ctx, h, key); status != store.OutboxSent || receipt != "" {
		t.Fatalf("refused create row = %s %q, want sent without a receipt", status, receipt)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, key+"/update/state/running/3"); status != store.OutboxSent || receipt != "" {
		t.Fatalf("stranded running row = %s %q, want completed without a write", status, receipt)
	}
	if fx.textReplies.Load() != 0 || fx.patches.Load() != 0 || fx.cardReplies.Load() != 1 {
		t.Fatalf("refusal resolved into writes: text=%d PATCH=%d cards=%d (want only the earlier anchor create)",
			fx.textReplies.Load(), fx.patches.Load(), fx.cardReplies.Load())
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key); err != nil {
		t.Fatalf("derived text fallback row missing: %v", err)
	}

	h.pollOutbox(t, ctx)
	// The derived row delivered the accepted reply's status exactly once.
	if fx.textReplies.Load() != 1 {
		t.Fatalf("text fallback sends = %d, want exactly one", fx.textReplies.Load())
	}
	texts := fx.texts()
	// The running update queued behind the refusal folds into the claim:
	// active status, never the stale "requeued", with the retained reply.
	if len(texts) != 1 || !containsRunes(texts[0], "已收到你的答复") ||
		!containsRunes(texts[0], "任务继续执行中") ||
		!containsRunes(texts[0], "收到回复（飞书）：用方案A") ||
		containsRunes(texts[0], "已重新排队") {
		t.Fatalf("running-backlog fallback claim is stale or lost the accepted reply: %q", texts)
	}
	fallback, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key)
	if err != nil || fallback.Status != store.OutboxSent || fallback.MessageID == "" {
		t.Fatalf("delivered fallback row = %+v, %v", fallback, err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(fallback.Payload, &payload); err != nil || payload.IntakeCard != nil ||
		payload.ArchivedExecutionCard == nil || !payload.ArchivedExecutionCard.ReplyCard ||
		payload.ReplyTo != "om_root1" {
		t.Fatalf("fallback payload = %+v (%v), want the archived reply card on the bound topic", payload, err)
	}

	// Replays neither duplicate the fallback nor repeat the refused create.
	attempts := fx.createAttempts.Load()
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 || fx.createAttempts.Load() != attempts {
		t.Fatalf("replay duplicated the fallback (%d) or re-posted the refused create (%d → %d)",
			fx.textReplies.Load(), attempts, fx.createAttempts.Load())
	}
	// The frozen old anchor kept its receipt untouched.
	if item, err := h.db.OutboxItem(ctx, timelineCardAnchor); err != nil || item.MessageID != execCardMessage {
		t.Fatalf("frozen anchor receipt changed: %q %v", item.MessageID, err)
	}
}

// TestRefusedQueuedCreateOnlyClaimsQueuedStatus pins the queued-only
// refusal: with no newer lifecycle row queued for the same anchor, the one
// durable fallback claims the accepted/queued status and nothing else.
func TestRefusedQueuedCreateOnlyClaimsQueuedStatus(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	fx.failNextCardReply.Store(true)
	key := timelineCardAnchor + "/resume/2"
	queueReplyCardRow(t, ctx, h, key, key, "queued")

	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 {
		t.Fatalf("fallback sends = %d, want exactly one", fx.textReplies.Load())
	}
	texts := fx.texts()
	if len(texts) != 1 || !containsRunes(texts[0], "已收到你的答复") ||
		!containsRunes(texts[0], "已重新排队") ||
		!containsRunes(texts[0], "收到回复（飞书）：用方案A") {
		t.Fatalf("queued-only fallback lost the accepted/queued status: %q", texts)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("queued-only refusal patched: %d", fx.patches.Load())
	}
}

// TestReplyCardCreateSuccessSendsNoText pins the ordinary path around the
// F1 conversion: a successful create keeps the acknowledgement suppressed
// (the card owns the status) and the running update PATCHes the new card —
// no fallback text, no duplicate.
func TestReplyCardCreateSuccessSendsNoText(t *testing.T) {
	fx := &execCardFixture{patchAccept: "点点正在开发中"}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	queueReplyCardRow(t, ctx, h, key+"/update/state/running/3", key, "running")

	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, key); status != store.OutboxSent || receipt == "" {
		t.Fatalf("reply card row = %s %q, want sent with a receipt", status, receipt)
	}
	if fx.textReplies.Load() != 0 || fx.cardReplies.Load() != 2 || fx.patches.Load() != 1 {
		t.Fatalf("successful create path changed: text=%d cards=%d PATCH=%d, want 0/2/1",
			fx.textReplies.Load(), fx.cardReplies.Load(), fx.patches.Load())
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key); !isNotFoundTest(err) {
		t.Fatalf("successful create staged a text fallback: %v", err)
	}
}

func isNotFoundTest(err error) bool { return errors.Is(err, store.ErrNotFound) }

// TestUncertainReplyCardCreateKeepsRetryContract pins the F1 boundary: an
// uncertain create outcome (HTTP 500) never converts into a write — the row
// stays pending without a fallback until the stable-UUID retry confirms the
// create, and only then completes with the card receipt and no text.
func TestUncertainReplyCardCreateKeepsRetryContract(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	fx.failNextCardReply.Store(true)

	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, key); status != store.OutboxPending || receipt != "" {
		t.Fatalf("uncertain create row = %s %q, want pending without a receipt", status, receipt)
	}
	if fx.textReplies.Load() != 0 {
		t.Fatalf("uncertain outcome produced a fallback text: %d", fx.textReplies.Load())
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key); err == nil {
		t.Fatal("uncertain outcome staged a text fallback row")
	}

	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, key); status != store.OutboxSent || receipt == "" {
		t.Fatalf("recovered create row = %s %q", status, receipt)
	}
	if fx.textReplies.Load() != 0 || fx.patches.Load() != 0 {
		t.Fatalf("recovered create wrote beside the card: text=%d PATCH=%d", fx.textReplies.Load(), fx.patches.Load())
	}
}

// TestRetryAfterFailedCreateKeepsUserMessageAboveCard is the durable F2
// reproduction from the issue #417 review: the first reply-card POST fails
// with HTTP 500 before Feishu creates anything, the user message arrives
// (its normalized Feishu CreateTime recorded), and only the second POST
// succeeds. The card's create receipt carries the server creation time, so
// the probe can prove the message was remotely created BEFORE the card: the
// card sits below it and the next phase transition PATCHes in place — one
// card POST, one PATCH, no duplicate card.
func TestRetryAfterFailedCreateKeepsUserMessageAboveCard(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	key := timelineCardAnchor
	fx.failNextCardReply.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")

	h.pollOutbox(t, ctx)
	failed, err := h.db.OutboxItem(ctx, key)
	if err != nil || failed.Status != store.OutboxPending || failed.FirstAttemptAt.IsZero() {
		t.Fatalf("failed attempt did not stay pending: %+v, %v", failed, err)
	}
	time.Sleep(2 * time.Millisecond)
	// The inbound is admitted with its authoritative Feishu CreateTime; the
	// message was created on the server a moment before its admission, so
	// the fact is strictly earlier than the retry's create_time even at
	// millisecond resolution (ties count conservatively as below).
	if err := h.db.RecordTopicMessage(ctx, store.TopicMessage{
		Bot: testBotName, ChatID: testChatID, RootID: "om_root1", ThreadID: "om_thread", MessageID: "om_before_success",
		Source: "inbound", CreatedAt: time.Now(), RemoteCreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	delivered, err := h.db.OutboxItem(ctx, key)
	if err != nil || delivered.Status != store.OutboxSent || delivered.MessageID == "" {
		t.Fatalf("retry did not post: %+v, %v", delivered, err)
	}
	below, err := h.db.TopicVisibleMessageBelowCard(ctx, testBotName, testChatID, "om_root1", "om_thread", delivered.MessageID, delivered)
	if err != nil {
		t.Fatal(err)
	}
	queueReplyCardRow(t, ctx, h, key+"/update/state/reviewing/4", key, "reviewing")
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if below || fx.cardReplies.Load() != 1 || fx.patches.Load() != 1 {
		t.Fatalf("message arrived before successful card POST, yet covered=%t, successful card POSTs=%d, PATCHs=%d; want false, 1, 1",
			below, fx.cardReplies.Load(), fx.patches.Load())
	}
}

// TestUUIDRecoveredCreateKeepsLaterConversationBelow pins the F2 ambiguous
// branch: the first create lands remotely but its response is lost (HTTP
// 500 after the create), so the card's server creation time precedes the
// retry. The stable UUID recovers the same message with the ORIGINAL
// create_time, which keeps a message created between the attempts genuinely
// below the card — the local attempt clock never overrules the server
// facts, and the covered card is not PATCHed.
func TestUUIDRecoveredCreateKeepsLaterConversationBelow(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	key := timelineCardAnchor + "/resume/2"
	queueTimelineAnchor(t, ctx, h)
	// The first reply-card create lands remotely but its response is lost.
	fx.failAfterCreate.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")

	h.pollOutbox(t, ctx)
	if status, _, _ := execCardRowState(t, ctx, h, key); status != store.OutboxPending {
		t.Fatalf("uncertain create row = %s, want pending", status)
	}
	acknowledged := fx.cardReplies.Load()
	time.Sleep(2 * time.Millisecond)
	if err := h.db.RecordTopicMessage(ctx, store.TopicMessage{
		Bot: testBotName, ChatID: testChatID, RootID: "om_root1", ThreadID: "om_thread", MessageID: "om_between_attempts",
		Source: "inbound", CreatedAt: time.Now(), RemoteCreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	delivered, err := h.db.OutboxItem(ctx, key)
	if err != nil || delivered.Status != store.OutboxSent || delivered.MessageID == "" {
		t.Fatalf("UUID retry did not recover the card: %+v, %v", delivered, err)
	}
	if fx.cardReplies.Load() != acknowledged {
		t.Fatalf("UUID retry acknowledged a fresh create: %d → %d", acknowledged, fx.cardReplies.Load())
	}
	below, err := h.db.TopicVisibleMessageBelowCard(ctx, testBotName, testChatID, "om_root1", "om_thread", delivered.MessageID, delivered)
	if err != nil {
		t.Fatal(err)
	}
	// A plain running progress row on the recovered card waits out of the
	// conversation's way instead of patching above the message.
	updateKey := key + "/update/state/running/5"
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
		IntakeCard: &store.IntakeCard{Anchor: key, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: updateKey, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, updateKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("covered progress row on the recovered card = %s %q %q", status, receipt, marker)
	}
	if !below || fx.patches.Load() != 0 {
		t.Fatalf("conversation created between the uncertain attempts not accounted: covered=%t PATCH=%d",
			below, fx.patches.Load())
	}
}

// TestRefusedQueuedCreateKeepsBacklogLifecycleOrder pins the refusal
// fallback against a full backlog (issue #417 review): a queued reply-card
// create, a newer running projection and a newest final projection are all
// queued when Feishu refuses the create. The fallback stays outside the
// projection namespace, folds the newest lifecycle status (the final row's
// 等待补充信息 with the retained reply — the backlog rows can only complete
// silently once the anchor is dead, so folding is the one chance to keep
// the current state visible), the backlog completes without writes against
// the frozen anchor, and the fallback delivers one idempotent visible
// message whose claim matches the folded phase.
func TestRefusedQueuedCreateKeepsBacklogLifecycleOrder(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	fx.failNextCardReply.Store(true)
	key := timelineCardAnchor + "/resume/2"
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	queueReplyCardRow(t, ctx, h, key+"/update/state/running/3", key, "running")
	// A newest final projection queued before the refusal.
	finalKey := key + "/update/state/needs_input/4"
	finalPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
		Text: "等待补充信息",
		IntakeCard: &store.IntakeCard{Anchor: key, CardOnly: true, Phase: "needs_input",
			Finished: true, WaitingForInput: true,
			ExecutionSteps: []store.ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: finalKey, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: finalPayload}); err != nil {
		t.Fatal(err)
	}

	h.pollOutbox(t, ctx)
	// The refusal resolved: create and backlog all completed without a write
	// against the frozen anchor, and only the derived fallback is pending.
	for _, k := range []string{key, key + "/update/state/running/3", finalKey} {
		if status, receipt, _ := execCardRowState(t, ctx, h, k); status != store.OutboxSent || receipt != "" {
			t.Fatalf("refused-create backlog row %s = %s %q, want sent without a receipt", k, status, receipt)
		}
	}
	if fx.patches.Load() != 0 || fx.cardReplies.Load() != 1 {
		t.Fatalf("backlog wrote beside the refusal: PATCH=%d cards=%d", fx.patches.Load(), fx.cardReplies.Load())
	}

	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 {
		t.Fatalf("fallback sends = %d, want exactly one", fx.textReplies.Load())
	}
	texts := fx.texts()
	// The fallback folds the newest lifecycle status: the final row's
	// 等待补充信息 with the retained reply, never a stale "requeued" claim.
	if len(texts) != 1 || !containsRunes(texts[0], "已收到你的答复") ||
		!containsRunes(texts[0], "等待补充信息") ||
		!containsRunes(texts[0], "收到回复（飞书）：用方案A") ||
		containsRunes(texts[0], "已重新排队") {
		t.Fatalf("fallback claim does not carry the newest final status with the retained reply: %q", texts)
	}

	// The newest card projection is still the newest lifecycle row — the
	// fallback never overrides it by ID.
	latest, err := h.db.LatestExecutionCardProgress(ctx, timelineCardAnchor)
	if err != nil || latest.Key != finalKey {
		t.Fatalf("latest execution projection = %s (%v), want the newest lifecycle row %s", latest.Key, err, finalKey)
	}
	// Replays stay one visible message and never re-POST the refused create.
	attempts := fx.createAttempts.Load()
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 || fx.createAttempts.Load() != attempts || fx.patches.Load() != 0 {
		t.Fatalf("replay duplicated the fallback (%d), retried the refusal (%d → %d) or patched (%d)",
			fx.textReplies.Load(), attempts, fx.createAttempts.Load(), fx.patches.Load())
	}
}

// TestDelayedCallbackWithServerFactKeepsCardPatchable pins the F2
// delayed-callback closure: a user message whose authoritative Feishu
// CreateTime proves it was created BEFORE the delivered card, but whose
// inbound callback is admitted only after the card's completion (a higher
// timeline id), no longer freezes the card — the comparable server facts
// decide regardless of observation order and the next phase transition
// PATCHes in place. The mirrored delayed case (created after the card,
// callback admitted late) still counts as below, so a plain progress row
// waits instead of patching above real conversation.
func TestDelayedCallbackWithServerFactKeepsCardPatchable(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	key := timelineCardAnchor
	queueReplyCardRow(t, ctx, h, key, key, "queued")

	h.pollOutbox(t, ctx)
	delivered, err := h.db.OutboxItem(ctx, key)
	if err != nil || delivered.Status != store.OutboxSent || delivered.MessageID == "" {
		t.Fatalf("reply card create did not deliver: %+v, %v", delivered, err)
	}
	// The card's authoritative server creation time from its receipt.
	var cardServerAt int64
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow("SELECT remote_created_at FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, delivered.MessageID).Scan(&cardServerAt)
	}); err != nil {
		t.Fatal(err)
	}
	if cardServerAt <= 0 {
		t.Fatalf("delivered card carries no server creation fact: %d", cardServerAt)
	}
	// Deterministic delayed callback: admitted after the completion (later
	// timeline id), yet the server created the message a second before the
	// card. Above by comparable facts.
	if err := h.db.RecordTopicMessage(ctx, store.TopicMessage{
		Bot: testBotName, ChatID: testChatID, RootID: "om_root1", ThreadID: "om_thread", MessageID: "om_delayed_early",
		Source: "inbound", CreatedAt: time.Now(),
		RemoteCreatedAt: time.UnixMilli(cardServerAt).Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	below, err := h.db.TopicVisibleMessageBelowCard(ctx, testBotName, testChatID, "om_root1", "om_thread", delivered.MessageID, delivered)
	if err != nil {
		t.Fatal(err)
	}
	updateKey := key + "/update/state/reviewing/4"
	queueReplyCardRow(t, ctx, h, updateKey, key, "reviewing")
	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, updateKey); status != store.OutboxSent || receipt != delivered.MessageID || marker != delivered.MessageID {
		t.Fatalf("reviewing update on the delayed-early topic = %s %q %q, want an in-place PATCH of %s", status, receipt, marker, delivered.MessageID)
	}
	if below || fx.patches.Load() != 1 || fx.cardReplies.Load() != 1 {
		t.Fatalf("delayed callback for a message the server created before the card still covered the card: covered=%t PATCH=%d cards=%d; want false/1/1",
			below, fx.patches.Load(), fx.cardReplies.Load())
	}

	// The mirrored delayed case stays below: a message the server created
	// AFTER the card whose callback lands late must not be patched over.
	if err := h.db.RecordTopicMessage(ctx, store.TopicMessage{
		Bot: testBotName, ChatID: testChatID, RootID: "om_root1", ThreadID: "om_thread", MessageID: "om_delayed_late",
		Source: "inbound", CreatedAt: time.Now(),
		RemoteCreatedAt: time.UnixMilli(cardServerAt).Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	below, err = h.db.TopicVisibleMessageBelowCard(ctx, testBotName, testChatID, "om_root1", "om_thread", delivered.MessageID, delivered)
	if err != nil || !below {
		t.Fatalf("delayed callback for a message created after the card lost the below evidence: %v %v", below, err)
	}
	plainKey := key + "/update/state/running/5"
	plainPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
		IntakeCard: &store.IntakeCard{Anchor: key, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: plainKey, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: plainPayload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, plainKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("covered plain progress over real conversation = %s %q %q, want completed without a PATCH", status, receipt, marker)
	}
	if fx.patches.Load() != 1 {
		t.Fatalf("covered progress patched the card: %d", fx.patches.Load())
	}
}

// queueExecutionAnchorCreateRow enqueues one refused-anchor create row with
// an explicit snapshot, so direct active/final creates can exercise the
// fallback wording derivation.
func queueExecutionAnchorCreateRow(t *testing.T, ctx context.Context, h *harness, key string, card *store.IntakeCard, text string) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
		Text: text, IntakeCard: card})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

// TestRefusedActiveDirectCreateClaimsActiveStatus: an accepted reply's
// re-anchored ACTIVE card create (running snapshot marked ReplyCard) is
// definitively refused with no newer lifecycle row queued — the one
// durable fallback claims the active status with the reply acknowledgement,
// never a stale "requeued".
func TestRefusedActiveDirectCreateClaimsActiveStatus(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	fx.failNextCardReply.Store(true)
	key := timelineCardAnchor + "/resume/2"
	queueExecutionAnchorCreateRow(t, ctx, h, key, &store.IntakeCard{Anchor: key, CardOnly: true,
		ReplyCard: true, Phase: "running",
		ExecutionSteps: []store.ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}}, "")

	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 {
		t.Fatalf("fallback sends = %d, want exactly one", fx.textReplies.Load())
	}
	texts := fx.texts()
	if len(texts) != 1 || !containsRunes(texts[0], "已收到你的答复") ||
		!containsRunes(texts[0], "任务继续执行中") ||
		!containsRunes(texts[0], "收到回复（飞书）：用方案A") ||
		containsRunes(texts[0], "已重新排队") {
		t.Fatalf("active direct-create fallback claim wrong: %q", texts)
	}
	if fx.patches.Load() != 0 || fx.cardReplies.Load() != 1 {
		t.Fatalf("active direct create wrote beside the refusal: PATCH=%d cards=%d",
			fx.patches.Load(), fx.cardReplies.Load())
	}
}

// TestRefusedFinalDirectCreateShowsFinalStatus: a lifecycle final card
// create (merged, no accepted reply) is definitively refused — the fallback
// shows the final status alone, with no false reply acknowledgement and no
// requeued claim.
func TestRefusedFinalDirectCreateShowsFinalStatus(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	fx.failNextCardReply.Store(true)
	key := timelineCardAnchor + "/resume/2"
	queueExecutionAnchorCreateRow(t, ctx, h, key, &store.IntakeCard{Anchor: key, CardOnly: true,
		Phase: "merged", Finished: true}, "已合并交付")

	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 {
		t.Fatalf("fallback sends = %d, want exactly one", fx.textReplies.Load())
	}
	texts := fx.texts()
	if len(texts) != 1 || containsRunes(texts[0], "已收到你的答复") ||
		containsRunes(texts[0], "已重新排队") || !containsRunes(texts[0], "已合并交付") {
		t.Fatalf("final direct-create fallback claimed a reply or lost the final status: %q", texts)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("final direct create refusal patched: %d", fx.patches.Load())
	}
}

// TestFallbackFirstDispatchFoldsLateRunning pins the pre-dispatch fold
// (issue #417 review): a lifecycle update enqueued only AFTER the refusal
// conversion staged the queued-claim text — but before the text's first
// dispatch — is folded into that initial send, so the topic sees exactly
// one text with the active status. After dispatch has begun the text is
// immutable: later events never rewrite or duplicate it.
func TestFallbackFirstDispatchFoldsLateRunning(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	fx.failNextCardReply.Store(true)
	key := timelineCardAnchor + "/resume/2"
	queueReplyCardRow(t, ctx, h, key, key, "queued")

	// Poll 1: the refusal is resolved durably; the queued-claim fallback
	// row is staged and nothing has dispatched it yet.
	h.pollOutbox(t, ctx)
	staged, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key)
	if err != nil || staged.Status != store.OutboxPending {
		t.Fatalf("staged fallback row = %+v, %v", staged, err)
	}
	var stagedView store.OutboundPayload
	if err := json.Unmarshal(staged.Payload, &stagedView); err != nil ||
		stagedView.IntakeCard != nil || stagedView.ArchivedExecutionCard == nil {
		t.Fatalf("staged fallback payload = %+v (%v)", stagedView, err)
	}
	if fx.textReplies.Load() != 0 {
		t.Fatalf("staged fallback dispatched during staging: %d", fx.textReplies.Load())
	}

	// The lifecycle update arrives only after staging, before text polling.
	runningKey := key + "/update/state/running/3"
	queueReplyCardRow(t, ctx, h, runningKey, key, "running")

	// Poll 2: the fallback's first dispatch folds the running state —
	// exactly one text with the active claim — and the update itself
	// completes without a write against the dead anchor.
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 {
		t.Fatalf("fallback sends = %d, want exactly one", fx.textReplies.Load())
	}
	texts := fx.texts()
	if len(texts) != 1 || !containsRunes(texts[0], "任务继续执行中") ||
		!containsRunes(texts[0], "收到回复（飞书）：用方案A") ||
		containsRunes(texts[0], "已重新排队") {
		t.Fatalf("first dispatch did not fold the late running update: %q", texts)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, runningKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("late running row = %s %q, want completed without a write", status, receipt)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("folded dispatch patched the frozen card: %d", fx.patches.Load())
	}

	// After dispatch has begun the text is immutable: a later lifecycle
	// event completes silently and never rewrites or duplicates the send.
	lateKey := key + "/update/state/reviewing/7"
	queueReplyCardRow(t, ctx, h, lateKey, key, "reviewing")
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 || fx.patches.Load() != 0 {
		t.Fatalf("post-dispatch lifecycle event changed the visible state: texts=%d PATCH=%d",
			fx.textReplies.Load(), fx.patches.Load())
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, lateKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("late reviewing row = %s %q", status, receipt)
	}
	// Re-polls stay one visible message.
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 {
		t.Fatalf("re-poll duplicated the fallback: %d", fx.textReplies.Load())
	}
}
