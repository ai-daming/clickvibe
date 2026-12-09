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
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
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
	// The refusal resolved: the create and the plain running progress row
	// complete without a write against the frozen anchor. The eligible final
	// row stays pending while the initial fallback row is pending — a pending
	// first fallback is not proof of delivery, so the closure decides only
	// against the durable outcome (issue #417 review F3 rework).
	for _, k := range []string{key, key + "/update/state/running/3"} {
		if status, receipt, _ := execCardRowState(t, ctx, h, k); status != store.OutboxSent || receipt != "" {
			t.Fatalf("refused-create backlog row %s = %s %q, want sent without a receipt", k, status, receipt)
		}
	}
	if status, _, _ := execCardRowState(t, ctx, h, finalKey); status != store.OutboxPending {
		t.Fatalf("eligible final row decided against a pending fallback = %s", status)
	}
	if fx.patches.Load() != 0 || fx.cardReplies.Load() != 1 {
		t.Fatalf("backlog wrote beside the refusal: PATCH=%d cards=%d", fx.patches.Load(), fx.cardReplies.Load())
	}

	// Poll 2: the fallback's first dispatch folds the still-pending final
	// row (the refresh selects the newest applicable snapshot regardless of
	// completion status) and delivers one visible text. The final row has a
	// lower outbox id, so it dispatched before the fallback this poll and
	// waits one more round.
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 1 {
		t.Fatalf("fallback sends = %d, want exactly one", fx.textReplies.Load())
	}
	// Poll 3: the final row now decides against the sent receipt — folded,
	// silent, one message.
	h.pollOutbox(t, ctx)
	if status, _, _ := execCardRowState(t, ctx, h, finalKey); status != store.OutboxSent {
		t.Fatalf("folded final row never resolved = %s", status)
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

// TestInboundEvidenceFailureRollsBackAdmissionAndBlocksOldCardPatch is the
// issue #417 review F6 regression: admission and its topic-timeline evidence
// commit or roll back together through the real callback. An injected local
// write failure fails the callback before the ack with a phase-named,
// bounded, redacted cause (never the raw multiline trigger text) and leaves
// neither an inbox row nor evidence behind. The redelivery Feishu already
// performs then admits both once; repeated duplicates stay one inbox row and
// one evidence row; inbox completion keeps the evidence; and the pending
// phase PATCH probe sees the recovered reply below the card, so the old card
// is never PATCHed above it — zero old-card PATCH writes.
func TestInboundEvidenceFailureRollsBackAdmissionAndBlocksOldCardPatch(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)

	msg := baseMessage("evt_f6_rollback", "om_f6_reply", testRequester, time.Now().Add(time.Second))
	msg.RootID, msg.ThreadID, msg.Text = "om_root1", "om_thread", "后续进展如何"
	execSQL := func(statement string) {
		t.Helper()
		if err := h.db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(statement)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	const privateCause = "private-line1\nprivate-line2 secret=token"
	execSQL(`CREATE TRIGGER fail_f6_topic_observation BEFORE INSERT ON topic_messages
		WHEN NEW.message_id = 'om_f6_reply'
		BEGIN SELECT RAISE(ABORT, '` + privateCause + `'); END`)
	callback := h.app.onMessage(testBotName, h.app.Config.Bots[testBotName])

	firstErr := callback(ctx, msg)
	if firstErr == nil {
		t.Fatal("a failed timeline evidence insert must fail admission before the ack")
	}
	rendered := firstErr.Error()
	if strings.ContainsRune(rendered, '\n') || strings.Contains(rendered, "private") ||
		strings.Contains(rendered, "secret") || strings.Contains(rendered, "token") ||
		strings.Contains(rendered, "om_f6_reply") || len(rendered) > 200 {
		t.Fatalf("admission failure leaked an unbounded or unredacted cause: %q", rendered)
	}
	if !strings.Contains(rendered, "inbound admission") {
		t.Fatalf("admission failure does not name the phase: %q", rendered)
	}
	evidence := func() int {
		t.Helper()
		var n int
		if err := h.db.Change(ctx, func(tx *store.Tx) error {
			return tx.QueryRow("SELECT count(*) FROM topic_messages WHERE bot=? AND message_id=?",
				testBotName, msg.MessageID).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if h.pendingInbound(t, ctx)[msg.MessageID] {
		t.Fatal("the failed admission left an inbox row behind")
	}
	if n := evidence(); n != 0 {
		t.Fatalf("the failed admission left %d evidence rows behind", n)
	}

	// The database recovers; the same Feishu event is redelivered and both
	// rows persist exactly once, sharing one observation instant.
	execSQL("DROP TRIGGER fail_f6_topic_observation")
	if err := callback(ctx, msg); err != nil {
		t.Fatalf("redelivery after recovery failed: %v", err)
	}
	if !h.pendingInbound(t, ctx)[msg.MessageID] {
		t.Fatal("the redelivery did not admit the event")
	}
	if n := evidence(); n != 1 {
		t.Fatalf("the redelivery recorded %d evidence rows, want 1", n)
	}
	var inboxAt, evidenceAt, remoteAt int64
	var rootID, threadID, source string
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.QueryRow("SELECT created_at FROM inbound_events WHERE bot=? AND event_id=?",
			testBotName, msg.EventID).Scan(&inboxAt); err != nil {
			return err
		}
		return tx.QueryRow("SELECT created_at, remote_created_at, root_id, thread_id, source FROM topic_messages WHERE bot=? AND message_id=?",
			testBotName, msg.MessageID).Scan(&evidenceAt, &remoteAt, &rootID, &threadID, &source)
	}); err != nil {
		t.Fatal(err)
	}
	if inboxAt == 0 || inboxAt != evidenceAt {
		t.Fatalf("admission and evidence observation instants diverged: inbox=%d evidence=%d", inboxAt, evidenceAt)
	}
	if remoteAt != msg.CreatedAt.UnixMilli() {
		t.Fatalf("evidence server fact = %d, want the normalized CreateTime %d", remoteAt, msg.CreatedAt.UnixMilli())
	}
	if rootID != "om_root1" || threadID != "om_thread" || source != "inbound" {
		t.Fatalf("evidence aliases or source lost: %q %q %q", rootID, threadID, source)
	}

	// Repeated duplicates stay one inbox row and one evidence row.
	for range 2 {
		if err := callback(ctx, msg); err != nil {
			t.Fatalf("duplicate delivery failed: %v", err)
		}
	}
	if n := evidence(); n != 1 {
		t.Fatalf("duplicates grew the evidence to %d rows", n)
	}
	if n := len(h.pendingInbound(t, ctx)); n != 1 {
		t.Fatalf("duplicates grew the inbox to %d rows", n)
	}

	// The evidence outlives inbox completion, which erases the payload.
	h.pollInbound(t, ctx)
	if h.pendingInbound(t, ctx)[msg.MessageID] {
		t.Fatal("unmatched chatter did not complete")
	}
	if n := evidence(); n != 1 {
		t.Fatalf("inbox completion lost the evidence row: %d", n)
	}

	// The recovered reply keeps the old card covered: the pending phase
	// PATCH completes without writing and the old card stays unpatched.
	progressKey := timelineCardAnchor + "/update/41"
	queueExecCardRow(t, ctx, h, progressKey, "", true)
	h.pollOutbox(t, ctx)
	if status, receipt, marker := execCardRowState(t, ctx, h, progressKey); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("covered progress row = %s %q %q, want completed without a PATCH", status, receipt, marker)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("old card %s was PATCHed above the recovered reply: %d writes", execCardMessage, fx.patches.Load())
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

// queueExecutionClosureRow enqueues one lifecycle closure/wait update row of
// the refused round anchor, mirroring the bridge's final snapshots.
func queueExecutionClosureRow(t *testing.T, ctx context.Context, h *harness, anchor, phase, text string, rev int64, waiting bool) string {
	t.Helper()
	key := fmt.Sprintf("%s/update/state/%s/%d", anchor, phase, rev)
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
		Text: text,
		IntakeCard: &store.IntakeCard{Anchor: anchor, CardOnly: true, Phase: phase,
			Finished: true, WaitingForInput: waiting}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	return key
}

func outboxPayloadText(t *testing.T, ctx context.Context, h *harness, key string) store.OutboundPayload {
	t.Helper()
	item, err := h.db.OutboxItem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var p store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// refusedReplyAnchorWithQueuedText stages the whole F3 scene: a queued
// reply-card create is definitively refused, the durable plain-text queued
// acknowledgement is already delivered, and the refusal fallback row proves
// the dead chain. It returns the round anchor.
func refusedReplyAnchorWithQueuedText(t *testing.T, ctx context.Context, h *harness, fx *execCardFixture) string {
	t.Helper()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	fx.failNextCardReply.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	h.pollOutbox(t, ctx)
	staged, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key)
	if err != nil || staged.Status != store.OutboxPending {
		t.Fatalf("staged fallback = %+v, %v", staged, err)
	}
	h.pollOutbox(t, ctx)
	texts := fx.texts()
	if len(texts) != 1 || !containsRunes(texts[0], "已重新排队") {
		t.Fatalf("queued acknowledgement missing: %q", texts)
	}
	fallback, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key)
	if err != nil || fallback.Status != store.OutboxSent || fallback.MessageID == "" {
		t.Fatalf("delivered fallback = %+v, %v", fallback, err)
	}
	return key
}

// TestRefusedAnchorCancellationSurfacesOnceAtBottom is the durable F3
// closure (issue #417 review): after the definitive refusal and the
// delivered queued text, an SSE cancelled state arrives. The cancellation
// surfaces exactly once at the topic bottom under its own durable identity,
// the old card keeps zero PATCHes, the sent queued text stays byte-identical,
// and redelivery/re-polls neither duplicate the closure nor re-attempt
// anything.
func TestRefusedAnchorCancellationSurfacesOnceAtBottom(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	anchor := refusedReplyAnchorWithQueuedText(t, ctx, h, fx)
	fallbackKey := store.ExecutionFallbackKeyPrefix + anchor
	sentBefore := outboxPayloadText(t, ctx, h, fallbackKey)

	cancelKey := queueExecutionClosureRow(t, ctx, h, anchor, "cancelled", "任务已取消", 13, false)
	// Poll 1 stages the durable conversion; poll 2 delivers the derived row.
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)

	// Exactly one new visible text: the cancellation, below the queued one.
	texts := fx.texts()
	if len(texts) != 2 || !containsRunes(texts[0], "已重新排队") || !containsRunes(texts[1], "任务已取消") {
		t.Fatalf("cancellation did not surface once at the bottom: %q", texts)
	}
	if fx.patches.Load() != 0 || fx.createAttempts.Load() != 2 {
		t.Fatalf("closure wrote beside the refusal: PATCH=%d creates=%d", fx.patches.Load(), fx.createAttempts.Load())
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("stranded cancellation row = %s %q, want sent without a receipt", status, receipt)
	}
	derived, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey)
	if err != nil || derived.Status != store.OutboxSent || derived.MessageID == "" {
		t.Fatalf("derived cancellation row = %+v, %v; want sent with a receipt", derived, err)
	}
	derivedView := outboxPayloadText(t, ctx, h, store.ExecutionFallbackKeyPrefix+cancelKey)
	if derivedView.IntakeCard != nil || derivedView.ArchivedExecutionCard == nil ||
		derivedView.ArchivedExecutionCard.Phase != "cancelled" ||
		!containsRunes(derivedView.Text, "任务已取消") || containsRunes(derivedView.Text, "已重新排队") {
		t.Fatalf("derived cancellation payload = %+v", derivedView)
	}
	// The sent queued text row is untouched: same payload, same receipt.
	sentAfter := outboxPayloadText(t, ctx, h, fallbackKey)
	if sentAfter.Text != sentBefore.Text || !containsRunes(sentAfter.Text, "已重新排队") {
		t.Fatalf("sent fallback text was rewritten: %q → %q", sentBefore.Text, sentAfter.Text)
	}
	if item, err := h.db.OutboxItem(ctx, fallbackKey); err != nil ||
		item.MessageID != "om_sent_new" || item.Status != store.OutboxSent {
		t.Fatalf("sent fallback row changed: %+v %v", item, err)
	}
	if latest, err := h.db.LatestExecutionCardProgress(ctx, timelineCardAnchor); err != nil || latest.Key != cancelKey {
		t.Fatalf("latest projection = %s (%v), want the cancellation row", latest.Key, err)
	}

	// Redelivery and re-polls: still exactly one closure text, no new writes.
	attempts, patches := fx.createAttempts.Load(), fx.patches.Load()
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 2 || fx.createAttempts.Load() != attempts || fx.patches.Load() != patches {
		t.Fatalf("re-poll duplicated or rewrote: texts=%d creates=%d→%d PATCH=%d→%d",
			len(fx.texts()), attempts, fx.createAttempts.Load(), patches, fx.patches.Load())
	}
}

