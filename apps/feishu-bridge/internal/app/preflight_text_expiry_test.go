package app

// Issue #222 F6 permanent reproduction on real SQLite, real local Feishu
// HTTP and the real Intake runner: the original preflight notice rides the
// ordinary text fallback (no completed progress anchor), its first attempt
// fails once with HTTP 500 (aged first attempt only), and the production
// retry deadline parks it locally — no journaled card dispatch, no remote
// receipt, and no stageable recovery. A same-topic requester followup then
// takes the early, stable, idempotent plain-text operator branch BEFORE any
// model run. The within-retry-window control keeps the acknowledged F5
// behavior: same key-derived UUID on both attempts and exactly one handled
// matching receipt.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// expiryCancelAgent scripts the followup decision as a fresh cancellation.
// The terminal branch must fire before any model run, so the counter also
// acts as a tripwire: a call here means the branch ran the model.
type expiryCancelAgent struct {
	scriptAgent
	calls atomic.Int32
}

func (a *expiryCancelAgent) Intake(_ context.Context, req intake.Request) (intake.Result, error) {
	a.calls.Add(1)
	for _, turn := range req.Turns {
		if turn.MessageID == "om_followup" {
			return intake.Result{Intent: intake.IntentCancel, Reply: "好的", DecisionMessageID: turn.MessageID, DecisionSenderOpenID: testRequester}, nil
		}
	}
	return intake.Result{}, errors.New("followup missing")
}

func TestReviewPreflightOriginalTextExpiryFeedback(t *testing.T) {
	t.Run("within_retry_window", func(t *testing.T) { reviewPreflightOriginalTextExpiry(t, false) })
	t.Run("expired", func(t *testing.T) { reviewPreflightOriginalTextExpiry(t, true) })
}

