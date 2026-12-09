package app

// Issue #417 app-loop tests: the monotonic execution-card timeline. A newer
// visible topic message below the card stops open progress rows from
// PATCHing the covered card (they complete without the optional write and
// wait for eligible progress), while covered final and accepted-reply rows
// are replaced atomically with idempotent bottom-card creates so the status
// and the reply stay visible without depending on another event; closures
// with the card still at bottom keep patching in place, and the failure
// paths — a refused reply-card create and an uncertain PATCH on the new
// anchor — keep the established pending/park contracts with no replay and
// no PATCH of the frozen old anchor.

import (
	"context"
	"encoding/json"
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