// TestRefusedAnchorClosureFoldsIntoFirstDispatchOnce pins ordering 1: a
// closure enqueued after staging but before the fallback text's first
// dispatch folds into that initial send exactly once — one visible text
// carrying the newest terminal state, no separate bottom closure, no
// duplicate.
func TestRefusedAnchorClosureFoldsIntoFirstDispatchOnce(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	fx.failNextCardReply.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	h.pollOutbox(t, ctx)
	cancelKey := queueExecutionClosureRow(t, ctx, h, key, "cancelled", "任务已取消", 13, false)

	h.pollOutbox(t, ctx)
	texts := fx.texts()
	if len(texts) != 1 || !containsRunes(texts[0], "已收到你的答复") ||
		!containsRunes(texts[0], "任务已取消") || containsRunes(texts[0], "已重新排队") {
		t.Fatalf("first dispatch did not fold the closure once: %q", texts)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("folded closure row = %s %q, want sent without a receipt", status, receipt)
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); !isNotFoundTest(err) {
		t.Fatalf("folded closure staged its own bottom row: %v", err)
	}
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 1 || fx.patches.Load() != 0 {
		t.Fatalf("re-poll duplicated the folded closure: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
}

// TestRefusedAnchorClosureSurvivesAmbiguousFirstDispatch pins ordering 3:
// the initial fallback's dispatch already began before the closure existed
// (its text is immutable and carries only the queued claim). The closure
// must not be swallowed by that ambiguous attempt: it stages its own durable
// bottom row, delivered once below the queued acknowledgement — never
// replayed into a rewrite of the sent text.
func TestRefusedAnchorClosureSurvivesAmbiguousFirstDispatch(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	fx.failNextCardReply.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 0 {
		t.Fatalf("staged fallback dispatched during staging: %d", fx.textReplies.Load())
	}
	// The first dispatch attempt began (the attempt stamp persisted, the
	// outcome was lost): the text is immutable from here on.
	fallbackKey := store.ExecutionFallbackKeyPrefix + key
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE outbox SET first_attempt_at=? WHERE key=? AND status=?",
			time.Now().UnixMilli(), fallbackKey, store.OutboxPending)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	cancelKey := queueExecutionClosureRow(t, ctx, h, key, "cancelled", "任务已取消", 13, false)
	// Poll 1 sends the immutable queued claim and stages the closure's own
	// row; poll 2 delivers the derived bottom text.
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	texts := fx.texts()
	if len(texts) != 2 || !containsRunes(texts[0], "已重新排队") || !containsRunes(texts[1], "任务已取消") {
		t.Fatalf("closure did not survive the ambiguous first dispatch: %q", texts)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("closure row = %s %q", status, receipt)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("ambiguous path patched the frozen card: %d", fx.patches.Load())
	}
	// The sent queued text row was never rewritten.
	if view := outboxPayloadText(t, ctx, h, fallbackKey); !containsRunes(view.Text, "已重新排队") ||
		containsRunes(view.Text, "任务已取消") {
		t.Fatalf("sent text row was rewritten: %q", view.Text)
	}
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 2 {
		t.Fatalf("re-poll duplicated: %d", len(fx.texts()))
	}
}

// TestRefusedAnchorFoldedClosureSurvivesAmbiguousSend pins the other half of
// ordering 3: the refresh folded the closure into the initial text before an
// ambiguous send (the text may have landed while the receipt was lost), so
// the closure must NOT stage a duplicate — no replay, and the one text that
// eventually lands carries it exactly once.
func TestRefusedAnchorFoldedClosureSurvivesAmbiguousSend(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	fx.failNextCardReply.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	h.pollOutbox(t, ctx)
	cancelKey := queueExecutionClosureRow(t, ctx, h, key, "cancelled", "任务已取消", 13, false)
	// First dispatch: the refresh folds the closure, the attempt stamps, and
	// the text send answers 500 after Feishu processed it — an ambiguous
	// transmission of a text that already carries the cancellation.
	fx.failNextTextReply.Store(true)
	h.pollOutbox(t, ctx)
	if fx.textReplies.Load() != 0 {
		t.Fatalf("ambiguous attempt recorded a delivery: %d", fx.textReplies.Load())
	}
	staged, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key)
	if err != nil || staged.Status != store.OutboxPending || staged.FirstAttemptAt.IsZero() {
		t.Fatalf("ambiguous attempt = %+v, %v", staged, err)
	}
	if view := outboxPayloadText(t, ctx, h, store.ExecutionFallbackKeyPrefix+key); !containsRunes(view.Text, "任务已取消") {
		t.Fatalf("refresh did not fold the closure before the attempt: %q", view.Text)
	}
	// The closure's own dispatch in this poll saw the pending initial
	// fallback and waited: no decision against a pending row, no second
	// identity, no duplicate below the eventual send.
	if status, _, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxPending {
		t.Fatalf("closure decided against a pending fallback = %s", status)
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); !isNotFoundTest(err) {
		t.Fatalf("folded closure staged a duplicate row while waiting: %v", err)
	}
	// The retry delivers the same folded text exactly once, and the closure
	// — dispatched after the resolved receipt in that poll — decides folded:
	// silent, one message.
	h.pollOutbox(t, ctx)
	texts := fx.texts()
	if len(texts) != 1 || !containsRunes(texts[0], "已收到你的答复") || !containsRunes(texts[0], "任务已取消") {
		t.Fatalf("retried send lost the folded closure or duplicated: %q", texts)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("folded closure row = %s %q", status, receipt)
	}
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 1 || fx.patches.Load() != 0 {
		t.Fatalf("re-poll replayed the closure: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
}

// TestRefusedAnchorOlderClosureDefersToNewer pins supersession: two
// terminal rows queued after the initial dispatch — the older cancellation
// stays silent so the outdated status never lands below the newer merge,
// which appears exactly once.
func TestRefusedAnchorOlderClosureDefersToNewer(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	anchor := refusedReplyAnchorWithQueuedText(t, ctx, h, fx)
	cancelKey := queueExecutionClosureRow(t, ctx, h, anchor, "cancelled", "任务已取消", 13, false)
	mergedKey := queueExecutionClosureRow(t, ctx, h, anchor, "merged", "已合并交付", 14, false)

	// Poll 1 decides fold/supersede/stage; poll 2 delivers the derived row.
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	texts := fx.texts()
	if len(texts) != 2 || !containsRunes(texts[1], "已合并交付") || containsRunes(texts[1], "任务已取消") {
		t.Fatalf("older closure landed below the newer one: %q", texts)
	}
	if containsRunes(strings.Join(texts, "\n"), "任务已取消") {
		t.Fatalf("superseded cancellation still visible: %q", texts)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("superseded closure row = %s %q", status, receipt)
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); !isNotFoundTest(err) {
		t.Fatalf("superseded closure staged a row: %v", err)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, mergedKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("newest closure row = %s %q", status, receipt)
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+mergedKey); err != nil {
		t.Fatalf("newest closure derived row missing: %v", err)
	}
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 2 || fx.patches.Load() != 0 {
		t.Fatalf("re-poll duplicated: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
}

// TestStrandedClosureWithoutRefusalProofStaysSilent pins the proof boundary:
// an execution anchor sent without a receipt is never proof of a refusal on
// its own — without the durable refusal fallback row a closure keeps the
// ordinary silent-completion contract (no text, no derived row).
func TestStrandedClosureWithoutRefusalProofStaysSilent(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	// Simulate a legacy anchor recorded sent without a receipt (no fallback
	// row exists): a missing message id alone never proves a refusal.
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE outbox SET message_id='' WHERE key=?", timelineCardAnchor)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	item, err := h.db.OutboxItem(ctx, timelineCardAnchor)
	if err != nil || item.Status != store.OutboxSent || item.MessageID != "" {
		t.Fatalf("bare anchor = %+v %v", item, err)
	}
	cancelKey := queueExecutionClosureRow(t, ctx, h, timelineCardAnchor, "cancelled", "任务已取消", 13, false)
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("closure without proof = %s %q, want the silent contract", status, receipt)
	}
	if fx.textReplies.Load() != 0 || fx.patches.Load() != 0 {
		t.Fatalf("closure without proof wrote: text=%d PATCH=%d", fx.textReplies.Load(), fx.patches.Load())
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); !isNotFoundTest(err) {
		t.Fatalf("closure without proof staged a row: %v", err)
	}
}

// TestRefusedAnchorForeignTaskClosureStaysSilent pins the task scope: a
// closure row naming a different task than the refused chain never folds or
// stages against that anchor's refusal proof.
func TestRefusedAnchorForeignTaskClosureStaysSilent(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	anchor := refusedReplyAnchorWithQueuedText(t, ctx, h, fx)
	key := fmt.Sprintf("%s/update/state/cancelled/13", anchor)
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "other-task",
		Text:       "任务已取消",
		IntakeCard: &store.IntakeCard{Anchor: anchor, CardOnly: true, Phase: "cancelled", Finished: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, key); status != store.OutboxSent || receipt != "" {
		t.Fatalf("foreign-task closure = %s %q, want silent completion", status, receipt)
	}
	if len(fx.texts()) != 1 || fx.patches.Load() != 0 {
		t.Fatalf("foreign-task closure wrote: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key); !isNotFoundTest(err) {
		t.Fatalf("foreign-task closure staged a row: %v", err)
	}
}

// TestRefusedFallbackRefreshKeepsRenderedTextSingle is the durable F4
// closure (issue #417 review): with no newer lifecycle snapshot, the first
// dispatch reuses the staged text unchanged — the queued acknowledgement and
// the accepted reply each occur exactly once, and the retry sends the same
// text again, never a re-rendered duplicate.
func TestRefusedFallbackRefreshKeepsRenderedTextSingle(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	fx.failNextCardReply.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	texts := fx.texts()
	if len(texts) != 1 {
		t.Fatalf("queued fallback sends = %d, want one", len(texts))
	}
	if ack, reply := strings.Count(texts[0], "已收到你的答复"), strings.Count(texts[0], "收到回复（飞书）：用方案A"); ack != 1 || reply != 1 {
		t.Fatalf("want one acknowledgement and one reply, got %d and %d: %q", ack, reply, texts[0])
	}
	// The immutable payload never re-renders on later attempts.
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 1 || fx.patches.Load() != 0 {
		t.Fatalf("retry duplicated: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
	if view := outboxPayloadText(t, ctx, h, store.ExecutionFallbackKeyPrefix+key); strings.Count(view.Text, "已收到你的答复") != 1 {
		t.Fatalf("staged payload was re-rendered: %q", view.Text)
	}
}

// TestSSECancellationAfterRefusedQueuedTextReachesBottom drives the whole
// loop end to end: the daemon SSE cancelled event arrives after the refused
// reply card's queued text was already delivered. The cancellation surfaces
// exactly once at the bottom with no old-card PATCH, and redelivery keeps
// one closure.
func TestSSECancellationAfterRefusedQueuedTextReachesBottom(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	const issue = testRepo + "#7"
	const anchor = "execution-card:" + issue
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: issue, Bot: testBotName, ChatID: testChatID, TaskID: testTaskID, DaemonNodeID: testNodeID,
	}, store.Outbox{Key: "test:root:review-417-durable"}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, "test:root:review-417-durable", "om_root1"); err != nil {
		t.Fatal(err)
	}
	if err := h.db.RecordNotification(ctx, issue, "needs_input", 5, store.Outbox{}); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: testTaskID,
		IntakeCard: &store.IntakeCard{Anchor: anchor, Phase: "needs_input", Finished: true, WaitingForInput: true, CardOnly: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: anchor, IssueKey: issue, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	nodeCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- h.app.Bridge.RunNode(nodeCtx, h.app.Nodes[testNodeID]) }()
	defer func() { cancel(); <-done }()
	send := func(id string, event daemonclient.TaskUpdated) {
		t.Helper()
		h.daemon.sendTaskUpdated(t, id, event)
		waitFor(t, "review event cursor "+id, func() bool {
			cursor, err := h.db.Cursor(ctx, testNodeID)
			return err == nil && cursor == id
		})
	}
	at := time.Now()
	event := daemonclient.TaskUpdated{Task: daemonclient.Task{
		ID: testTaskID, IssueKey: issue, Repo: testRepo, IssueNumber: 7, Title: "取消排队任务",
		State: "queued", Revision: 12, CreatedAt: at, UpdatedAt: at,
	}, HumanReply: &daemonclient.HumanReply{Source: "feishu", Summary: "用方案A"}}
	send("11", event)
	fx.failNextCardReply.Store(true)
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	prior := fx.texts()
	if len(prior) != 1 || !strings.Contains(prior[0], "已重新排队") {
		t.Fatalf("expected one visible queued status after refusal, got %q", prior)
	}
	roundAnchor := ""
	latest, err := h.db.LatestExecutionCardProgress(ctx, anchor)
	if err == nil && strings.Contains(latest.Key, "/resume/") {
		roundAnchor = latest.Key
	}
	if roundAnchor == "" {
		t.Fatalf("refused round anchor missing: %s (%v)", latest.Key, err)
	}
	fallbackKey := store.ExecutionFallbackKeyPrefix + roundAnchor
	fallbackBefore := outboxPayloadText(t, ctx, h, fallbackKey)

	event.HumanReply = nil
	event.State, event.Revision = "cancelled", 13
	send("12", event)
	projected, err := h.db.LatestExecutionCardProgress(ctx, anchor)
	if err != nil || !strings.Contains(projected.Key, "/update/state/cancelled/13") {
		t.Fatalf("expected cancellation projection: %s %v", projected.Key, err)
	}
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	status, receipt, _ := execCardRowState(t, ctx, h, projected.Key)
	if fx.patches.Load() != 0 {
		t.Fatalf("old card was patched %d times", fx.patches.Load())
	}
	texts := fx.texts()
	if len(texts) != 2 || !strings.Contains(texts[1], "任务已取消") {
		t.Fatalf("cancellation did not reach the bottom once: row=%s/%q texts=%d %q",
			status, receipt, len(texts), texts)
	}
	if containsRunes(strings.Join(texts[:len(texts)-1], "\n"), "任务已取消") {
		t.Fatalf("cancellation surfaced more than once: %q", texts)
	}
	if status != store.OutboxSent || receipt != "" {
		t.Fatalf("cancellation row = %s %q, want sent without a receipt", status, receipt)
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+projected.Key); err != nil {
		t.Fatalf("durable closure row missing: %v", err)
	}
	fallbackAfter := outboxPayloadText(t, ctx, h, fallbackKey)
	if fallbackAfter.Text != fallbackBefore.Text {
		t.Fatalf("sent text row was rewritten: %q → %q", fallbackBefore.Text, fallbackAfter.Text)
	}
	// Redelivery/re-poll keeps exactly one closure.
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 2 || fx.patches.Load() != 0 {
		t.Fatalf("redelivery duplicated: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
}

// TestRefusedAnchorClosureConversionFailureStaysPending pins the safe
// failure/contention path (issue #417 review F3): a persistence failure
// inside the conversion transaction aborts it whole — the derived row rolls
// back, the stranded row stays pending without a fabricated receipt, the
// bounded redacted persist cause is logged without driver or trigger text,
// and the next poll's deterministic insert-or-hit retry delivers the
// closure exactly once.
func TestRefusedAnchorClosureConversionFailureStaysPending(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	anchor := refusedReplyAnchorWithQueuedText(t, ctx, h, fx)
	cancelKey := queueExecutionClosureRow(t, ctx, h, anchor, "cancelled", "任务已取消", 13, false)
	// The fault fires exactly on the conversion's disposition of the
	// stranded row (status → sent), aborting the whole transaction.
	dropFault := execCardStoreFault(t, h, "NEW.status = 'sent' AND NEW.key = '"+cancelKey+"'")
	h.pollOutbox(t, ctx)
	dropFault()

	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxPending || receipt != "" {
		t.Fatalf("failed conversion row = %s %q, want pending without a receipt", status, receipt)
	}
	if fx.textReplies.Load() != 1 {
		t.Fatalf("failed conversion changed the visible sends: %d, want only the earlier queued text", fx.textReplies.Load())
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); !isNotFoundTest(err) {
		t.Fatalf("failed conversion left a derived row: %v", err)
	}
	logs := fx.logs.String()
	if !strings.Contains(logs, "execution closure bottom text not staged; row stays pending") ||
		!strings.Contains(logs, "persist_cause=\"constraint violation\"") ||
		strings.Contains(logs, execCardFaultMarker) {
		t.Fatalf("failure log lost the phase/bounded cause or leaked the trigger text: %q", logs)
	}

	// The deterministic retry delivers the closure exactly once.
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	texts := fx.texts()
	if len(texts) != 2 || !containsRunes(texts[0], "已重新排队") || !containsRunes(texts[1], "任务已取消") {
		t.Fatalf("retry after the failed conversion delivered wrong: %q", texts)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("retried closure row = %s %q", status, receipt)
	}
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 2 || fx.patches.Load() != 0 {
		t.Fatalf("re-poll duplicated: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
}

// ageOutboxAttempt stamps (or re-stamps) one pending row's first attempt
// instant, simulating a dispatch that began at the given age.
func ageOutboxAttempt(t *testing.T, ctx context.Context, h *harness, key string, age time.Duration) {
	t.Helper()
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE outbox SET first_attempt_at=? WHERE key=? AND status=?",
			time.Now().Add(-age).UnixMilli(), key, store.OutboxPending)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRefusedAnchorClosureWaitsThroughRepeatedQueuedSendFailures pins the
// delivery ordering (issue #417 review rework): the queued fallback text
// keeps failing ambiguously after dispatch began, so the closure must wait —
// the terminal can never be sent first with the older queued text landing
// below it on a later retry. When the queued text finally succeeds it lands
// first, and the closure stages below it, delivered exactly once.
func TestRefusedAnchorClosureWaitsThroughRepeatedQueuedSendFailures(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	fx.failNextCardReply.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	h.pollOutbox(t, ctx)
	// The dispatch began before the closure existed: the text is immutable
	// and carries only the queued claim.
	ageOutboxAttempt(t, ctx, h, store.ExecutionFallbackKeyPrefix+key, time.Second)
	cancelKey := queueExecutionClosureRow(t, ctx, h, key, "cancelled", "任务已取消", 13, false)

	// Two ambiguous send failures in a row: the closure waits, nothing
	// stages, nothing lands.
	for poll := 2; poll <= 3; poll++ {
		fx.failNextTextReply.Store(true)
		h.pollOutbox(t, ctx)
		if len(fx.texts()) != 0 {
			t.Fatalf("poll %d delivered during the outage: %q", poll, fx.texts())
		}
		if status, _, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxPending {
			t.Fatalf("poll %d decided the closure against a pending fallback = %s", poll, status)
		}
		if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); !isNotFoundTest(err) {
			t.Fatalf("poll %d staged the terminal during the outage: %v", poll, err)
		}
	}

	// The queued text succeeds: it lands first (sent receipt), and only then
	// does the closure — dispatched after it in the same sequential poll —
	// stage below the resolved receipt, never the other way around.
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, store.ExecutionFallbackKeyPrefix+key); status != store.OutboxSent || receipt == "" {
		t.Fatalf("queued fallback = %s %q, want sent with a receipt", status, receipt)
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); err != nil {
		t.Fatalf("closure did not stage against the resolved receipt: %v", err)
	}

	// Poll: the derived terminal delivers exactly once, below the claim.
	h.pollOutbox(t, ctx)
	texts := fx.texts()
	if len(texts) != 2 || !containsRunes(texts[0], "已重新排队") || !containsRunes(texts[1], "任务已取消") {
		t.Fatalf("terminal did not land once below the queued claim: %q", texts)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("closure row = %s %q, want sent without a receipt", status, receipt)
	}
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 2 || fx.patches.Load() != 0 {
		t.Fatalf("re-poll duplicated: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
}

// TestRefusedAnchorClosureDeliversAfterStaleRefreshSend pins the pending-is-
// not-proof hole (issue #417 review rework): the first-dispatch refresh
// cannot persist its fold (store fault), so the initial fallback sends its
// stale staged text. The closure never trusted that pending state: it
// decides against the sent receipt and stages its own durable terminal,
// delivered exactly once.
func TestRefusedAnchorClosureDeliversAfterStaleRefreshSend(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueTimelineAnchor(t, ctx, h)
	key := timelineCardAnchor + "/resume/2"
	fx.failNextCardReply.Store(true)
	queueReplyCardRow(t, ctx, h, key, key, "queued")
	h.pollOutbox(t, ctx)
	cancelKey := queueExecutionClosureRow(t, ctx, h, key, "cancelled", "任务已取消", 13, false)

	// The fault fires exactly on the refresh's payload write of the initial
	// fallback row, so the fold cannot persist and the staged stale text
	// sends instead.
	fallbackKey := store.ExecutionFallbackKeyPrefix + key
	dropFault := execCardStoreFault(t, h,
		"NEW.key = '"+fallbackKey+"' AND CAST(NEW.payload AS TEXT) <> CAST(OLD.payload AS TEXT)")
	h.pollOutbox(t, ctx)
	dropFault()

	if status, receipt, _ := execCardRowState(t, ctx, h, fallbackKey); status != store.OutboxSent || receipt == "" {
		t.Fatalf("stale fallback = %s %q, want sent with a receipt", status, receipt)
	}
	if view := outboxPayloadText(t, ctx, h, fallbackKey); containsRunes(view.Text, "任务已取消") {
		t.Fatalf("refresh fold unexpectedly persisted: %q", view.Text)
	}
	texts := fx.texts()
	if len(texts) != 1 || !containsRunes(texts[0], "已重新排队") {
		t.Fatalf("stale first send wrong: %q", texts)
	}
	// The fallback resolved durably (sent receipt) before anything else was
	// decided: the closure staged against that receipt in the same
	// sequential poll.
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); err != nil {
		t.Fatalf("closure did not stage against the resolved receipt: %v", err)
	}

	// The closure decides against the sent receipt and stages; the terminal
	// delivers exactly once below the stale claim.
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	texts = fx.texts()
	if len(texts) != 2 || !containsRunes(texts[0], "已重新排队") || !containsRunes(texts[1], "任务已取消") {
		t.Fatalf("terminal did not land once below the stale claim: %q", texts)
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
		t.Fatalf("closure row = %s %q", status, receipt)
	}
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != 2 || fx.patches.Load() != 0 {
		t.Fatalf("re-poll duplicated: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
}

// TestRefusedAnchorClosureParkedFallbackDecisions pins the parked branch of
// the decision: a parked initial fallback is a durable disposition. A parked
// payload that already carries the identical terminal is a recoverable
// record and keeps the closure silent; a parked payload carrying only the
// older state stages the terminal under its separate key.
func TestRefusedAnchorClosureParkedFallbackDecisions(t *testing.T) {
	t.Run("folded parked record keeps the closure silent", func(t *testing.T) {
		fx := &execCardFixture{rejectNextReviewCreate: true}
		h := newExecCardHarness(t, fx)
		ctx := t.Context()
		queueTimelineAnchor(t, ctx, h)
		key := timelineCardAnchor + "/resume/2"
		fx.failNextCardReply.Store(true)
		queueReplyCardRow(t, ctx, h, key, key, "queued")
		h.pollOutbox(t, ctx)
		cancelKey := queueExecutionClosureRow(t, ctx, h, key, "cancelled", "任务已取消", 13, false)
		// First dispatch folds the closure, stamps the attempt, and the send
		// fails ambiguously.
		fx.failNextTextReply.Store(true)
		h.pollOutbox(t, ctx)
		if view := outboxPayloadText(t, ctx, h, store.ExecutionFallbackKeyPrefix+key); !containsRunes(view.Text, "任务已取消") {
			t.Fatalf("refresh did not fold the closure: %q", view.Text)
		}
		// Past the retry deadline the initial parks instead of retrying.
		ageOutboxAttempt(t, ctx, h, store.ExecutionFallbackKeyPrefix+key, 56*time.Minute)
		h.pollOutbox(t, ctx)
		parked, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key)
		if err != nil || parked.Status != store.OutboxParked {
			t.Fatalf("parked fallback = %+v, %v", parked, err)
		}
		// The parked identical terminal payload is the recoverable record:
		// the closure completes silently, nothing new lands.
		if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
			t.Fatalf("closure against parked terminal = %s %q, want silent completion", status, receipt)
		}
		if len(fx.texts()) != 0 {
			t.Fatalf("parked branch delivered: %q", fx.texts())
		}
		if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); !isNotFoundTest(err) {
			t.Fatalf("parked terminal duplicated under a second key: %v", err)
		}
		h.pollOutbox(t, ctx)
		if len(fx.texts()) != 0 || fx.patches.Load() != 0 {
			t.Fatalf("re-poll delivered or patched: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
		}
	})
	t.Run("old-state parked record stages the terminal", func(t *testing.T) {
		fx := &execCardFixture{rejectNextReviewCreate: true}
		h := newExecCardHarness(t, fx)
		ctx := t.Context()
		queueTimelineAnchor(t, ctx, h)
		key := timelineCardAnchor + "/resume/2"
		fx.failNextCardReply.Store(true)
		queueReplyCardRow(t, ctx, h, key, key, "queued")
		h.pollOutbox(t, ctx)
		// The dispatch began before the closure existed and never succeeded;
		// the payload carries only the queued claim.
		ageOutboxAttempt(t, ctx, h, store.ExecutionFallbackKeyPrefix+key, 56*time.Minute)
		cancelKey := queueExecutionClosureRow(t, ctx, h, key, "cancelled", "任务已取消", 13, false)
		h.pollOutbox(t, ctx)
		parked, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key)
		if err != nil || parked.Status != store.OutboxParked {
			t.Fatalf("parked fallback = %+v, %v", parked, err)
		}
		if view := outboxPayloadText(t, ctx, h, store.ExecutionFallbackKeyPrefix+key); containsRunes(view.Text, "任务已取消") {
			t.Fatalf("parked payload unexpectedly carries the terminal: %q", view.Text)
		}
		// The old-state parked record must not swallow the closure: the
		// terminal stages under its separate key and delivers once.
		if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+cancelKey); err != nil {
			t.Fatalf("terminal not staged against the old-state park: %v", err)
		}
		h.pollOutbox(t, ctx)
		texts := fx.texts()
		if len(texts) != 1 || !containsRunes(texts[0], "任务已取消") {
			t.Fatalf("terminal did not deliver once: %q", texts)
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, cancelKey); status != store.OutboxSent || receipt != "" {
			t.Fatalf("closure row = %s %q", status, receipt)
		}
		h.pollOutbox(t, ctx)
		if len(fx.texts()) != 1 || fx.patches.Load() != 0 {
			t.Fatalf("re-poll duplicated: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
		}
	})
}

// TestRefusedAnchorClosureOnForeignTopicStaysSilent pins the topic scope of
// the refusal proof: a closure row pointing at another effective topic than
// the refused chain keeps the ordinary silent completion — the derived text
// never lands on a foreign topic.
func TestRefusedAnchorClosureOnForeignTopicStaysSilent(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	anchor := refusedReplyAnchorWithQueuedText(t, ctx, h, fx)
	key := fmt.Sprintf("%s/update/state/cancelled/13", anchor)
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_other_root", ExecutionTaskID: "t1",
		Text:       "任务已取消",
		IntakeCard: &store.IntakeCard{Anchor: anchor, CardOnly: true, Phase: "cancelled", Finished: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_other_root", ThreadID: "om_other_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, key); status != store.OutboxSent || receipt != "" {
		t.Fatalf("foreign-topic closure = %s %q, want silent completion", status, receipt)
	}
	if len(fx.texts()) != 1 || fx.patches.Load() != 0 {
		t.Fatalf("foreign-topic closure wrote: texts=%d PATCH=%d", len(fx.texts()), fx.patches.Load())
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+key); !isNotFoundTest(err) {
		t.Fatalf("foreign-topic closure staged a row: %v", err)
	}
}

// Issue #417 review round 3 (F5): the cross-round fence for stranded
// refusal fallbacks. A newer resumed round of the same conversation —
// opened by the accepted reply or resumed work that ended the wait —
// orders above a refused round's stranded wait/closure, so neither the
// stage boundary nor any dispatch attempt (first send or retry) may land
// that obsolete wait below the newer round's card or refusal text. The
// fence reads durable round rows only (never heartbeats or checkpoints),
// keeps foreign tasks and foreign topics out of scope, and never rewrites
// a stable UUID or payload: a fenced row completes without a receipt, and
// a merely pending round keeps the staged text eligible so id order still
// delivers it first, chronologically.

// stageRefusedRound enqueues and delivers one queued reply-card round that
// Feishu definitively refuses: the round completes without a receipt and
// the durable refusal fallback row (the refused chain's proof) stays
// staged and pending.
func stageRefusedRound(t *testing.T, ctx context.Context, h *harness, fx *execCardFixture, round string) {
	t.Helper()
	queueReplyCardRow(t, ctx, h, round, round, "queued")
	fx.failNextCardReply.Store(true)
	h.pollOutbox(t, ctx)
	item, err := h.db.OutboxItem(ctx, round)
	if err != nil || item.Status != store.OutboxSent || item.MessageID != "" {
		t.Fatalf("refused round = %+v, %v; want sent without a receipt", item, err)
	}
	if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+round); err != nil {
		t.Fatalf("refusal fallback row missing: %v", err)
	}
}

// queueStrandedWaitRow enqueues one needs_input closure PATCH row on a
// refused round's dead card.
func queueStrandedWaitRow(t *testing.T, ctx context.Context, h *harness, round, key string) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1", Text: "等待补充信息",
		IntakeCard: &store.IntakeCard{Anchor: round, CardOnly: true, Phase: "needs_input", Finished: true, WaitingForInput: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

// queueNextRound enqueues the next resumed round create of firstAnchor,
// opened by an accepted reply. replyTask empty means a legacy row without
// task attribution.
func queueNextRound(t *testing.T, ctx context.Context, h *harness, firstAnchor string, round int, summary, replyTask string) string {
	t.Helper()
	key := fmt.Sprintf("%s/resume/%d", firstAnchor, round)
	steps := []store.ExecutionStep{{Text: "收到回复（飞书）：" + summary}}
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: replyTask,
		IntakeCard: &store.IntakeCard{Anchor: key, CardOnly: true, ReplyCard: true, Phase: "queued", ExecutionSteps: steps}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", ThreadID: "om_thread", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestStrandedWaitCrossRoundFence(t *testing.T) {
	const firstAnchor = timelineCardAnchor
	// newHarness replays the reviewer timeline deterministically: the
	// refused round's initial fallback text dispatches BEFORE the wait row
	// is enqueued, so the first-dispatch refresh has nothing to fold and
	// the wait strands on its own row.
	newHarness := func(t *testing.T) (*execCardFixture, *harness, context.Context, string) {
		t.Helper()
		fx := &execCardFixture{rejectNextReviewCreate: true}
		h := newExecCardHarness(t, fx)
		ctx := t.Context()
		round := firstAnchor + "/resume/2"
		stageRefusedRound(t, ctx, h, fx, round)
		h.pollOutbox(t, ctx) // initial refusal text sends; nothing to fold yet
		texts := fx.texts()
		if len(texts) != 1 || !strings.Contains(texts[0], "已重新排队") || !strings.Contains(texts[0], "用方案A") {
			t.Fatalf("initial refusal text changed: %q", texts)
		}
		waitKey := round + "/update/state/needs_input/13"
		queueStrandedWaitRow(t, ctx, h, round, waitKey)
		return fx, h, ctx, waitKey
	}
	t.Run("pending round preserves the staged wait, dispatch fenced once the card resolves", func(t *testing.T) {
		fx, h, ctx, waitKey := newHarness(t)
		round2 := queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "t1")
		// One poll resolves the batch: a merely pending round never erases
		// the still-current wait (the closure stages durably), then the
		// round card lands with the newest answer.
		h.pollOutbox(t, ctx)
		derived := store.ExecutionFallbackKeyPrefix + waitKey
		if staged, err := h.db.OutboxItem(ctx, derived); err != nil || staged.Status != store.OutboxPending {
			t.Fatalf("derived wait row = %+v, %v; want durably staged while the round is pending", staged, err)
		}
		h.pollOutbox(t, ctx)
		if status, receipt, _ := execCardRowState(t, ctx, h, round2); status != store.OutboxSent || receipt == "" {
			t.Fatalf("new round card did not land: %s/%q", status, receipt)
		}
		if !strings.Contains(fx.createdCard(), "改用方案B") {
			t.Fatalf("new card lost the latest answer: %q", fx.createdCard())
		}
		// The next dispatch sees the confirmed receipt and resolves the
		// staged text without sending: the obsolete wait never lands below
		// the newer round.
		h.pollOutbox(t, ctx)
		if strings.Contains(strings.Join(fx.texts(), "\n"), "等待补充信息") {
			t.Fatalf("obsolete wait text delivered: %q", fx.texts())
		}
		if status, receipt, marker := execCardRowState(t, ctx, h, waitKey); status != store.OutboxSent || receipt != "" || marker != "" {
			t.Fatalf("staged-over wait row = %s/%q/%q; want silent sent", status, receipt, marker)
		}
		if resolved, err := h.db.OutboxItem(ctx, derived); err != nil || resolved.Status != store.OutboxSent || resolved.MessageID != "" {
			t.Fatalf("fenced derived row = %+v, %v; want resolved without a receipt", resolved, err)
		}
		if fx.patches.Load() != 0 {
			t.Fatalf("frozen card patched %d times", fx.patches.Load())
		}
	})
	t.Run("sent-empty newer round without replacement is not evidence", func(t *testing.T) {
		fx, h, ctx, _ := newHarness(t)
		// A plain progress create refused into the silent contract completes
		// sent without a receipt and without any text conversion: nothing
		// visible or recoverable exists above, so it must not fence.
		h.pollOutbox(t, ctx) // stages the derived wait text
		emptyRound := queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "t1")
		if err := h.db.CompleteOutbox(ctx, emptyRound, ""); err != nil {
			t.Fatal(err)
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, emptyRound); status != store.OutboxSent || receipt != "" {
			t.Fatalf("empty round row = %s/%q; want sent without a receipt", status, receipt)
		}
		h.pollOutbox(t, ctx)
		texts := fx.texts()
		if len(texts) != 2 || !strings.Contains(texts[1], "等待补充信息") {
			t.Fatalf("wait coalesced against a sent-empty round with no replacement: %q", texts)
		}
	})
	t.Run("sent-empty round at stage keeps the closure staged and deliverable", func(t *testing.T) {
		fx, h, ctx, waitKey := newHarness(t)
		// The newer create definitively failed before the closure decided:
		// nothing visible or recoverable exists, so the wait must not be
		// erased and must keep its recovery path.
		emptyRound := queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "t1")
		if err := h.db.CompleteOutbox(ctx, emptyRound, ""); err != nil {
			t.Fatal(err)
		}
		h.pollOutbox(t, ctx)
		derived := store.ExecutionFallbackKeyPrefix + waitKey
		if staged, err := h.db.OutboxItem(ctx, derived); err != nil || staged.Status != store.OutboxPending {
			t.Fatalf("closure erased by a sent-empty round: %+v %v", staged, err)
		}
		h.pollOutbox(t, ctx)
		texts := fx.texts()
		if len(texts) != 2 || !strings.Contains(texts[1], "等待补充信息") {
			t.Fatalf("still-current wait lost its bottom text after a failed newer create: %q", texts)
		}
	})
	t.Run("refused newer round with matched replacement supersedes at stage", func(t *testing.T) {
		// The newer create was definitively refused and its own durable
		// fallback row took responsibility for the newer state: the older
		// closure silently yields, and the replacement still delivers.
		fx := &execCardFixture{rejectNextReviewCreate: true}
		h := newExecCardHarness(t, fx)
		ctx := t.Context()
		round1 := firstAnchor + "/resume/2"
		stageRefusedRound(t, ctx, h, fx, round1)
		h.pollOutbox(t, ctx) // initial refusal text sends
		round2 := round2Key(firstAnchor, 5)
		round2Payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
			IntakeCard: &store.IntakeCard{Anchor: round2, CardOnly: true, ReplyCard: true, Phase: "queued",
				ExecutionSteps: []store.ExecutionStep{{Text: "收到回复（飞书）：改用方案B"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: round2, Bot: testBotName, ChatID: testChatID,
			RootMessageID: "om_root1", ThreadID: "om_thread", Payload: round2Payload}); err != nil {
			t.Fatal(err)
		}
		fx.rejectNextReviewCreate = true // re-arm the one-shot definite refusal
		fx.failNextCardReply.Store(true)
		h.pollOutbox(t, ctx) // round2 is definitively refused and durably converted
		waitKey := round1 + "/update/state/needs_input/13"
		queueStrandedWaitRow(t, ctx, h, round1, waitKey)
		h.pollOutbox(t, ctx) // closure decision: qualifying replacement supersedes
		if status, receipt, marker := execCardRowState(t, ctx, h, waitKey); status != store.OutboxSent || receipt != "" || marker != "" {
			t.Fatalf("superseded closure row = %s/%q/%q; want silent sent", status, receipt, marker)
		}
		if _, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+waitKey); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("superseded closure staged a derived row: %v", err)
		}
		h.pollOutbox(t, ctx) // the newer round's replacement delivers its state
		texts := fx.texts()
		if len(texts) < 2 || !strings.Contains(texts[len(texts)-1], "改用方案B") {
			t.Fatalf("newer round replacement lost the newest state: %q", texts)
		}
	})
	t.Run("anchor probe failure keeps the text pending unsent", func(t *testing.T) {
		fx := &execCardFixture{rejectNextReviewCreate: true}
		h := newExecCardHarness(t, fx)
		ctx := t.Context()
		// A legacy staged row whose archived anchor row does not exist:
		// the fence cannot decide and must not release the send.
		legacyPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
			Text: "等待补充信息", ArchivedExecutionCard: &store.IntakeCard{
				Anchor: firstAnchor + "/resume/99", CardOnly: true, Phase: "needs_input", Finished: true, WaitingForInput: true}})
		if err != nil {
			t.Fatal(err)
		}
		derived := store.ExecutionFallbackKeyPrefix + firstAnchor + "/resume/99/update/state/needs_input/13"
		if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: derived, Bot: testBotName, ChatID: testChatID,
			RootMessageID: "om_root1", ThreadID: "om_thread", Payload: legacyPayload}); err != nil {
			t.Fatal(err)
		}
		h.pollOutbox(t, ctx)
		h.pollOutbox(t, ctx)
		if strings.Contains(strings.Join(fx.texts(), "\n"), "等待补充信息") {
			t.Fatalf("undecidable fence released the send: %q", fx.texts())
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, derived); status != store.OutboxPending || receipt != "" {
			t.Fatalf("undecidable row = %s/%q; want pending unsent", status, receipt)
		}
		logs := fx.logs.String()
		if !strings.Contains(logs, "execution fallback cross-round fence read failed; row stays pending unsent") {
			t.Fatalf("undecidable fence lost its bounded log line: %q", logs)
		}
	})
	t.Run("staged text still delivers first while the round is pending", func(t *testing.T) {
		fx, h, ctx, waitKey := newHarness(t)
		h.pollOutbox(t, ctx) // the wait stages (no round exists yet)
		derived := store.ExecutionFallbackKeyPrefix + waitKey
		if item, err := h.db.OutboxItem(ctx, derived); err != nil || item.Status != store.OutboxPending {
			t.Fatalf("derived wait text row = %+v, %v; want pending", item, err)
		}
		round2 := queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "t1")
		// Id order dispatches the staged text first: the round is still
		// pending, so the text lands above the round card, chronologically.
		h.pollOutbox(t, ctx)
		texts := fx.texts()
		if len(texts) != 2 || !strings.Contains(texts[1], "等待补充信息") {
			t.Fatalf("staged wait text did not deliver before the pending round: %q", texts)
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, derived); status != store.OutboxSent || receipt == "" {
			t.Fatalf("wait text row = %s/%q; want delivered", status, receipt)
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, round2); status != store.OutboxSent || receipt == "" {
			t.Fatalf("new round card did not land: %s/%q", status, receipt)
		}
		if fx.patches.Load() != 0 {
			t.Fatalf("frozen card patched %d times", fx.patches.Load())
		}
	})
	t.Run("older confirmed round still fences despite a newer pending round", func(t *testing.T) {
		// Round B was confirmed delivered, then round C was merely enqueued:
		// C carries no superseding evidence yet, so it must not mask B — the
		// staged text still fences against B's receipt.
		fx := &execCardFixture{rejectNextReviewCreate: true}
		h := newExecCardHarness(t, fx)
		ctx := t.Context()
		roundQ := firstAnchor + "/resume/2"
		stageRefusedRound(t, ctx, h, fx, roundQ)
		h.pollOutbox(t, ctx) // initial refusal text sends
		roundB := queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "t1")
		h.pollOutbox(t, ctx) // B's card resolves above with a receipt
		if status, receipt, _ := execCardRowState(t, ctx, h, roundB); status != store.OutboxSent || receipt == "" {
			t.Fatalf("round B card did not land: %s/%q", status, receipt)
		}
		queueNextRound(t, ctx, h, firstAnchor, 8, "再改方案C", "t1") // C stays pending
		legacyPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
			Text: "等待补充信息", ArchivedExecutionCard: &store.IntakeCard{
				Anchor: roundQ, CardOnly: true, Phase: "needs_input", Finished: true, WaitingForInput: true}})
		if err != nil {
			t.Fatal(err)
		}
		derived := store.ExecutionFallbackKeyPrefix + roundQ + "/update/state/needs_input/13"
		if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: derived, Bot: testBotName, ChatID: testChatID,
			RootMessageID: "om_root1", ThreadID: "om_thread", Payload: legacyPayload}); err != nil {
			t.Fatal(err)
		}
		texts := fx.texts()
		h.pollOutbox(t, ctx)
		h.pollOutbox(t, ctx)
		if len(fx.texts()) != len(texts) {
			t.Fatalf("wait text landed below the confirmed round: %q", fx.texts())
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, derived); status != store.OutboxSent || receipt != "" {
			t.Fatalf("fenced row = %s/%q; want resolved without a receipt", status, receipt)
		}
		if fx.patches.Load() != 0 {
			t.Fatalf("frozen card patched %d times", fx.patches.Load())
		}
	})
	t.Run("legacy staged text fenced once the round resolved above", func(t *testing.T) {
		// A row staged by an older binary (or staged before any round row
		// existed and kept pending by an outage) must not send below a
		// round that has since resolved: the dispatch fence suppresses it.
		fx := &execCardFixture{rejectNextReviewCreate: true}
		h := newExecCardHarness(t, fx)
		ctx := t.Context()
		round := firstAnchor + "/resume/2"
		stageRefusedRound(t, ctx, h, fx, round)
		h.pollOutbox(t, ctx) // initial refusal text sends
		round2 := queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "t1")
		h.pollOutbox(t, ctx) // the round card resolves above
		if status, receipt, _ := execCardRowState(t, ctx, h, round2); status != store.OutboxSent || receipt == "" {
			t.Fatalf("new round card did not land: %s/%q", status, receipt)
		}
		// The legacy staged row, shaped exactly as the closure conversion
		// persists it.
		waitKey := round + "/update/state/needs_input/13"
		legacyPayload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: "t1",
			Text: "等待补充信息", ArchivedExecutionCard: &store.IntakeCard{
				Anchor: round, CardOnly: true, Phase: "needs_input", Finished: true, WaitingForInput: true}})
		if err != nil {
			t.Fatal(err)
		}
		derived := store.ExecutionFallbackKeyPrefix + waitKey
		if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: derived, Bot: testBotName, ChatID: testChatID,
			RootMessageID: "om_root1", ThreadID: "om_thread", Payload: legacyPayload}); err != nil {
			t.Fatal(err)
		}
		texts := fx.texts()
		h.pollOutbox(t, ctx)
		h.pollOutbox(t, ctx)
		if len(fx.texts()) != len(texts) {
			t.Fatalf("legacy wait text landed below the newer round: %q", fx.texts())
		}
		if status, receipt, marker := execCardRowState(t, ctx, h, derived); status != store.OutboxSent || receipt != "" || marker != "" {
			t.Fatalf("fenced legacy row = %s/%q/%q; want resolved without a receipt", status, receipt, marker)
		}
		if fx.patches.Load() != 0 {
			t.Fatalf("frozen card patched %d times", fx.patches.Load())
		}
	})
	t.Run("retry fenced when the round delivers in the same batch", func(t *testing.T) {
		fx, h, ctx, waitKey := newHarness(t)
		h.pollOutbox(t, ctx) // stages the derived wait text
		derived := store.ExecutionFallbackKeyPrefix + waitKey
		round2 := queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "t1")
		fx.failNextTextReply.Store(true)
		h.pollOutbox(t, ctx) // text attempt fails; the round card lands in the same batch
		if item, err := h.db.OutboxItem(ctx, derived); err != nil || item.Status != store.OutboxPending {
			t.Fatalf("failed text attempt = %+v, %v; want pending", item, err)
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, round2); status != store.OutboxSent || receipt == "" {
			t.Fatalf("new round card did not land: %s/%q", status, receipt)
		}
		texts := fx.texts()
		h.pollOutbox(t, ctx) // the retry must not land below the delivered card
		h.pollOutbox(t, ctx)
		if len(fx.texts()) != len(texts) {
			t.Fatalf("obsolete wait retry landed below the newer round: %q", fx.texts())
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, derived); status != store.OutboxSent || receipt != "" {
			t.Fatalf("fenced retry = %s/%q; want resolved without a receipt", status, receipt)
		}
		if fx.patches.Load() != 0 {
			t.Fatalf("frozen card patched %d times", fx.patches.Load())
		}
	})
	t.Run("still-current wait stages and lands without a newer round", func(t *testing.T) {
		fx, h, ctx, waitKey := newHarness(t)
		h.pollOutbox(t, ctx) // stages the derived wait text
		h.pollOutbox(t, ctx) // the wait text lands at the topic bottom
		texts := fx.texts()
		if len(texts) != 2 || !strings.Contains(texts[1], "等待补充信息") {
			t.Fatalf("still-current wait lost its bottom text: %q", texts)
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, store.ExecutionFallbackKeyPrefix+waitKey); status != store.OutboxSent || receipt == "" {
			t.Fatalf("wait text row = %s/%q; want delivered", status, receipt)
		}
	})
	t.Run("foreign-task round is not ordering evidence", func(t *testing.T) {
		fx, h, ctx, waitKey := newHarness(t)
		h.pollOutbox(t, ctx) // stages the derived wait text
		round2 := queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "other-task")
		fx.failNextTextReply.Store(true)
		h.pollOutbox(t, ctx) // text attempt fails; the foreign task's card lands
		if status, receipt, _ := execCardRowState(t, ctx, h, round2); status != store.OutboxSent || receipt == "" {
			t.Fatalf("foreign-task round card did not land: %s/%q", status, receipt)
		}
		h.pollOutbox(t, ctx) // the retry fences, skips the foreign round, and delivers
		texts := fx.texts()
		if len(texts) != 2 || !strings.Contains(texts[1], "等待补充信息") {
			t.Fatalf("still-current wait coalesced against a foreign task: %q", texts)
		}
		if status, receipt, _ := execCardRowState(t, ctx, h, store.ExecutionFallbackKeyPrefix+waitKey); status != store.OutboxSent || receipt == "" {
			t.Fatalf("wait text row = %s/%q; want delivered", status, receipt)
		}
		if fx.patches.Load() != 0 {
			t.Fatalf("frozen card patched %d times", fx.patches.Load())
		}
	})
}