func reviewPreflightOriginalTextExpiry(t *testing.T, expire bool) {
	ctx := t.Context()
	fx := &intakeCardFixture{failNextText: 1}
	h := newIntakeCardHarness(t, fx)
	in := store.Intake{ID: preflightTestIntake, Bot: testBotName, ChatID: testChatID,
		Repo: testRepo, RootMessageID: "om_root1", RequesterOpenID: testRequester, State: store.IntakeCollecting}
	if _, err := h.db.CreateIntake(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.AddMessage(ctx, store.Message{IntakeID: in.ID, MessageID: preflightTestThrough,
		Role: store.RoleUser, SenderOpenID: testRequester, Text: "需要导出", Handled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.AddMessage(ctx, store.Message{IntakeID: in.ID, MessageID: "preflight:" + preflightTestThrough,
		Role: store.RoleAssistant, Intent: "preflight_satisfied", Text: preflightNoticeText}); err != nil {
		t.Fatal(err)
	}
	noticeKey := queuePreflightNoticeRow(t, ctx, h)
	recoveryKey := store.PreflightRecoveryKeyForNotice(noticeKey)
	var threads []bool

	// First attempt: HTTP 500 leaves the notice pending with its attempt
	// clock stamped, one key-derived UUID POST, and the bounded safe cause
	// on the harness logger — no PATCH, no readback.
	h.pollOutbox(t, ctx)
	first := mustOutboxItem(t, ctx, h, noticeKey)
	fx.mu.Lock()
	uuids := append([]string(nil), fx.replyUUIDs...)
	texts := append([]string(nil), fx.replyTexts...)
	fx.mu.Unlock()
	if first.Status != store.OutboxPending || first.FirstAttemptAt.IsZero() {
		t.Fatalf("first HTTP 500 did not leave an attempted pending notice: %+v", first)
	}
	if len(uuids) != 1 || uuids[0] != idempotencyTestUUID(noticeKey) || len(texts) != 1 || texts[0] != preflightNoticeText {
		t.Fatalf("first attempt = uuids=%v texts=%v, want one %q POST of the original text", uuids, texts, noticeKey)
	}
	requireIntakeCardLog(t, fx, []string{"feishu send failed; kept pending", "feishu send text: non-json reply"}, nil)

	recordedReceipts := func() int {
		t.Helper()
		rows, err := h.db.Messages(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, row := range rows {
			if row.Intent == store.PreflightReceiptIntent {
				n++
			}
		}
		return n
	}

	if !expire {
		// Acknowledged control: the second attempt reuses the SAME key-derived
		// UUID, confirms the original text and commits exactly one handled
		// matching receipt — zero PATCH/GET, no recovery row.
		h.pollOutbox(t, ctx)
		item := mustOutboxItem(t, ctx, h, noticeKey)
		fx.mu.Lock()
		uuids = append([]string(nil), fx.replyUUIDs...)
		threads = append([]bool(nil), fx.replyThread...)
		fx.mu.Unlock()
		receipts := recordedReceipts()
		t.Logf("original=%s receipts=%d POST=%d PATCH=%d GET=%d",
			item.Status, receipts, fx.textReplies.Load(), fx.patches.Load(), fx.reads.Load())
		if item.Status != store.OutboxSent || item.MessageID == "" || receipts != 1 ||
			len(uuids) != 2 || uuids[0] != idempotencyTestUUID(noticeKey) || uuids[1] != uuids[0] ||
			len(threads) != 2 || !threads[0] || !threads[1] ||
			fx.textReplies.Load() != 2 || fx.patches.Load() != 0 || fx.reads.Load() != 0 {
			t.Fatalf("timely retry must confirm the original with the same UUID and one receipt: "+
				"item=%+v uuids=%v threads=%v POST=%d PATCH=%d GET=%d receipts=%d",
				item, uuids, threads, fx.textReplies.Load(), fx.patches.Load(), fx.reads.Load(), receipts)
		}
		if preflightReceiptCount(t, ctx, h, store.PreflightReceiptMessageID(noticeKey)) != 1 {
			t.Fatal("want exactly the one matching handled receipt row")
		}
		if _, err := h.db.OutboxItem(ctx, recoveryKey); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("timely delivery must not stage any recovery: %v", err)
		}
		return
	}

	// Advance only the elapsed-attempt window. The App still decides and
	// persists the park (production BeginOutbox expiry, not a fixture
	// status write).
	agedMS := time.Now().Add(-56 * time.Minute).UnixMilli()
	if err := h.db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE outbox SET first_attempt_at=? WHERE key=?", agedMS, noticeKey)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	status, remoteID, marker := intakeCardRowState(t, ctx, h, noticeKey)
	if status != store.OutboxParked || remoteID != "" || marker != "" || fx.textReplies.Load() != 1 || fx.patches.Load() != 0 {
		t.Fatalf("deadline did not park original text without dispatch: status=%s id=%q marker=%q POST=%d PATCH=%d",
			status, remoteID, marker, fx.textReplies.Load(), fx.patches.Load())
	}

	// The same-topic requester followup must hit the early operator branch
	// before any model run.
	route, ok := h.app.Config.Route(testBotName, testChatID)
	if !ok {
		t.Fatal("missing test route")
	}
	agent := &expiryCancelAgent{}
	svc := intake.New(intake.Options{Store: h.db, Routes: h.app.Config.Routes, Agent: agent,
		GitHub: fakeGH{}, DefaultBranch: fixtureDefaultBranch, AttachmentDir: t.TempDir(),
		Download: func(context.Context, string, string, feishu.Resource, string, int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, errors.New("no attachments")
		}, Debounce: time.Millisecond})
	if err := svc.Submit(ctx, route, feishu.Message{MessageID: "om_followup", RootID: in.RootMessageID,
		SenderOpenID: testRequester, SenderType: "user", ChatID: testChatID,
		Text: "怎么还没有收到预检结果？不用建了", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- svc.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	feedbackKey := "notice:intake:" + in.ID + ":preflight-stopped:om_followup"
	waitFor(t, "runner feedback", func() bool {
		_, err := h.db.OutboxItem(ctx, feedbackKey)
		return err == nil
	})
	h.pollOutbox(t, ctx)
	feedback := mustOutboxItem(t, ctx, h, feedbackKey)
	var fp store.OutboundPayload
	if err := json.Unmarshal(feedback.Payload, &fp); err != nil {
		t.Fatal(err)
	}
	fx.mu.Lock()
	uuids = append([]string(nil), fx.replyUUIDs...)
	texts = append([]string(nil), fx.replyTexts...)
	threads = append([]bool(nil), fx.replyThread...)
	fx.mu.Unlock()
	// The delivered page is plain text on the same topic carrying the safe
	// reason, the exact original key, intake, --status, parked_outbox and
	// the maintainer report — never a wait or resend, no removed
	// instructions.
	if feedback.Status != store.OutboxSent || fp.IntakeCard != nil || fp.ReplyTo != in.RootMessageID ||
		feedback.Bot != testBotName || feedback.ChatID != testChatID {
		t.Fatalf("terminal feedback must be plain text on the same topic: %+v", feedback)
	}
	for _, fragment := range []string{
		"投递已终止", "没有可用的自动恢复记录",
		"clickvibe-feishu --config <配置文件路径> --status", "parked_outbox", "维护人员", noticeKey, in.ID,
	} {
		if !strings.Contains(fp.Text, fragment) {
			t.Fatalf("terminal feedback missing %q: %s", fragment, fp.Text)
		}
	}
	for _, forbidden := range []string{"等待通知送达", "重新发送", "人工建单", recoveryKey} {
		if strings.Contains(fp.Text, forbidden) {
			t.Fatalf("terminal feedback must not contain %q: %s", forbidden, fp.Text)
		}
	}

	// Recorded local HTTP: the original text POSTed once, the page once;
	// each with its own key-derived UUID, both threaded on the topic. The
	// transport at-markup-escapes raw "<" on the wire (escapeAtMarkup).
	if len(uuids) != 2 || len(texts) != 2 || len(threads) != 2 ||
		texts[0] != preflightNoticeText || texts[1] != strings.ReplaceAll(fp.Text, "<", "＜") ||
		uuids[0] != idempotencyTestUUID(noticeKey) || uuids[1] != idempotencyTestUUID(feedbackKey) ||
		uuids[0] == uuids[1] || !threads[0] || !threads[1] {
		t.Fatalf("recorded sends diverge: uuids=%v texts=%v threads=%v", uuids, texts, threads)
	}
	if agent.calls.Load() != 0 || recordedReceipts() != 0 ||
		fx.textReplies.Load() != 2 || fx.patches.Load() != 0 || fx.reads.Load() != 0 {
		t.Fatalf("terminal branch contract violated: agent=%d POST=%d PATCH=%d GET=%d receipts=%d",
			agent.calls.Load(), fx.textReplies.Load(), fx.patches.Load(), fx.reads.Load(), recordedReceipts())
	}
	if _, err := h.db.OutboxItem(ctx, recoveryKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("terminal park staged a recovery: %v", err)
	}
	if _, err := h.db.OutboxItem(ctx, "notice:intake:"+in.ID+":preflight-wait:om_followup"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a wait row must never exist for a terminal parked original")
	}

	// Additional polls settle without any replay: the original keeps its
	// parked status, aged first-attempt timestamp, empty remote id and
	// claim; the followup stays unhandled with no promotion.
	for range 3 {
		h.pollOutbox(t, ctx)
	}
	item := mustOutboxItem(t, ctx, h, noticeKey)
	if _, remoteID, marker = intakeCardRowState(t, ctx, h, noticeKey); item.Status != store.OutboxParked ||
		item.FirstAttemptAt.UnixMilli() != agedMS || item.MessageID != "" || remoteID != "" || marker != "" {
		t.Fatalf("settled original drifted: %+v remote=%q marker=%q", item, remoteID, marker)
	}
	if fx.textReplies.Load() != 2 || fx.patches.Load() != 0 || fx.reads.Load() != 0 || agent.calls.Load() != 0 {
		t.Fatalf("additional polls replayed sends: POST=%d PATCH=%d GET=%d agent=%d",
			fx.textReplies.Load(), fx.patches.Load(), fx.reads.Load(), agent.calls.Load())
	}
	rows, err := h.db.Messages(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.MessageID == "om_followup" && row.Handled {
			t.Fatal("the followup was advanced without an authorized decision")
		}
	}
	if got, err := h.db.IntakeByID(ctx, in.ID); err != nil || got.State != store.IntakeCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	requireIntakeCardLog(t, fx, nil, nil)
}
