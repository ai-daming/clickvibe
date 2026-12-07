package intake

// Issue #222 F5 offline reproductions on real SQLite: an ambiguous journaled
// claimed preflight evidence final PATCH parks the original notice (target
// journal kept, remote receipt empty) and stages ONE distinct plain-text
// recovery row in the separate exact recovery namespace. An already parked
// legacy row lazily stages the same recovery on the next intake turn,
// idempotently, and the parked-state feedback rides the plain text path
// with the actionable operator check/report wording. Only the recovery's
// nonempty genuine remote id plus its exact matching handled internal
// receipt proves delivery for the intake barrier — no synthesis, no
// backfill — while stale decisions, third-party closures and unverifiable
// differences keep failing closed, and fresh cancellation / fresh creation
// with a verbatim genuine uncovered difference recover the session.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// pfParkNoticeLegacySQLite journals the dispatch checkpoint and parks the
// notice row through the LEGACY code path (ParkExecutionCardPatch), leaving
// no recovery row — modeling a row parked by a prior (pre-F5) binary.
func pfParkNoticeLegacySQLite(t *testing.T, db *store.Store, intakeID, through string) {
	t.Helper()
	ctx := context.Background()
	key := preflightNoticeKey(intakeID, through)
	if claimed, err := db.BeginExecutionCardPatch(ctx, key, "om_card_target"); err != nil || !claimed {
		t.Fatalf("journal claim: claimed=%v err=%v", claimed, err)
	}
	if err := db.ParkExecutionCardPatch(ctx, key, "om_card_target"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.OutboxItem(ctx, store.PreflightRecoveryKey(intakeID, through)); err == nil {
		t.Fatal("legacy park must not stage a recovery row")
	}
}

// pfSeedHitSQLite seeds a collecting intake with one requester turn and
// runs processIntake against the given scripted hit on real SQLite.
func pfSeedHitSQLite(t *testing.T, ag *fakeAgent, gh *fakeGH, intakeID string, hit Result) (*Service, *store.Store, store.Intake) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc, _, _ := newTestService(t, db, ag, gh)
	svc.opts.Debounce = 0
	in := store.Intake{
		ID: intakeID, Bot: testRoute.Bot, ChatID: testRoute.ChatID,
		Repo: testRoute.Repo, RootMessageID: "om_" + intakeID,
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	ctx := context.Background()
	if _, err := db.CreateIntake(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: "m1", SenderOpenID: "ou_req", Role: RoleUser,
		Text: "帮我加一个导出功能", CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	ag.results = []Result{hit}
	svc.processIntake(ctx, in)
	return svc, db, in
}

// A valid model Reply far beyond the transport budget must never clip the
// proof away: the durable marker and notice payload keep the mandatory
// heading, the COMPLETE evidence entries in order and the FULL requester
// question under the shared no-mention budget (Reply omitted), and that
// exact durable text reaches real local Feishu HTTP unclipped.
func TestReviewPreflightLongReplyBoundedProofReachesFeishu(t *testing.T) {
	hit := Result{
		Intent: IntentAlreadySatisfied,
		Reply:  strings.Repeat("这个功能其实已经基本实现了，", 400), // far beyond budget
		PreflightEvidence: []PreflightEvidence{
			{Path: "web/src/export.ts", Fact: "导出入口已实装，走同一个后端接口"},
			{Path: "web/src/export2.ts", Fact: "导出设置也已在同一模块落地"},
			{Path: "web/src/huge.ts", Fact: strings.Repeat("超长事实", 2000)},
		},
	}
	ag := &fakeAgent{}
	gh := &fakeGH{}
	_, db, in := pfSeedHitSQLite(t, ag, gh, "in_f5_long", hit)
	ctx := context.Background()

	markerText := ""
	for _, r := range mustRows(t, db, in.ID) {
		if r.MessageID == "preflight:m1" {
			markerText = r.Text
		}
	}
	if markerText == "" {
		t.Fatal("preflight marker missing")
	}
	notice, err := db.OutboxItem(ctx, preflightNoticeKey(in.ID, "m1"))
	if err != nil || notice.Status != store.OutboxPending {
		t.Fatalf("notice row = %+v (err=%v), want pending", notice, err)
	}
	var np store.OutboundPayload
	if err := json.Unmarshal(notice.Payload, &np); err != nil {
		t.Fatal(err)
	}
	if np.Text != markerText {
		t.Fatalf("notice payload text diverges from the marker: %d vs %d runes",
			len([]rune(np.Text)), len([]rune(markerText)))
	}
	const question = "\n如果不需要再建 Issue，请回复确认关闭（如「不用建了」）；如果还有没覆盖到的差异，请描述具体差异，并明确要求新建 Issue。"
	if !feishu.FitsPlainOutgoingBudget(markerText) {
		t.Fatalf("durable proof exceeds the budget: %d runes", len([]rune(markerText)))
	}
	for _, fragment := range []string{
		"点点核对了当前分支的代码",
		"- web/src/export.ts：导出入口已实装，走同一个后端接口\n",
		"- web/src/export2.ts：导出设置也已在同一模块落地\n",
		question,
	} {
		if !strings.Contains(markerText, fragment) {
			t.Fatalf("bounded proof missing mandatory fragment %q in %q", fragment, markerText)
		}
	}
	for _, dropped := range []string{"超长事实", "这个功能其实已经基本实现了", "…"} {
		if strings.Contains(markerText, dropped) {
			t.Fatalf("bounded proof must omit optional/oversized content %q: %q", dropped, markerText)
		}
	}

	// Exercise the durable recovery path from an ambiguous card dispatch.
	const cardID = "om_progress_long"
	if claimed, err := db.BeginExecutionCardPatch(ctx, notice.Key, cardID); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	if err := db.ParkPreflightNoticeWithRecovery(ctx, notice.Key, cardID); err != nil {
		t.Fatal(err)
	}
	recovery, err := db.OutboxItem(ctx, store.PreflightRecoveryKeyForNotice(notice.Key))
	if err != nil || recovery.Status != store.OutboxPending {
		t.Fatalf("recovery row = %+v (err=%v), want pending", recovery, err)
	}
	var proof store.OutboundPayload
	if err := json.Unmarshal(recovery.Payload, &proof); err != nil {
		t.Fatal(err)
	}

	// The staged recovery reaches the Feishu HTTP fixture in-thread.
	var mu sync.Mutex
	var gotText, gotRoot string
	var gotThread bool
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"t","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/om_"+in.ID+"/reply", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body struct {
			Content       string `json:"content"`
			ReplyInThread bool   `json:"reply_in_thread"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var content struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(body.Content), &content)
		mu.Lock()
		gotText, gotThread = content.Text, body.ReplyInThread
		gotRoot = r.URL.Path
		mu.Unlock()
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_sent_long"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := feishu.New(feishu.Options{AppID: "cli_long", AppSecret: "s", Domain: srv.URL})
	sent, err := client.SendTextWithMentions(ctx, recovery.ChatID, proof.ReplyTo, proof.Text, recovery.Key, proof.MentionOpenIDs)
	if err != nil {
		t.Fatalf("real feishu text send: %v", err)
	}
	if sent.MessageID != "om_sent_long" {
		t.Fatalf("send receipt = %q, want om_sent_long", sent.MessageID)
	}
	mu.Lock()
	text, threaded, root := gotText, gotThread, gotRoot
	mu.Unlock()
	if text != markerText || !threaded || root != "/open-apis/im/v1/messages/om_"+in.ID+"/reply" {
		t.Fatalf("transport captured clipped/altered text (%d runes, thread=%v, path=%s)",
			len([]rune(text)), threaded, root)
	}
	if err := db.CompleteOutbox(ctx, recovery.Key, sent.MessageID); err != nil {
		t.Fatal(err)
	}
	for _, row := range mustRows(t, db, in.ID) {
		if row.MessageID == store.PreflightReceiptMessageID(recovery.Key) && row.Intent == store.PreflightReceiptIntent && row.Handled {
			return
		}
	}
	t.Fatal("matching recovery receipt missing")
}

// When even the COMPLETE first evidence plus structure and question cannot
// fit the budget, nothing is persisted: no marker, no notice row; the
// intake stays collecting with the generic bounded failure feedback.
func TestReviewPreflightImpossibleEvidenceFailsSafely(t *testing.T) {
	hit := Result{
		Intent: IntentAlreadySatisfied, Reply: "短回复",
		PreflightEvidence: []PreflightEvidence{
			{Path: "web/src/huge.ts", Fact: strings.Repeat("超长事实", 2000)},
		},
	}
	ag := &fakeAgent{}
	gh := &fakeGH{}
	_, db, in := pfSeedHitSQLite(t, ag, gh, "in_f5_impossible", hit)
	ctx := context.Background()
	if _, err := db.OutboxItem(ctx, preflightNoticeKey(in.ID, "m1")); !strings.Contains(err.Error(), "not found") {
		t.Fatalf("notice row persisted despite impossible proof: %v", err)
	}
	for _, r := range mustRows(t, db, in.ID) {
		if r.MessageID == "preflight:m1" {
			t.Fatal("marker persisted despite impossible proof")
		}
		if r.Role == RoleUser && r.MessageID == "m1" && r.Handled {
			t.Fatal("batch advanced despite impossible proof")
		}
	}
	got, err := db.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	if n := gh.attempts; n != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0", n)
	}
	retry, err := db.OutboxItem(ctx, "notice:intake:"+in.ID+":analysis-retry:m1")
	if err != nil || !strings.Contains(string(retry.Payload), "无法在长度限制内安全发送") {
		t.Fatalf("bounded analysis failure feedback missing (err=%v)", err)
	}
}

// An oversized proof persisted by an older binary fails closed even when it
// was already SENT with a receipt: it is never honored, no decision runs,
// and the operator gets one stable plain-text page identifying the original
// outbox key and intake with --status guidance — no wait-forever/resend.
func TestReviewPreflightOversizedSentProofFailsClosed(t *testing.T) {
	oversized := strings.Repeat("预检", 2000) // 4000 runes
	t.Run("oversized_marker_blocks_replay", func(t *testing.T) {
		assertOversizedLegacyProofFailsClosed(t, oversized, oversized, false)
	})
	t.Run("oversized_outbox_blocks_sent_receipt", func(t *testing.T) {
		assertOversizedLegacyProofFailsClosed(t, "已核对", oversized, true)
	})
}

func assertOversizedLegacyProofFailsClosed(t *testing.T, markerText, payloadText string, originalHandled bool) {
	t.Helper()
	ag := &fakeAgent{}
	gh := &fakeGH{}
	fs := newFakeStore()
	svc, _, _ := newTestService(t, fs, ag, gh)
	in := pfSeedIntake(t, fs, "in_f5_big_sent")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", originalHandled)
	pfAddMarker(t, fs, in.ID, "m1", markerText)
	// Persist the oversized notice payload exactly as an old binary would.
	if _, err := fs.EnqueueOutbox(context.Background(), store.Outbox{
		Key: preflightNoticeKey(in.ID, "m1"), Bot: in.Bot, ChatID: in.ChatID,
		RootMessageID: in.RootMessageID,
		Payload: mustMarshal(store.OutboundPayload{Text: payloadText, ReplyTo: in.RootMessageID,
			IntakeCard: &store.IntakeCard{Anchor: intakeCardKey(in.ID, "m1"), Finished: true}}),
	}); err != nil {
		t.Fatal(err)
	}
	pfForceNoticeStatus(t, fs, in.ID, "m1", store.OutboxSent, "om_notice_m1")
	// The legacy receipt row already exists.
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: in.ID, MessageID: store.PreflightReceiptMessageID(preflightNoticeKey(in.ID, "m1")),
		Role: RoleAssistant, Intent: store.PreflightReceiptIntent,
		Text: store.PreflightReceiptText, CreatedAt: pfReceiptAt(),
	}); err != nil {
		t.Fatal(err)
	}
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "不用建了，关闭吧", false)

	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	if ag.callCount() != 0 {
		t.Fatalf("model ran on an oversized persisted proof: %d calls", ag.callCount())
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	if n := gh.attempts; n != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0", n)
	}
	page, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":preflight-oversize:m1")
	if err != nil {
		t.Fatalf("operator page missing: %v", err)
	}
	var pp store.OutboundPayload
	if err := json.Unmarshal(page.Payload, &pp); err != nil {
		t.Fatal(err)
	}
	if pp.IntakeCard != nil {
		t.Fatal("operator page must be plain text")
	}
	for _, fragment := range []string{
		"clickvibe-feishu --config",
		"parked",
		preflightNoticeKey(in.ID, "m1"),
		in.ID,
	} {
		if !strings.Contains(pp.Text, fragment) {
			t.Fatalf("operator page missing %q: %s", fragment, pp.Text)
		}
	}
	if strings.Contains(pp.Text, "重新发送") || strings.Contains(pp.Text, "等待通知送达") {
		t.Fatalf("operator page must neither resend nor wait-forever: %s", pp.Text)
	}
}

// pfBackdateSQLiteMessage rewinds any stored intake message's admission
// time (fixture only: the runner itself never backdates).
func pfBackdateSQLiteMessage(t *testing.T, db *store.Store, intakeID, messageID string, at time.Time) {
	t.Helper()
	if err := db.Change(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(
			"UPDATE intake_messages SET created_at=? WHERE intake_id=? AND message_id=?",
			at.UnixMilli(), intakeID, messageID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// pfDeliverRecoverySQLite simulates the recovery POST landing on Feishu and
// the ordinary text-path completion: the row is confirmed with a nonempty
// remote id and the atomic handled internal receipt commits with it.
func pfDeliverRecoverySQLite(t *testing.T, db *store.Store, intakeID, through string) {
	t.Helper()
	if err := db.CompleteOutbox(context.Background(),
		store.PreflightRecoveryKey(intakeID, through), "om_recovery_post"); err != nil {
		t.Fatal(err)
	}
	pfBackdateSQLiteMessage(t, db, intakeID,
		store.PreflightReceiptMessageID(store.PreflightRecoveryKey(intakeID, through)), pfReceiptAt())
}

// The parked legacy row lazily stages the same recovery ONLY when the
// recovery row is missing; the same pending user turn first receives the
// wait copy and, once the recovery row itself expires into parked, the
// later operator copy (clickvibe-feishu --status, parked_outbox, exact
// recovery key); once the recovery is confirmed delivered, a FRESH
// cancellation cancels without any GitHub write.
func TestReviewPreflightParkedRecoveryLifecycle(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, db, in := pfBarrierSQLite(t, ag, gh, "in_f5_life")
	ctx := context.Background()
	pfParkNoticeLegacySQLite(t, db, in.ID, "m1")

	// Queued while the notice was parked (unproven): never eligible.
	pfSubmitSQLiteTurn(t, svc, in, "m2", "看到了，不用建了，关闭吧", time.Now())
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m2", DecisionSenderOpenID: in.RequesterOpenID,
	})
	svc.processIntake(ctx, in)
	pfAssertTurnNotAfterPreflight(t, ag.calls[ag.callCount()-1], "m2", "parked notice")
	got, err := db.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StateCollecting || gh.attempts != 0 {
		t.Fatalf("parked decision went through: intake=%+v err=%v writes=%d", got, err, gh.attempts)
	}
	recoveryKey := store.PreflightRecoveryKey(in.ID, "m1")

	// First turn: the missing recovery is staged once and the feedback is
	// the WAIT copy on the plain text wait key.
	if item, err := db.OutboxItem(ctx, recoveryKey); err != nil || item.Status != store.OutboxPending {
		t.Fatalf("recovery row = %+v (err=%v), want pending", item, err)
	}
	wait, err := db.OutboxItem(ctx, "notice:intake:"+in.ID+":preflight-wait:m2")
	if err != nil {
		t.Fatalf("wait feedback missing: %v", err)
	}
	var fp store.OutboundPayload
	if err := json.Unmarshal(wait.Payload, &fp); err != nil {
		t.Fatal(err)
	}
	if fp.IntakeCard != nil || !strings.Contains(fp.Text, "等待通知送达") || strings.Contains(fp.Text, "--status") {
		t.Fatalf("wait feedback = %+v, want plain text asking to wait", fp)
	}

	// A second turn with the recovery row present re-stages nothing (still
	// exactly one recovery row) and keeps the wait copy key distinct.
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m2", DecisionSenderOpenID: in.RequesterOpenID,
	})
	svc.processIntake(ctx, in)
	pending, err := db.PendingOutbox(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	recoveries := 0
	for _, item := range pending {
		if item.Key == recoveryKey {
			recoveries++
		}
	}
	if recoveries != 1 {
		t.Fatalf("recovery rows pending = %d, want exactly 1", recoveries)
	}

	// Feedback transition: the recovery row itself expires into parked —
	// only now does the SAME turn get the operator copy under its own key,
	// naming clickvibe-feishu --status, the parked_outbox section, the exact
	// recoverable key and the intake id; the earlier wait row stays. The
	// verified terminal branch fires BEFORE any model run, so no scripted
	// result is consumed here.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE outbox SET status='parked' WHERE key=?", recoveryKey)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	svc.processIntake(ctx, in)
	if got := ag.callCount(); got != 3 {
		t.Fatalf("model calls = %d, want 3 (no extra call at the recovery park)", got)
	}
	parkedMsg, err := db.OutboxItem(ctx, "notice:intake:"+in.ID+":preflight-parked:m2")
	if err != nil {
		t.Fatalf("parked feedback missing: %v", err)
	}
	var pp store.OutboundPayload
	if err := json.Unmarshal(parkedMsg.Payload, &pp); err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{"clickvibe-feishu --config", "parked_outbox", recoveryKey, in.ID} {
		if !strings.Contains(pp.Text, fragment) {
			t.Fatalf("operator copy missing %q: %s", fragment, pp.Text)
		}
	}
	if strings.Contains(pp.Text, "重新发送") {
		t.Fatalf("operator copy must not ask for a resend: %s", pp.Text)
	}
	if _, err := db.OutboxItem(ctx, "notice:intake:"+in.ID+":preflight-wait:m2"); err != nil {
		t.Fatalf("earlier wait feedback must stay: %v", err)
	}

	// The recovery POST lands and completes: its own receipt proves
	// delivery. A fresh cancellation now recovers the session.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE outbox SET status='pending' WHERE key=?", recoveryKey)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pfDeliverRecoverySQLite(t, db, in.ID, "m1")
	pfSubmitSQLiteTurn(t, svc, in, "m3", "刚看到补发的结果了，不用建了，关闭吧", time.Now())
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m3", DecisionSenderOpenID: in.RequesterOpenID,
	})
	svc.processIntake(ctx, in)
	got, err = db.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StateCancelled {
		t.Fatalf("fresh cancellation after recovery = %v (err=%v), want cancelled", got, err)
	}
	if n := gh.attempts; n != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0 on the cancel path", n)
	}
}

// A fresh creation after the recovery barrier requires a verbatim genuine
// uncovered difference cited from a post-receipt requester turn: a stale
// difference admitted before the recovery receipt cannot authorize, the
// proven-state feedback still asks for a qualified fresh reply, and the
// verbatim fresh difference creates exactly one issue.
func TestReviewPreflightRecoveryFreshCreationWithVerbatimDifference(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, db, in := pfBarrierSQLite(t, ag, gh, "in_f5_new")
	ctx := context.Background()
	pfParkNoticeLegacySQLite(t, db, in.ID, "m1")

	// The first intake turn lazily stages the recovery for the legacy row.
	const staleDifference = "还要支持 UTF-16 编码，请新建 Issue"
	pfSubmitSQLiteTurn(t, svc, in, "m2", staleDifference, time.Now())
	ag.results = append(ag.results, Result{Intent: IntentUnclear, Reply: "收到"})
	svc.processIntake(ctx, in)
	recoveryKey := store.PreflightRecoveryKey(in.ID, "m1")
	if _, err := db.OutboxItem(ctx, recoveryKey); err != nil {
		t.Fatalf("lazy recovery staging missing: %v", err)
	}

	// Recovery delivered: m2 predates the receipt, m3 is fresh.
	pfDeliverRecoverySQLite(t, db, in.ID, "m1")
	pfSubmitSQLiteTurn(t, svc, in, "m3", "嗯，好的，可以了，开始吧，另外还要支持 GBK 编码的导出", time.Now())

	seedSQLiteScope(t, svc, db, in, "m3")
	pfSubmitSQLiteTurn(t, svc, in, "m4", confirmIssueText, time.Now())

	// The stale citation must fail closed: the difference was admitted
	// before the recovery was delivered, so nothing is created and the
	// proven-state feedback asks for a qualified fresh reply.
	ag.results = append(ag.results, Result{
		Intent: IntentComplete, Reply: "好的，把差异整理成新需求",
		DecisionMessageID: "m4", DecisionSenderOpenID: in.RequesterOpenID,
		Draft:                        pfValidDraft("导出UTF-16"),
		PreflightDifference:          staleDifference,
		PreflightDifferenceMessageID: "m2",
	})
	svc.processIntake(ctx, in)
	if n := gh.createCount(); n != 0 || gh.attempts != 0 {
		t.Fatalf("stale citation created: writes=%d/%d", gh.createCount(), gh.attempts)
	}
	got, err := db.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("stale citation state = %v (err=%v), want collecting", got, err)
	}
	retry, err := db.OutboxItem(ctx, "notice:intake:"+in.ID+":analysis-retry:m4")
	if err != nil || !strings.Contains(string(retry.Payload), "请补充预检尚未覆盖的具体差异") ||
		!strings.Contains(string(retry.Payload), "等新的范围回复送达") {
		t.Fatalf("proven-state feedback missing the fresh-reply ask (err=%v payload=%s)", err, retry.Payload)
	}
	calls := ag.callCount()
	svc.clearFailure(in.ID)
	svc.processIntake(ctx, in)
	if ag.callCount() != calls {
		t.Fatal("invalid citation retried unchanged batch after recovered delivery")
	}

	// A new confirmation after scope delivery can use the genuine uncovered
	// difference from the earlier post-recovery turn.
	pfSubmitSQLiteTurn(t, svc, in, "m5", "GBK 导出适用于桌面客户端", time.Now())
	seedSQLiteScope(t, svc, db, in, "m5")
	pfSubmitSQLiteTurn(t, svc, in, "m6", "按刚才说的范围建 Issue", time.Now())
	ag.results = append(ag.results, Result{
		Intent: IntentComplete, Reply: "好的，把差异整理成新需求",
		DecisionMessageID: "m6", DecisionSenderOpenID: in.RequesterOpenID,
		Draft:                        pfValidDraft("导出GBK"),
		PreflightDifference:          "另外还要支持 GBK 编码的导出",
		PreflightDifferenceMessageID: "m3",
	})
	svc.processIntake(ctx, in)
	if n := gh.createCount(); n != 1 {
		t.Fatalf("CreateIssue calls = %d, want 1", n)
	}
	got, err = db.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StatePromoted {
		t.Fatalf("fresh creation state = %v (err=%v), want promoted", got, err)
	}
}

// A sent recovery WITHOUT its exact matching handled receipt proves
// nothing: the barrier never synthesizes or backfills a receipt on the
// recovery path, so even a fresh closure fails closed until delivery is
// genuinely provable.
func TestReviewPreflightRecoverySentWithoutReceiptProvesNothing(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, db, in := pfBarrierSQLite(t, ag, gh, "in_f5_norc")
	ctx := context.Background()
	pfParkNoticeLegacySQLite(t, db, in.ID, "m1")
	pfSubmitSQLiteTurn(t, svc, in, "m2", "占位", time.Now())
	ag.results = append(ag.results, Result{Intent: IntentUnclear, Reply: "收到"})
	svc.processIntake(ctx, in) // lazy staging for the legacy parked row

	// Simulate a mixed-version delivery: the recovery POST landed (the row
	// is sent with a remote id) but the receipt is missing.
	recoveryKey := store.PreflightRecoveryKey(in.ID, "m1")
	if err := db.CompleteOutbox(ctx, recoveryKey, "om_recovery_post"); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("DELETE FROM intake_messages WHERE intake_id=? AND message_id=?",
			in.ID, store.PreflightReceiptMessageID(recoveryKey))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	pfSubmitSQLiteTurn(t, svc, in, "m3", "不用建了，关闭吧", time.Now())
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m3", DecisionSenderOpenID: in.RequesterOpenID,
	})
	svc.processIntake(ctx, in)
	got, err := db.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("receiptless recovery authorized: state=%v (err=%v)", got, err)
	}
	if n := gh.attempts; n != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0", n)
	}
	// No synth/backfill: the recovery receipt row must not exist.
	rows, err := db.Messages(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Intent == store.PreflightReceiptIntent && r.MessageID == store.PreflightReceiptMessageID(recoveryKey) {
			t.Fatal("the barrier synthesized a receipt for the sent recovery")
		}
	}
}

// A third-party closure stays blocked even on a recovery-proven barrier:
// the pending-preflight timing gate requires the decision turn to be the
// stored requester's own post-receipt message, so another member's closure
// never cancels and the batch stays pending for the requester.
func TestReviewPreflightRecoveryThirdPartyClosureCannotCancel(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, db, in := pfBarrierSQLite(t, ag, gh, "in_f5_3rd")
	ctx := context.Background()
	pfParkNoticeLegacySQLite(t, db, in.ID, "m1")
	pfSubmitSQLiteTurn(t, svc, in, "m2", "占位", time.Now())
	ag.results = append(ag.results, Result{Intent: IntentUnclear, Reply: "收到"})
	svc.processIntake(ctx, in)
	pfDeliverRecoverySQLite(t, db, in.ID, "m1")

	msg := feishu.Message{
		MessageID: "m3", SenderOpenID: "ou_other", SenderType: "user",
		ChatID: testRoute.ChatID, RootID: in.RootMessageID,
		Text: "不用建了，关闭吧", CreatedAt: time.Now(),
	}
	if err := svc.Submit(ctx, testRoute, msg); err != nil {
		t.Fatal(err)
	}
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m3", DecisionSenderOpenID: "ou_other",
	})
	svc.processIntake(ctx, in)
	got, err := db.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("third-party closure state = %v (err=%v), want collecting", got, err)
	}
	if n := gh.attempts; n != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0", n)
	}
	// The timing gate rejected the third-party decision turn (it is not the
	// requester's own post-receipt message): the batch stays pending and
	// the receipt itself never leaks into the prompt.
	for _, turn := range ag.calls[ag.callCount()-1].Turns {
		if strings.Contains(turn.Text, store.PreflightReceiptText) || strings.HasPrefix(turn.MessageID, "preflight-receipt:") {
			t.Fatalf("internal delivery receipt leaked into the prompt: %+v", turn)
		}
	}
	// The proven-state feedback asks for a qualified FRESH REQUESTER reply,
	// never treating the closure as a decision.
	retry, rerr := db.OutboxItem(ctx, "notice:intake:"+in.ID+":analysis-retry:m3")
	if rerr != nil || !strings.Contains(string(retry.Payload), "请需求提出人") {
		t.Fatalf("proven-state feedback missing the qualified fresh-reply ask (err=%v payload=%s)", rerr, retry.Payload)
	}
}

// While the notice is still pending/unproven (not parked), the timing
// feedback asks the requester to WAIT for the evidence notice — never a
// resend of a decision they could not have based on anything.
func TestReviewPreflightPendingNoticeWaitsForEvidence(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	fs := newFakeStore()
	svc, _, _ := newTestService(t, fs, ag, gh)
	in := pfSeedIntake(t, fs, "in_f5_wait")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", false)
	svc.processIntake(context.Background(), in) // hit: notice pending
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "直接建单吧", false)

	// Missing difference evidence fails validation before the timing check.
	// The feedback still reflects the unproven notice.
	ag.results = append(ag.results, Result{
		Intent: IntentComplete, Reply: "好的",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	pfAssertTurnNotAfterPreflight(t, ag.calls[ag.callCount()-1], "m2", "pending notice")
	if n := gh.attempts; n != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0", n)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	retry, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":preflight-wait:m2")
	if err != nil {
		t.Fatalf("pending-state feedback missing: %v", err)
	}
	var fp store.OutboundPayload
	if err := json.Unmarshal(retry.Payload, &fp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fp.Text, "等待通知送达") {
		t.Fatalf("pending-state feedback must ask to wait for the evidence notice: %s", fp.Text)
	}
	if strings.Contains(fp.Text, "重新发送") || strings.Contains(fp.Text, "--status") {
		t.Fatalf("pending-state feedback must neither ask for a resend nor the operator path: %s", fp.Text)
	}
}

// ---------------------------------------------------------------------------
// F6 terminal parked original: an expired park without a claimed card
// dispatch fails the shared staging predicate, so the barrier reports the
// original-parked state and the same-topic followup takes the early stable
// idempotent plain-text operator branch BEFORE any model run. A failed
// recovery lookup read never infers that terminal state.
// ---------------------------------------------------------------------------

// pfExpireNoticeSQLite parks the notice row exactly the way the production
// retry deadline parks it: one aged first attempt, then BeginOutbox's
// local park — no journaled card dispatch, no remote receipt, no recovery
// row (the payload of an unclaimed row can never qualify).
func pfExpireNoticeSQLite(t *testing.T, db *store.Store, intakeID, through string) {
	t.Helper()
	ctx := context.Background()
	key := preflightNoticeKey(intakeID, through)
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE outbox SET first_attempt_at=? WHERE key=? AND status=?",
			time.Now().Add(-56*time.Minute).UnixMilli(), key, store.OutboxPending)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if eligible, err := db.BeginOutbox(ctx, key); err != nil || eligible {
		t.Fatalf("expired begin = %v (err=%v), want a local park", eligible, err)
	}
	item, err := db.OutboxItem(ctx, key)
	if err != nil || item.Status != store.OutboxParked || item.MessageID != "" {
		t.Fatalf("expired notice = %+v (err=%v), want parked without a receipt", item, err)
	}
	if _, err := db.OutboxItem(ctx, store.PreflightRecoveryKey(intakeID, through)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expiry park must not stage a recovery: %v", err)
	}
}

// pfStoppedPageSQLite fetches and decodes the terminal-parked operator page
// queued for one turn.
func pfStoppedPageSQLite(t *testing.T, db *store.Store, intakeID, through string) (store.Outbox, store.OutboundPayload) {
	t.Helper()
	page, err := db.OutboxItem(context.Background(), "notice:intake:"+intakeID+":preflight-stopped:"+through)
	if err != nil {
		t.Fatalf("terminal-parked operator page missing: %v", err)
	}
	var pp store.OutboundPayload
	if err := json.Unmarshal(page.Payload, &pp); err != nil {
		t.Fatal(err)
	}
	return page, pp
}

// failingRecoveryLookupStore fails exactly the parked notice's recovery-row
// read with the raw fixture cause.
type failingRecoveryLookupStore struct {
	storeAdapter
	fail int
}

func (f *failingRecoveryLookupStore) OutboxItem(ctx context.Context, key string) (store.Outbox, error) {
	if f.fail > 0 && store.IsPreflightRecoveryKey(key) {
		f.fail--
		return store.Outbox{}, errors.New("preflight inject: recovery lookup failed token=fixture-private-value " + strings.Repeat("x", 300) + " end-of-error")
	}
	return f.storeAdapter.OutboxItem(ctx, key)
}

// A failed recovery lookup never infers a terminal state: the notice stays
// unproven, nothing stages, the model still runs into the timing gate and
// the sanitized cause is logged. With the read healthy, the expired park
// (no claimed card dispatch) fails the shared predicate, so the SAME turn
// takes the early operator branch — no model call — and repeating the turn
// dedupes on the stable page key.
func TestReviewPreflightOriginalParkedRecoveryReadFailureFailsClosed(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc, _, _ := newTestService(t, &failingRecoveryLookupStore{storeAdapter: storeAdapter{db}, fail: 1}, ag, gh)
	svc.opts.Debounce = 0
	in := store.Intake{
		ID: "in_f6_read", Bot: testRoute.Bot, ChatID: testRoute.ChatID,
		Repo: testRoute.Repo, RootMessageID: "om_in_f6_read",
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	ctx := context.Background()
	if _, err := db.CreateIntake(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: "m1", SenderOpenID: "ou_req", Role: RoleUser,
		Text: "帮我加一个导出功能", CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	svc.processIntake(ctx, in)
	if item, err := db.OutboxItem(ctx, preflightNoticeKey(in.ID, "m1")); err != nil || item.Status != store.OutboxPending {
		t.Fatalf("notice item = %+v (err=%v), want pending", item, err)
	}
	pfExpireNoticeSQLite(t, db, in.ID, "m1")
	logs := captureWarnLogs(t)
	noticeKey := preflightNoticeKey(in.ID, "m1")
	recoveryKey := store.PreflightRecoveryKey(in.ID, "m1")

	pfSubmitSQLiteTurn(t, svc, in, "m2", "不用建了，关闭吧", time.Now())
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m2", DecisionSenderOpenID: in.RequesterOpenID,
	})
	svc.processIntake(ctx, in)
	if got := ag.callCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (hit + parked turn after the failed read)", got)
	}
	if _, err := db.OutboxItem(ctx, "notice:intake:"+in.ID+":preflight-stopped:m2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("terminal page inferred from a failed read: %v", err)
	}
	if _, err := db.OutboxItem(ctx, recoveryKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed read staged a recovery: %v", err)
	}
	wait, err := db.OutboxItem(ctx, "notice:intake:"+in.ID+":preflight-wait:m2")
	if err != nil {
		t.Fatalf("wait feedback missing after the failed read: %v", err)
	}
	var wp store.OutboundPayload
	if err := json.Unmarshal(wait.Payload, &wp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wp.Text, "等待通知送达") {
		t.Fatalf("failed-read path must keep the ordinary wait copy: %s", wp.Text)
	}
	line := findLogLine(t, logs.String(), "preflight recovery lookup failed")
	if !strings.Contains(line, "preflight inject: recovery lookup failed [REDACTED]") ||
		strings.Contains(line, "fixture-private-value") || strings.Contains(line, "end-of-error") {
		t.Fatalf("recovery-read failure log must carry the sanitized bounded cause: %s", line)
	}
	if got, err := db.IntakeByID(ctx, in.ID); err != nil || got.State != StateCollecting || gh.attempts != 0 {
		t.Fatalf("failed read authorized something: intake=%+v err=%v writes=%d", got, err, gh.attempts)
	}

	// Healthy read: the verified terminal branch fires for the same turn
	// under its stable key before any model run.
	svc.processIntake(ctx, in)
	page, pp := pfStoppedPageSQLite(t, db, in.ID, "m2")
	if page.Status != store.OutboxPending || pp.IntakeCard != nil || pp.ReplyTo != in.RootMessageID {
		t.Fatalf("terminal page = %+v %+v, want pending plain text on the topic", page, pp)
	}
	for _, fragment := range []string{
		"投递已终止", "clickvibe-feishu --config", "parked_outbox", "维护人员", noticeKey, in.ID,
	} {
		if !strings.Contains(pp.Text, fragment) {
			t.Fatalf("terminal page missing %q: %s", fragment, pp.Text)
		}
	}
	for _, forbidden := range []string{"等待通知送达", "重新发送", "人工建单", "已超过重试窗口"} {
		if strings.Contains(pp.Text, forbidden) {
			t.Fatalf("terminal page must not contain %q: %s", forbidden, pp.Text)
		}
	}
	findLogLine(t, logs.String(), "phase=preflight:notice-delivery")
	if got := ag.callCount(); got != 2 {
		t.Fatalf("model calls after terminal page = %d, want 2", got)
	}

	// Idempotency: repeating the turn keeps exactly one page, no model call.
	svc.processIntake(ctx, in)
	if page2, pp2 := pfStoppedPageSQLite(t, db, in.ID, "m2"); page2.ID != page.ID || pp2.Text != pp.Text {
		t.Fatal("repeat must dedupe on the stable page key")
	}
	if got := ag.callCount(); got != 2 {
		t.Fatalf("model calls after repeat = %d, want 2", got)
	}
	if _, err := db.OutboxItem(ctx, recoveryKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("terminal park staged a recovery: %v", err)
	}
}