// TestConsoleReplyRoundFencesStrandedWait is the end-to-end regression for
// the reviewer reproduction (issue #417 review round 3, F5): the real
// Bridge SSE loop and outbound loop deliver an old closed needs_input card
// refusal fallback, refuse the next queued reply card once with HTTP 400,
// deliver its queued fallback, project running, then needs_input, and
// finally enqueue a new resumed round on a web_console human reply while
// the waiting projection is still undelivered. The stranded wait must
// never land below the new round's card: the fence resolves it at stage
// time (the pending round already orders above anything it could stage),
// the new card carries the latest console reply with a durable endpoint
// receipt, the frozen refused card is never PATCHed, and the original
// reply's acknowledgement stays deduplicated to exactly one text.
func TestConsoleReplyRoundFencesStrandedWait(t *testing.T) {
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	const issue = testRepo + "#7"
	const anchor = "execution-card:" + issue
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: issue, Bot: testBotName, ChatID: testChatID, TaskID: testTaskID, DaemonNodeID: testNodeID,
	}, store.Outbox{Key: "test:root:review-417"}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, "test:root:review-417", "om_root1"); err != nil {
		t.Fatal(err)
	}
	if err := h.db.RecordNotification(ctx, issue, "needs_input", 5, store.Outbox{}); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1", ExecutionTaskID: testTaskID,
		IntakeCard: &store.IntakeCard{Anchor: anchor, Phase: "needs_input", Finished: true, WaitingForInput: true, CardOnly: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: anchor, IssueKey: issue, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	nodeCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- h.app.Bridge.RunNode(nodeCtx, h.app.Nodes[testNodeID]) }()
	defer func() { cancel(); <-done }()
	send := func(id string, event daemonclient.TaskUpdated) {
		t.Helper()
		h.daemon.sendTaskUpdated(t, id, event)
		waitFor(t, "review event cursor "+id, func() bool {
			cursor, err := h.db.Cursor(ctx, testNodeID)
			return err == nil && cursor == id
		})
	}
	at := time.Now()
	event := daemonclient.TaskUpdated{Task: daemonclient.Task{
		ID: testTaskID, IssueKey: issue, Repo: testRepo, IssueNumber: 7, Title: "取消排队任务",
		State: "queued", Revision: 12, CreatedAt: at, UpdatedAt: at,
	}, HumanReply: &daemonclient.HumanReply{Source: "feishu", Summary: "用方案A"}}
	send("11", event)
	fx.failNextCardReply.Store(true)
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	prior := fx.texts()
	if len(prior) != 1 || !strings.Contains(prior[0], "已重新排队") {
		t.Fatalf("expected one visible queued status after refusal, got %q", prior)
	}
	if strings.Count(prior[0], "已收到你的答复") != 1 || strings.Count(prior[0], "收到回复（飞书）：用方案A") != 1 {
		t.Fatalf("original reply acknowledgement not deduplicated: %q", prior[0])
	}
	event.HumanReply = nil
	event.State, event.Revision = "running", 13
	send("12", event)
	h.pollOutbox(t, ctx)
	prior = fx.texts()
	event.State, event.Revision = "needs_input", 14
	consoleTask := event.Task
	consoleTask.State, consoleTask.Revision = "queued", 15
	h.daemon.setDetail(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(daemonclient.TaskDetail{Task: consoleTask})
	})
	send("13", event)
	waiting, err := h.db.LatestExecutionCardProgress(ctx, anchor)
	if err != nil || !strings.Contains(waiting.Key, "/update/state/needs_input/14") {
		t.Fatalf("wanted the new waiting projection: %s %v", waiting.Key, err)
	}
	event.State, event.Revision = "queued", 15
	event.HumanReply = &daemonclient.HumanReply{Source: "web_console", Summary: "改用方案B"}
	send("14", event)
	next, err := h.db.LatestExecutionCardProgress(ctx, anchor)
	if err != nil || next.ID <= waiting.ID || !strings.HasPrefix(next.Key, anchor+"/resume/") {
		t.Fatalf("wanted the next resumed round: %s %v", next.Key, err)
	}

	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, next.Key); status != store.OutboxSent || receipt == "" {
		t.Fatalf("new queued card did not land: %s/%q", status, receipt)
	}
	if !strings.Contains(fx.createdCard(), "改用方案B") {
		t.Fatalf("latest card lost the second answer")
	}
	if status, receipt, marker := execCardRowState(t, ctx, h, waiting.Key); status != store.OutboxSent || receipt != "" || marker != "" {
		t.Fatalf("stranded waiting row = %s/%q/%q; want resolved without a receipt or PATCH", status, receipt, marker)
	}
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != len(prior) {
		t.Fatalf("obsolete waiting text landed under the next round: texts=%q card POSTs=%d PATCH=%d", fx.texts(), fx.cardReplies.Load(), fx.patches.Load())
	}
	// The wait was durably staged while the round was still pending (it is
	// never erased on enqueue alone), then resolved without sending once
	// the round card's receipt proved the newer round orders above it.
	if staged, err := h.db.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+waiting.Key); err != nil ||
		staged.Status != store.OutboxSent || staged.MessageID != "" {
		t.Fatalf("fenced wait derived row = %+v, %v; want durably staged then resolved without a receipt", staged, err)
	}
	joined := strings.Join(fx.texts(), "\n")
	if strings.Contains(joined, "等待补充信息") {
		t.Fatalf("obsolete wait state visible in text: %q", fx.texts())
	}
	if strings.Count(joined, "已收到你的答复") != 1 || strings.Count(joined, "用方案A") != 1 {
		t.Fatalf("original reply acknowledgement duplicated: %q", fx.texts())
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("frozen card patched %d times", fx.patches.Load())
	}
	if latest, err := h.db.LatestExecutionCardProgress(ctx, anchor); err != nil || latest.Key != next.Key {
		t.Fatalf("timeline projection moved off the newest round: %s %v", latest.Key, err)
	}
}

// TestFencedWaitCompletionFailureStaysPendingUnsent pins the fence's own
// failure path (issue #417 review F5): when completing the fenced row
// fails, the row stays pending without a receipt, nothing is sent, the
// bounded redacted persist cause is logged with the fallback phase, and
// the next poll's deterministic re-fence resolves the row silently — the
// obsolete wait never lands below the newer round.
func TestFencedWaitCompletionFailureStaysPendingUnsent(t *testing.T) {
	const firstAnchor = timelineCardAnchor
	fx := &execCardFixture{rejectNextReviewCreate: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	round := firstAnchor + "/resume/2"
	stageRefusedRound(t, ctx, h, fx, round)
	h.pollOutbox(t, ctx) // initial refusal text sends
	waitKey := round + "/update/state/needs_input/13"
	queueStrandedWaitRow(t, ctx, h, round, waitKey)
	h.pollOutbox(t, ctx) // stages the derived wait text
	derived := store.ExecutionFallbackKeyPrefix + waitKey
	queueNextRound(t, ctx, h, firstAnchor, 5, "改用方案B", "t1")
	round2 := round2Key(firstAnchor, 5)
	fx.failNextTextReply.Store(true)
	h.pollOutbox(t, ctx) // text attempt fails; the round card resolves above
	if status, receipt, _ := execCardRowState(t, ctx, h, round2); status != store.OutboxSent || receipt == "" {
		t.Fatalf("new round card did not land: %s/%q", status, receipt)
	}
	// The fault fires exactly on the fence's disposition of the derived row.
	dropFault := execCardStoreFault(t, h, "NEW.status = 'sent' AND NEW.key = '"+derived+"'")
	texts := fx.texts()
	h.pollOutbox(t, ctx)
	dropFault()
	if len(fx.texts()) != len(texts) {
		t.Fatalf("fenced text was sent despite the failed completion: %q", fx.texts())
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, derived); status != store.OutboxPending || receipt != "" {
		t.Fatalf("failed fence row = %s %q, want pending without a receipt", status, receipt)
	}
	logs := fx.logs.String()
	if !strings.Contains(logs, "execution fallback cross-round fence completion failed; row stays pending unsent") ||
		!strings.Contains(logs, "phase=execution:fallback-text") ||
		!strings.Contains(logs, `persist_cause="constraint violation"`) ||
		strings.Contains(logs, execCardFaultMarker) {
		t.Fatalf("failure log lost the phase/bounded cause or leaked the trigger text: %q", logs)
	}
	// The next poll re-fences deterministically and resolves without sending.
	h.pollOutbox(t, ctx)
	if len(fx.texts()) != len(texts) {
		t.Fatalf("re-fence sent the obsolete wait: %q", fx.texts())
	}
	if status, receipt, _ := execCardRowState(t, ctx, h, derived); status != store.OutboxSent || receipt != "" {
		t.Fatalf("re-fenced row = %s %q, want resolved without a receipt", status, receipt)
	}
	if fx.patches.Load() != 0 {
		t.Fatalf("frozen card patched %d times", fx.patches.Load())
	}
}

// round2Key rebuilds a resumed-round create key for assertions.
func round2Key(firstAnchor string, round int) string {
	return fmt.Sprintf("%s/resume/%d", firstAnchor, round)
}
