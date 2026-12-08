package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// ---------------------------------------------------------------------------
// Offline runner tests for the preflight (already_satisfied) protocol:
// notice persistence and recovery on the existing assistant Message.Intent
// field, authoritative AfterPreflight annotations, pending-complete /
// pending-cancel authorization, and the runner-side validation guard. No
// network: fakes only, processIntake is invoked directly.
// ---------------------------------------------------------------------------

// pfSeedIntake creates a collecting intake row.
func pfSeedIntake(t *testing.T, fs *fakeStore, id string) store.Intake {
	t.Helper()
	in := store.Intake{
		ID: id, Bot: testRoute.Bot, ChatID: testRoute.ChatID,
		Repo: testRoute.Repo, RootMessageID: "om_" + id,
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := fs.CreateIntake(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	return in
}

// pfReceiptAt supplies a backdated admission instant for a confirmed
// delivery receipt in fake-store fixtures: every pfAddUser turn carries a
// source time strictly after it and an admission strictly after the source
// time, so post-receipt turns are deterministically eligible and rejections
// come from content, never from a missing or raced delivery barrier.
func pfReceiptAt() time.Time { return time.Now().Add(-time.Minute) }

// pfAddUser inserts a user row; created defaults to outside the debounce
// window so processIntake can run immediately, and the sender-side Feishu
// source time sits strictly between the backdated receipt anchor and the
// local admission (post-receipt turns are eligible by construction).
func pfAddUser(t *testing.T, fs *fakeStore, intakeID, id, sender, text string, handled bool) {
	t.Helper()
	admittedAt := time.Now().Add(-2 * time.Minute)
	rows, err := fs.Messages(context.Background(), intakeID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Role == RoleAssistant && row.Intent == store.PreflightReceiptIntent {
			admittedAt = time.Now().Add(-time.Second)
		}
	}
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: intakeID, MessageID: id, SenderOpenID: sender, Role: RoleUser,
		Text: text, Handled: handled, CreatedAt: admittedAt, SentAt: admittedAt.Add(-time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
}

// pfBackdateMessage rewinds one stored row's admission time (fixture only:
// the runner itself never backdates) so turns admitted later can carry a
// deterministically later source time without sleeping.
func pfBackdateMessage(t *testing.T, fs *fakeStore, intakeID, messageID string, at time.Time) {
	t.Helper()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for i := range fs.msgs {
		m := &fs.msgs[i]
		if m.IntakeID == intakeID && m.MessageID == messageID {
			m.CreatedAt = at
			return
		}
	}
	t.Fatalf("message %q not found for fixture backdating", messageID)
}

// pfAddMarker inserts the durable preflight assistant marker exactly as
// recordPreflightNotice persists it.
func pfAddMarker(t *testing.T, fs *fakeStore, intakeID, through, text string) {
	t.Helper()
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: intakeID, MessageID: "preflight:" + through, Role: RoleAssistant,
		Text: text, Intent: assistantIntentPreflight, CreatedAt: time.Now().Add(-90 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
}

// pfMessageIntent returns the persisted intent of one message row.
func pfMessageIntent(t *testing.T, fs *fakeStore, intakeID, messageID string) (string, bool) {
	t.Helper()
	rows, err := fs.Messages(context.Background(), intakeID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.MessageID == messageID {
			return r.Intent, true
		}
	}
	return "", false
}

// pfDeliverPreflightNotice simulates confirmed Feishu delivery of a
// preflight notice on the fake store: the notice item is marked sent with
// a remote message id and the atomic handled internal receipt is recorded
// exactly as store.CompleteOutbox commits it in one transaction.
func pfDeliverPreflightNotice(t *testing.T, fs *fakeStore, intakeID, through string) {
	t.Helper()
	key := preflightNoticeKey(intakeID, through)
	fs.mu.Lock()
	sent := false
	for i := range fs.outbox {
		if fs.outbox[i].Key == key {
			fs.outbox[i].Status = store.OutboxSent
			fs.outbox[i].MessageID = "om_notice_" + through
			sent = true
		}
	}
	fs.mu.Unlock()
	if !sent {
		t.Fatalf("preflight notice %q not enqueued before delivery simulation", key)
	}
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: intakeID, MessageID: store.PreflightReceiptMessageID(key),
		Role: RoleAssistant, Intent: store.PreflightReceiptIntent,
		Text: store.PreflightReceiptText, CreatedAt: pfReceiptAt(),
	}); err != nil {
		t.Fatal(err)
	}
}

// pfMarkNoticeDeliveredLegacy marks the notice item sent with a remote id
// WITHOUT the receipt row, modeling a notice confirmed delivered before
// receipts existed (the runner must establish a fresh, never-backdated
// barrier for it).
func pfMarkNoticeDeliveredLegacy(t *testing.T, fs *fakeStore, intakeID, through string) {
	t.Helper()
	key := preflightNoticeKey(intakeID, through)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	sent := false
	for i := range fs.outbox {
		if fs.outbox[i].Key == key {
			fs.outbox[i].Status = store.OutboxSent
			fs.outbox[i].MessageID = "om_notice_" + through
			sent = true
		}
	}
	if !sent {
		t.Fatalf("preflight notice %q not enqueued", key)
	}
}

// pfForceNoticeStatus forces a stored status and remote id on the notice
// item, modeling states the delivery loop only reaches via real sends
// (parked past the deadline) or historical oddities (sent with an empty
// acknowledgement id).
func pfForceNoticeStatus(t *testing.T, fs *fakeStore, intakeID, through, status, messageID string) {
	t.Helper()
	key := preflightNoticeKey(intakeID, through)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	found := false
	for i := range fs.outbox {
		if fs.outbox[i].Key == key {
			fs.outbox[i].Status = status
			fs.outbox[i].MessageID = messageID
			found = true
		}
	}
	if !found {
		t.Fatalf("preflight notice %q not enqueued", key)
	}
}

// pfStampNoticeMarker stamps the journaled dispatch checkpoint marker on
// the notice item's payload, modeling the durable target a real claim
// (BeginExecutionCardPatch) always leaves before a parked row can exist.
func pfStampNoticeMarker(t *testing.T, fs *fakeStore, intakeID, through, target string) {
	t.Helper()
	key := preflightNoticeKey(intakeID, through)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	found := false
	for i := range fs.outbox {
		if fs.outbox[i].Key != key {
			continue
		}
		found = true
		var p store.OutboundPayload
		if err := json.Unmarshal(fs.outbox[i].Payload, &p); err != nil {
			t.Fatalf("notice payload %q: %v", fs.outbox[i].Payload, err)
		}
		p.ExecutionCardPatchMessageID = target
		fs.outbox[i].Payload = mustMarshal(p)
	}
	if !found {
		t.Fatalf("preflight notice %q not enqueued", key)
	}
}

// pfEnqueueNoticeItem persists the durable preflight notice outbox item
// for one batch exactly as enqueuePreflightNotice does — for scenarios
// that seed the marker row directly instead of running the hit pass.
func pfEnqueueNoticeItem(t *testing.T, fs *fakeStore, intakeID, through string) {
	t.Helper()
	in, err := fs.IntakeByID(context.Background(), intakeID)
	if err != nil {
		t.Fatal(err)
	}
	payload := mustMarshal(store.OutboundPayload{Text: "已核对：已支持", ReplyTo: in.RootMessageID,
		IntakeCard: &store.IntakeCard{Anchor: intakeCardKey(intakeID, through), Finished: true}})
	if _, err := fs.EnqueueOutbox(context.Background(), store.Outbox{
		Key: preflightNoticeKey(intakeID, through), Bot: in.Bot, ChatID: in.ChatID,
		RootMessageID: in.RootMessageID, Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
}

// pfSeedDeliveredNotice seeds the marker scenario's notice item and
// simulates its confirmed Feishu delivery (sent with a remote id plus the
// atomic handled internal receipt).
func pfSeedDeliveredNotice(t *testing.T, fs *fakeStore, intakeID, through string) {
	t.Helper()
	pfEnqueueNoticeItem(t, fs, intakeID, through)
	pfDeliverPreflightNotice(t, fs, intakeID, through)
}

// pfAssertTurnNotAfterPreflight asserts the named turn was never annotated
// AfterPreflight and that the internal receipt never reached the prompt.
func pfAssertTurnNotAfterPreflight(t *testing.T, req Request, messageID, why string) {
	t.Helper()
	seen := false
	for _, turn := range req.Turns {
		if turn.MessageID == messageID {
			seen = true
			if turn.AfterPreflight {
				t.Fatalf("%s: turn %s must not be annotated AfterPreflight", why, messageID)
			}
		}
		if strings.Contains(turn.Text, store.PreflightReceiptText) || strings.HasPrefix(turn.MessageID, "preflight-receipt:") {
			t.Fatalf("%s: internal delivery receipt leaked into the prompt: %+v", why, turn)
		}
	}
	if !seen {
		t.Fatalf("%s: turn %s missing from the request", why, messageID)
	}
}

// captureWarnLogs swaps the default slog logger for a bounded capture
// buffer; the previous logger is restored by cleanup.
func captureWarnLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// findLogLine returns the first captured log line containing substr.
func findLogLine(t *testing.T, logs, substr string) string {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, substr) {
			return line
		}
	}
	t.Fatalf("no log line containing %q in:\n%s", substr, logs)
	return ""
}

// failingPreflightStore injects one planned storage failure per named
// backend method, simulating durable preflight persistence failures. The
// injected error carries the raw, unsanitized fixture cause.
type failingPreflightStore struct {
	*fakeStore
	failCalls map[string]int
	cause     string
}

func (f *failingPreflightStore) planned(method string) bool {
	if f.cause == "" {
		f.cause = "preflight inject: storage failure"
	}
	if f.failCalls[method] > 0 {
		f.failCalls[method]--
		return true
	}
	return false
}

func (f *failingPreflightStore) AddMessage(ctx context.Context, m store.Message) (bool, error) {
	if m.Intent == assistantIntentPreflight && f.planned("AddMessage") {
		return false, errors.New(f.cause)
	}
	return f.fakeStore.AddMessage(ctx, m)
}

func (f *failingPreflightStore) SetDuplicate(ctx context.Context, id, key string) error {
	if key == "" && f.planned("SetDuplicate") {
		return errors.New(f.cause)
	}
	return f.fakeStore.SetDuplicate(ctx, id, key)
}

func (f *failingPreflightStore) EnqueueOutbox(ctx context.Context, item store.Outbox) (bool, error) {
	if strings.Contains(item.Key, ":preflight:") && f.planned("EnqueueOutbox") {
		return false, errors.New(f.cause)
	}
	return f.fakeStore.EnqueueOutbox(ctx, item)
}

func (f *failingPreflightStore) MarkMessagesHandled(ctx context.Context, intakeID, through string) error {
	if f.planned("MarkMessagesHandled") {
		return errors.New(f.cause)
	}
	return f.fakeStore.MarkMessagesHandled(ctx, intakeID, through)
}

// failingReceiptStore fails exactly the internal delivery receipt append,
// so the runner cannot verify delivery and must fail closed.
type failingReceiptStore struct {
	*fakeStore
}

func (f *failingReceiptStore) AddMessage(ctx context.Context, m store.Message) (bool, error) {
	if m.Intent == store.PreflightReceiptIntent {
		return false, errors.New("preflight inject: receipt append failed")
	}
	return f.fakeStore.AddMessage(ctx, m)
}

// pfValidDraft is a complete-enough draft for the create path.
func pfValidDraft(title string) *Draft {
	return &Draft{Title: title, Goal: "目标", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "验收标准"}
}

// pfHitResult is a valid already_satisfied result.
func pfHitResult() Result {
	return Result{
		Intent: IntentAlreadySatisfied,
		Reply:  "当前分支已提供导出功能",
		PreflightEvidence: []PreflightEvidence{
			{Path: "web/src/export.ts", Fact: "导出入口已实装，走同一个后端接口"},
		},
	}
}

// pfAssertAnalysisFailure asserts the shared failure-path invariants after
// invalid model output: no GitHub write, intake still collecting, batch
// still unhandled, bounded backoff armed, and exactly the generic durable
// failure feedback (never the model's content, never a reply notice).
func pfAssertAnalysisFailure(t *testing.T, svc *Service, fs *fakeStore, gh *fakeGH, in store.Intake, through, feedback string) {
	t.Helper()
	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0", n)
	}
	if gh.attempts != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0", gh.attempts)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	rows, err := fs.Messages(context.Background(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Role == RoleUser && r.MessageID == through && r.Handled {
			t.Fatalf("batch message %s was advanced despite invalid output", through)
		}
	}
	svc.mu.Lock()
	until, active := svc.failureBackoff[in.ID]
	svc.mu.Unlock()
	if !active || time.Now().After(until) {
		t.Fatalf("failureBackoff not active: now=%v until=%v active=%v", time.Now(), until, active)
	}
	if _, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":analysis-retry:"+through); err != nil {
		t.Fatalf("durable invalid-result feedback missing: %v", err)
	}
	// The failure feedback itself stays generic; preflight notices that
	// legitimately exist alongside it are exempt from this check.
	for _, item := range fs.notices() {
		if !strings.Contains(item.Key, ":analysis-retry:") {
			continue
		}
		var p store.OutboundPayload
		if err := unmarshalPayload(item.Payload, &p); err != nil {
			t.Fatalf("decode retry feedback: %v", err)
		}
		if !strings.Contains(p.Text, feedback) {
			t.Fatalf("feedback must stay generic, got %q", p.Text)
		}
	}
	if _, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":reply:"+through); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("invalid output must not advance as a reply notice, got %v", err)
	}
}

// A valid already_satisfied hit on a plain create request must stop before
// dedupe/promotion: the intake keeps collecting, the durable notice carries
// the reply plus every validated path/fact, and not a single GitHub call —
// not even listing issues — happens.
func TestPreflightHitKeepsCollectingAndNeverListsIssues(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := pfSeedIntake(t, fs, "in_pf_hit")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出 Excel 的功能", false)

	svc.processIntake(context.Background(), in)

	if ag.callCount() != 1 {
		t.Fatalf("model calls = %d, want 1", ag.callCount())
	}
	if ag.calls[0].PendingPreflight {
		t.Fatal("first batch must not be flagged pending preflight")
	}
	if len(gh.cfgDirs) != 0 {
		t.Fatalf("GitHub calls = %d, want none (not even listing issues)", len(gh.cfgDirs))
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	// Batch consumed, notice durable and evidence complete.
	if intent, ok := pfMessageIntent(t, fs, in.ID, "preflight:m1"); !ok || intent != assistantIntentPreflight {
		t.Fatalf("preflight marker intent = %q (ok=%v), want %q", intent, ok, assistantIntentPreflight)
	}
	notices := fs.notices()
	if len(notices) != 1 {
		t.Fatalf("notices = %d, want 1", len(notices))
	}
	if notices[0].Key != "notice:intake:"+in.ID+":preflight:m1" {
		t.Fatalf("notice key = %q", notices[0].Key)
	}
	text := fs.noticeTexts()[0]
	for _, want := range []string{"当前分支已提供导出功能", "web/src/export.ts", "导出入口已实装，走同一个后端接口", "差异", "新建 Issue"} {
		if !strings.Contains(text, want) {
			t.Fatalf("preflight notice missing %q, got %q", want, text)
		}
	}
	var handled int
	fs.mu.Lock()
	for _, m := range fs.msgs {
		if m.IntakeID == in.ID && m.Role == RoleUser && m.Handled {
			handled++
		}
	}
	fs.mu.Unlock()
	if handled != 1 {
		t.Fatalf("handled user rows = %d, want 1", handled)
	}
}

// The pending state is recovered from the latest preflight marker: a
// requester closure cancels; a third-party closure is rejected and leaves
// the intake collecting with the batch unhandled.
func TestPreflightRequesterClosureCancels(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent: IntentCancel, Reply: "好的，不再建单",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
	}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := pfSeedIntake(t, fs, "in_pf_cancel")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我看看这个问题", true)
	pfAddMarker(t, fs, in.ID, "m1", "已核对：已支持")
	// Confirmed delivery: the receipt lands before m2, so m2 is eligible.
	pfSeedDeliveredNotice(t, fs, in.ID, "m1")
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "不用建了，关闭吧", false)

	svc.processIntake(context.Background(), in)

	if ag.callCount() != 1 {
		t.Fatalf("model calls = %d, want 1", ag.callCount())
	}
	if !ag.calls[0].PendingPreflight {
		t.Fatal("pending preflight must be recovered from the marker")
	}
	for _, turn := range ag.calls[0].Turns {
		if turn.MessageID == "m2" && !turn.AfterPreflight {
			t.Fatal("post-notice requester turn must be annotated AfterPreflight")
		}
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCancelled {
		t.Fatalf("intake state = %v (err=%v), want cancelled", got, err)
	}
	if !strings.Contains(strings.Join(fs.noticeTexts(), "|"), "已取消") {
		t.Fatalf("cancellation notice missing, got %v", fs.noticeTexts())
	}
}

// A third-party message can never authorize the pending cancel.
func TestPreflightThirdPartyClosureCannotCancel(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent: IntentCancel, Reply: "那就不建了",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_other",
	}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := pfSeedIntake(t, fs, "in_pf_3rd")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我看看这个问题", true)
	pfAddMarker(t, fs, in.ID, "m1", "已核对：已支持")
	pfSeedDeliveredNotice(t, fs, in.ID, "m1")
	pfAddUser(t, fs, in.ID, "m2", "ou_other", "这个早就有了，关闭吧", false)

	svc.processIntake(context.Background(), in)

	pfAssertAnalysisFailure(t, svc, fs, gh, in, "m2", "没有通过校验")
}

// A post-notice business difference (an earlier, already-handled
// clarification) plus a current requester authorization resumes the normal
// create route: dedupe runs and the issue is created.
func TestPreflightDifferenceThenAuthorizationCreates(t *testing.T) {
	const diffTurn = "其实我们组还要支持导出Excel，现在的导出只有CSV格式，这部分没被覆盖到，请重新建单"
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent: IntentComplete, Reply: "好的，把差异整理成新需求",
		DecisionMessageID: "m3", DecisionSenderOpenID: "ou_req",
		Draft:                        pfValidDraft("导出Excel"),
		PreflightDifference:          "还要支持导出Excel，现在的导出只有CSV格式",
		PreflightDifferenceMessageID: "m2",
	}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := pfSeedIntake(t, fs, "in_pf_diff")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", true)
	pfAddMarker(t, fs, in.ID, "m1", "已核对：已支持")
	// Confirmed delivery happens before the clarification: both m2 and m3
	// are admitted after the receipt and stay citable evidence.
	pfSeedDeliveredNotice(t, fs, in.ID, "m1")
	// An earlier handled clarification: the runner already replied to it in
	// a prior round, but it stays citable evidence for the pending complete.
	pfAddUser(t, fs, in.ID, "m2", "ou_req", diffTurn, true)
	svc.recordScopeReply(t.Context(), &in, "为 Excel 增加导出，请确认。", "m2", scopeIntent)
	deliverFakeScopeByRoot(t, fs, in.RootMessageID, "m2")
	pfAddUser(t, fs, in.ID, "m3", "ou_req", confirmIssueText, false)

	svc.processIntake(context.Background(), in)

	if ag.callCount() != 1 {
		t.Fatalf("model calls = %d, want 1", ag.callCount())
	}
	if !ag.calls[0].PendingPreflight {
		t.Fatal("pending preflight must stay armed across supplement rounds")
	}
	for _, turn := range ag.calls[0].Turns {
		if turn.MessageID == "m2" && (!turn.AfterPreflight || !turn.Handled) {
			t.Fatalf("handled clarification turn = %+v, want AfterPreflight+handled", turn)
		}
	}
	if n := gh.createCount(); n != 1 {
		t.Fatalf("CreateIssue calls = %d, want 1", n)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StatePromoted {
		t.Fatalf("intake state = %v (err=%v), want promoted", got, err)
	}
}

// No promotion for unverifiable authorizations: generic-only, third-party
// and stale (pre-notice) citations, a missing difference, malformed or
// missing preflight evidence or reply, and invalid output all take the
// analysis-failure path with safe state and generic failure feedback.
func TestPreflightRejectsUnverifiableAuthorizations(t *testing.T) {
	const markerText = "已核对：当前分支已支持"
	tests := []struct {
		name    string
		turns   []store.Message
		result  Result
		through string
	}{
		{
			name: "generic confirmation citation",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "好的，可以了，开始吧"},
			},
			result: Result{
				Intent: IntentComplete, Reply: "好的",
				DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
				Draft: pfValidDraft("x"), PreflightDifference: "好的",
				PreflightDifferenceMessageID: "m2",
			},
			through: "m2",
		},
		{
			// Exact F1 regression: a verbatim whole-message citation of the
			// ack-prefixed combination "嗯，好的，可以了，开始吧" is still only a
			// generic authorization, never a business difference.
			name: "generic combination citation",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "嗯，好的，可以了，开始吧"},
			},
			result: Result{
				Intent: IntentComplete, Reply: "好的",
				DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
				Draft: pfValidDraft("x"), PreflightDifference: "嗯，好的，可以了，开始吧",
				PreflightDifferenceMessageID: "m2",
			},
			through: "m2",
		},
		{
			// Styled variant: interjections, exclamations and decorations
			// (「」～！ punctuation, repeated acks) collapse to the same
			// whole-token protocol noise under the shallow field split.
			name: "styled generic combination citation",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "「嗯嗯，收到收到！哦好的～行，可以了，开始吧！！」"},
			},
			result: Result{
				Intent: IntentComplete, Reply: "好的",
				DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
				Draft: pfValidDraft("x"), PreflightDifference: "「嗯嗯，收到收到！哦好的～行，可以了，开始吧！！」",
				PreflightDifferenceMessageID: "m2",
			},
			through: "m2",
		},
		{
			name: "third-party citation",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_other", Text: "这个其实早就有了，别建了"},
				{MessageID: "m3", SenderOpenID: "ou_req", Text: "嗯，可以了，建吧"},
			},
			result: Result{
				Intent: IntentComplete, Reply: "好的",
				DecisionMessageID: "m3", DecisionSenderOpenID: "ou_req",
				Draft: pfValidDraft("x"), PreflightDifference: "这个其实早就有了",
				PreflightDifferenceMessageID: "m2",
			},
			through: "m3",
		},
		{
			name: "stale pre-notice citation",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "可以了，建吧"},
			},
			result: Result{
				Intent: IntentComplete, Reply: "好的",
				DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
				Draft: pfValidDraft("x"), PreflightDifference: "帮我加一个导出功能",
				PreflightDifferenceMessageID: "m1",
			},
			through: "m2",
		},
		{
			name: "missing difference",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "可以了，建吧"},
			},
			result: Result{
				Intent: IntentComplete, Reply: "好的",
				DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
				Draft: pfValidDraft("x"),
			},
			through: "m2",
		},
		{
			name: "missing evidence",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "那算了，就按已满足关闭吧"},
			},
			result:  Result{Intent: IntentAlreadySatisfied, Reply: "已经满足了"},
			through: "m2",
		},
		{
			name: "malformed evidence path",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "那算了，就按已满足关闭吧"},
			},
			result: Result{
				Intent: IntentAlreadySatisfied, Reply: "已经满足了",
				PreflightEvidence: []PreflightEvidence{{Path: "/etc/passwd", Fact: "fact"}},
			},
			through: "m2",
		},
		{
			name: "missing reply",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "什么情况？"},
			},
			result: Result{
				Intent:            IntentAlreadySatisfied,
				PreflightEvidence: []PreflightEvidence{{Path: "web/src/export.ts", Fact: "已实装"}},
			},
			through: "m2",
		},
		{
			name: "unknown intent with evidence",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "可以了，建吧"},
			},
			result: Result{
				Intent: "thinking", Reply: "嗯",
				PreflightEvidence: []PreflightEvidence{{Path: "web/src/export.ts", Fact: "已实装"}},
			},
			through: "m2",
		},
		{
			name: "evidence on a non-preflight intent",
			turns: []store.Message{
				{MessageID: "m2", SenderOpenID: "ou_req", Text: "可以了，建吧"},
			},
			result: Result{
				Intent: IntentComplete, Reply: "好的",
				DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
				Draft:             pfValidDraft("x"),
				PreflightEvidence: []PreflightEvidence{{Path: "web/src/export.ts", Fact: "已实装"}},
			},
			through: "m2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeStore()
			ag := &fakeAgent{results: []Result{tc.result}}
			gh := &fakeGH{}
			svc, _, _ := newTestService(t, fs, ag, gh)

			in := pfSeedIntake(t, fs, "in_pf_bad")
			pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", true)
			pfAddMarker(t, fs, in.ID, "m1", markerText)
			// Confirmed delivery: every rejection below must come from the
			// case's own defect (authorship, turn order, phrase matching,
			// result shape), not from a missing delivery barrier.
			pfSeedDeliveredNotice(t, fs, in.ID, "m1")
			for _, m := range tc.turns {
				pfAddUser(t, fs, in.ID, m.MessageID, m.SenderOpenID, m.Text, false)
			}

			svc.processIntake(context.Background(), in)

			if ag.callCount() != 1 {
				t.Fatalf("model calls = %d, want 1", ag.callCount())
			}
			for _, turn := range ag.calls[0].Turns {
				if turn.MessageID == tc.through && !turn.AfterPreflight {
					t.Fatalf("test decision %s needs to pass the timing gate", tc.through)
				}
			}
			pfAssertAnalysisFailure(t, svc, fs, gh, in, tc.through, "没有通过校验")
		})
	}
}

type invalidJSONAgent struct{ fakeAgent }

func (a *invalidJSONAgent) Intake(context.Context, Request) (Result, error) {
	var res Result
	err := parseBoundedJSON([]byte(`{"intent":"already_satisfied","private-model-value":true}`), &res)
	return res, err
}

func TestPreflightInvalidJSONGetsFastFailureFeedback(t *testing.T) {
	fs, gh := newFakeStore(), &fakeGH{}
	svc, _, _ := newTestService(t, fs, &invalidJSONAgent{}, gh)
	in := pfSeedIntake(t, fs, "in_pf_bad_json")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "开始吧", false)

	svc.processIntake(context.Background(), in)

	pfAssertAnalysisFailure(t, svc, fs, gh, in, "m1", "本轮分析未完成")
	for _, notice := range fs.noticeTexts() {
		if strings.Contains(notice, "private-model-value") {
			t.Fatalf("model output appeared in user feedback: %q", notice)
		}
	}
}

// rawOutputAgent replays one exact raw model stdout payload per Intake call
// through the shared parseBoundedJSON boundary and validateIntakeResult,
// wrapping fresh errors exactly like PiAgent.Intake ("pi intake: %w").
type rawOutputAgent struct {
	mu      sync.Mutex
	outputs []string
	calls   []Request
}

func (a *rawOutputAgent) Intake(_ context.Context, req Request) (Result, error) {
	a.mu.Lock()
	a.calls = append(a.calls, req)
	i := len(a.calls) - 1
	var raw string
	if i < len(a.outputs) {
		raw = a.outputs[i]
	}
	a.mu.Unlock()
	var res Result
	if perr := parseBoundedJSON([]byte(raw), &res); perr != nil {
		// The parser error must be fresh and chain-free, so the phase wrap
		// below can never resurface raw model or decoder text.
		if errors.Unwrap(perr) != nil {
			return Result{}, fmt.Errorf("pi intake: parser error retains a decoder chain")
		}
		return Result{}, fmt.Errorf("pi intake: %w", perr)
	}
	if err := validateIntakeResult(&res, req); err != nil {
		return Result{}, fmt.Errorf("pi intake: %w", err)
	}
	return res, nil
}

func (a *rawOutputAgent) Dedupe(context.Context, DedupeRequest) (DedupeResult, error) {
	return DedupeResult{}, nil
}

func (a *rawOutputAgent) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

// TestPreflightRawModelOutputLeaksNowhere drives the REAL runner failure
// path for every model-controlled rejection class at the parse/validation
// boundary (unknown top-level and nested fields, the syntax error character,
// the decoder type-error field path, an unsupported fence label, a value
// truncated before completion, invalid intent, invalid duplicate choice)
// and asserts:
//   - the captured slog warning carries only the static category and the
//     exact numeric position — every unique model-controlled marker and the
//     synthetic conversation text are absent from logs AND durable feedback;
//   - the intake keeps collecting with the batch unhandled (no silent
//     close), no GitHub writes happen, and the generic retry feedback is
//     the only durable reply.
func TestPreflightRawModelOutputLeaksNowhere(t *testing.T) {
	const chatMarker = "机密需求内容M7X"
	classes := []struct {
		name     string
		raw      string
		category string // static diagnostic category expected in the log line
		offset   int64  // exact numeric position; -1 = unpositioned category
		markers  []string
		dupKey   string // duplicate issue key seeded before processing
	}{
		{
			name:     "unknown top-level field",
			raw:      `{"intent":"already_satisfied","private-model-value":"` + chatMarker + `"}`,
			category: "output contains unknown fields",
			offset:   76,
			markers:  []string{"private-model-value", chatMarker},
		},
		{
			name:     "unknown nested field",
			raw:      `{"intent":"complete","issue_draft":{"title":"t","goal":"g","NESTED-LEAK-k3":1}}`,
			category: "output contains unknown fields",
			offset:   79,
			markers:  []string{"NESTED-LEAK-k3"},
		},
		{
			name:     "syntax error character",
			raw:      `{"intent": "hold" BADCHAR-Z9 }`,
			category: "output is not valid JSON",
			offset:   19,
			markers:  []string{"BADCHAR-Z9", "invalid character"},
		},
		{
			name:     "type error field path",
			raw:      `{"intent":"hold","duplicate_issue":"NOTATYPE-p5"}`,
			category: "output JSON does not match the result schema",
			offset:   48,
			markers:  []string{"NOTATYPE-p5", "duplicate_issue"},
		},
		{
			name:     "unsupported fence label",
			raw:      "```fence-leak-label-f2\n{\"intent\":\"hold\"}\n```",
			category: "unsupported code fence label",
			offset:   -1,
			markers:  []string{"fence-leak-label-f2"},
		},
		{
			name:     "unexpected EOF",
			raw:      `{"intent":"` + chatMarker,
			category: "output ended before a complete JSON value",
			offset:   32,
			markers:  []string{chatMarker},
		},
		{
			name:     "invalid intent",
			raw:      `{"intent":"SNEAKY-INTENT-9f","reply":"假装正常回复"}`,
			category: "invalid intent",
			offset:   -1,
			markers:  []string{"SNEAKY-INTENT-9f", "假装正常回复"},
		},
		{
			name:     "invalid duplicate choice",
			raw:      `{"intent":"supplement","reply":"r","duplicate_choice":"SNEAKY-CHOICE-2d"}`,
			category: "invalid duplicate_choice",
			offset:   -1,
			markers:  []string{"SNEAKY-CHOICE-2d"},
			dupKey:   "1b-coach/mr-1b#7",
		},
	}
	for _, tc := range classes {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureWarnLogs(t)
			fs, gh := newFakeStore(), &fakeGH{}
			ag := &rawOutputAgent{outputs: []string{tc.raw}}
			svc, _, _ := newTestService(t, fs, ag, gh)

			in := pfSeedIntake(t, fs, "in_pf_raw_leak")
			pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我做："+chatMarker, false)
			if tc.dupKey != "" {
				if err := fs.SetDuplicate(context.Background(), in.ID, tc.dupKey); err != nil {
					t.Fatal(err)
				}
			}

			svc.processIntake(context.Background(), in)

			if ag.callCount() != 1 {
				t.Fatalf("model calls = %d, want 1", ag.callCount())
			}
			// Shared failure invariants: safe feedback, collecting state,
			// unhandled batch, no GitHub writes, backoff armed.
			pfAssertAnalysisFailure(t, svc, fs, gh, in, "m1", "本轮分析未完成")
			// No silent close: no preflight marker row was recorded.
			rows, err := fs.Messages(context.Background(), in.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if strings.HasPrefix(r.MessageID, "preflight:") {
					t.Fatalf("invalid output must not record a preflight marker: %+v", r)
				}
			}

			// The analysis-failure warning keeps the phase prefix and the
			// static category plus the exact numeric position (when the
			// decoder provides one), and none of the model-controlled
			// markers or the conversation text reach logs or feedback.
			wantLog := tc.category
			if tc.offset >= 0 {
				wantLog += fmt.Sprintf(" (near byte %d of the extracted JSON payload)", tc.offset)
			}
			logText := logs.String()
			line := findLogLine(t, logText, "intake analysis failed")
			if !strings.Contains(line, "pi intake: "+wantLog) {
				t.Fatalf("log line lost the static category/position, want %q: %q", wantLog, line)
			}
			for _, leak := range append(tc.markers, chatMarker) {
				if strings.Contains(logText, leak) {
					t.Fatalf("logs leak %q:\n%s", leak, logText)
				}
				for _, notice := range fs.noticeTexts() {
					if strings.Contains(notice, leak) {
						t.Fatalf("durable feedback leaks %q: %q", leak, notice)
					}
				}
			}
		})
	}
}

// Partial persistence: when only the durable marker row survived (crash
// between the marker write and the notice enqueue/watermark advance), the
// next pass must resume the exact original batch — re-enqueue the same text
// under the same dedupe key and advance the watermark — without re-running
// the model. A regular (complete) result on replay can never bypass the
// persisted hit, and a second pass stays idempotent.
func TestPreflightNoticeResumeAfterPartialPersistence(t *testing.T) {
	const noticeText = "已核对：当前分支已支持，请确认关闭或描述差异"
	fs := newFakeStore()
	// Trap: if the model were re-run it would try to create an issue.
	ag := &fakeAgent{results: []Result{{
		Intent: IntentComplete, Reply: "好的，建单",
		DecisionMessageID: "m1", DecisionSenderOpenID: "ou_req",
		Draft: pfValidDraft("x"),
	}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := pfSeedIntake(t, fs, "in_pf_resume")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", false)
	pfAddMarker(t, fs, in.ID, "m1", noticeText)

	svc.processIntake(context.Background(), in)

	if ag.callCount() != 0 {
		t.Fatalf("model calls = %d, want 0 (resume must not re-run the model)", ag.callCount())
	}
	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0", n)
	}
	item, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":preflight:m1")
	if err != nil {
		t.Fatalf("resume notice missing: %v", err)
	}
	text := fs.noticeTexts()[0]
	if text != noticeText {
		t.Fatalf("resume notice text = %q, want the exact persisted text %q", text, noticeText)
	}
	_ = item
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	rows, err := fs.Messages(context.Background(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.MessageID == "m1" && !r.Handled {
			t.Fatal("resume must advance the original batch watermark")
		}
	}
	// Idempotent: a second pass re-enqueues nothing and never calls the model.
	svc.processIntake(context.Background(), in)
	if ag.callCount() != 0 {
		t.Fatalf("model calls after second pass = %d, want 0", ag.callCount())
	}
	if n := len(fs.noticeTexts()); n != 1 {
		t.Fatalf("notices = %d, want 1 (dedupe key)", n)
	}
}

// Recovery must resume only the exact original batch: newer messages that
// arrived during the crash window stay unhandled and reach the next model
// batch annotated AfterPreflight with the pending state armed.
func TestPreflightResumeKeepsNewerMessagesForNextBatch(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: IntentSupplement, Reply: "请描述没被覆盖到的差异"}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := pfSeedIntake(t, fs, "in_pf_resume2")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", false)
	pfAddMarker(t, fs, in.ID, "m1", "已核对：已支持")

	// Pass 1: crash recovery finishes the original batch only.
	svc.processIntake(context.Background(), in)
	if ag.callCount() != 0 {
		t.Fatalf("model calls = %d, want 0 during resume", ag.callCount())
	}
	// Confirmed delivery of the resumed notice happens before the next
	// requester turn is admitted: the receipt is the eligibility barrier.
	pfDeliverPreflightNotice(t, fs, in.ID, "m1")
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "还要支持导出Excel", false)
	rows, err := fs.Messages(context.Background(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.MessageID == "m2" && r.Handled {
			t.Fatal("resume must not take newer messages")
		}
	}

	// Pass 2: the newer message forms the next batch with the pending state.
	svc.processIntake(context.Background(), in)
	if ag.callCount() != 1 {
		t.Fatalf("model calls = %d, want 1", ag.callCount())
	}
	req := ag.calls[0]
	if !req.PendingPreflight {
		t.Fatal("pending preflight must stay armed after recovery")
	}
	for _, turn := range req.Turns {
		if turn.MessageID == "m2" && !turn.AfterPreflight {
			t.Fatal("post-notice turn must be annotated AfterPreflight")
		}
		if turn.MessageID == "m1" && turn.AfterPreflight {
			t.Fatal("pre-notice turn must never be annotated AfterPreflight")
		}
	}
	// The supplement reply keeps the blank intent: the preflight stays pending.
	if intent, ok := pfMessageIntent(t, fs, in.ID, "assistant:m2"); !ok || intent != "" {
		t.Fatalf("supplement row intent = %q (ok=%v), want blank (pending kept)", intent, ok)
	}
}

// A pending duplicate selection from before the preflight is reset when the
// hit is recorded, so the changed scope goes through fresh dedupe and the
// later reuse/new answer validates as a normal (non-pending) round.
func TestPreflightResetsStaleDuplicateSelectionAndRedupes(t *testing.T) {
	fs := newFakeStore()
	dedupeCalls := 0
	ag := &fakeAgent{results: []Result{
		pfHitResult(),
		{Intent: IntentSupplement, Reply: "请核对差异", ScopeRestatement: "本次为 Excel 增加导出。"},
		{
			Intent: IntentComplete, Reply: "好的，整理成新需求",
			DecisionMessageID: "m3", DecisionSenderOpenID: "ou_req",
			Draft:                        pfValidDraft("导出Excel"),
			PreflightDifference:          "还要支持导出Excel，现在的导出只有CSV格式",
			PreflightDifferenceMessageID: "m2",
		},
		{
			Intent: IntentComplete, Reply: "好的，新建",
			DecisionMessageID: "m4", DecisionSenderOpenID: "ou_req",
			Draft:                        pfValidDraft("导出Excel"),
			DuplicateChoice:              DupChoiceNew,
			PreflightDifferenceMessageID: "m2",
			PreflightDifference:          "还要支持导出Excel，现在的导出只有CSV格式",
		},
	}}
	ag.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
		dedupeCalls++
		return DedupeResult{DuplicateIssue: 7}, nil
	}
	gh := &fakeGH{issues: []IssueRef{{Number: 7, Title: "similar", URL: "https://github.com/1b-coach/mr-1b/issues/7"}}}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := pfSeedIntake(t, fs, "in_pf_dup")
	// A duplicate question was pending before the preflight hit.
	if err := fs.SetDuplicate(context.Background(), in.ID, "1b-coach/mr-1b#7"); err != nil {
		t.Fatal(err)
	}
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "修复登录按钮问题", false)

	ctx := context.Background()
	// Round 1: preflight hit resets the stale duplicate selection.
	svc.processIntake(ctx, in)
	if ag.callCount() != 1 {
		t.Fatalf("round1 model calls = %d, want 1", ag.callCount())
	}
	got, err := fs.IntakeByID(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DuplicateIssueKey != "" {
		t.Fatalf("duplicate key = %q, want reset before the preflight notice", got.DuplicateIssueKey)
	}
	if _, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":preflight:m1"); err != nil {
		t.Fatalf("preflight notice missing: %v", err)
	}
	// The notice is delivered before the post-notice rounds: every later
	// authorization round is admitted after the delivery receipt.
	pfDeliverPreflightNotice(t, fs, in.ID, "m1")

	// Round 2: post-notice difference keeps collecting (pending preserved).
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "其实还要支持导出Excel，现在的导出只有CSV格式", false)
	svc.processIntake(ctx, in)
	if ag.callCount() != 2 || dedupeCalls != 0 {
		t.Fatalf("round2 calls = %d dedupe = %d, want 2/0", ag.callCount(), dedupeCalls)
	}

	// Round 3: authorization with a grounded difference resumes the normal
	// route: fresh dedupe (not the stale reuse shortcut).
	deliverFakeScopeByRoot(t, fs, in.RootMessageID, "m2")
	pfAddUser(t, fs, in.ID, "m3", "ou_req", confirmIssueText, false)
	svc.processIntake(ctx, in)
	if dedupeCalls != 1 {
		t.Fatalf("dedupe calls = %d, want 1", dedupeCalls)
	}
	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0 (duplicate question pending)", n)
	}

	// Round 4: the reuse/new answer cites the earlier difference again.
	deliverFakeScopeByRoot(t, fs, in.RootMessageID, "m3")
	pfAddUser(t, fs, in.ID, "m4", "ou_req", "新建", false)
	svc.processIntake(ctx, in)
	if n := gh.createCount(); n != 1 {
		t.Fatalf("CreateIssue calls = %d, want 1", n)
	}
	got, err = fs.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StatePromoted {
		t.Fatalf("intake state = %v (err=%v), want promoted", got, err)
	}
}

// The preflight marker round-trips the real SQLite schema: resume works
// across a fresh service (restart), and post-notice turns arrive annotated.
func TestPreflightMarkerSurvivesRestartSQLite(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	// Trap: if the model were re-run during resume it would try to create.
	ag := &fakeAgent{results: []Result{{
		Intent: IntentComplete, Reply: "好的，建单",
		DecisionMessageID: "pm1", DecisionSenderOpenID: "ou_req",
		Draft: pfValidDraft("x"),
	}}}
	gh := &fakeGH{}
	attDir := t.TempDir()
	svc := New(Options{
		Routes: []config.Route{testRoute}, AttachmentDir: attDir,
		Debounce: 0, Agent: ag, GitHub: gh, DefaultBranch: fixtureDefaultBranch,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, nil
		},
		Store: db, pollInterval: time.Millisecond,
	})
	// New normalizes a zero debounce to its default; disable it AFTER New
	// so batches run immediately with no sleeps.
	svc.opts.Debounce = 0
	in := store.Intake{
		ID: "in_sq", Bot: testRoute.Bot, ChatID: testRoute.ChatID,
		Repo: testRoute.Repo, RootMessageID: "om_sq",
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := db.CreateIntake(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: "pm1", SenderOpenID: "ou_req", Role: RoleUser,
		Text: "帮我加一个导出功能", CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	const noticeText = "已核对：当前分支已支持"
	if _, err := db.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: "preflight:pm1", Role: RoleAssistant,
		Text: noticeText, Intent: assistantIntentPreflight, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Fresh service (restart): resume without the model.
	svc.processIntake(ctx, in)
	if ag.callCount() != 0 {
		t.Fatalf("model calls = %d, want 0 during resume", ag.callCount())
	}
	// Confirmed delivery through the REAL completion path: the atomic
	// handled internal receipt is committed by store.CompleteOutbox itself.
	if err := db.CompleteOutbox(ctx, "notice:intake:"+in.ID+":preflight:pm1", "om_pf_1"); err != nil {
		t.Fatalf("complete preflight notice: %v", err)
	}
	// Rewind the receipt to the fixed backdated anchor so pm2's source time
	// is deterministically after the confirmed delivery without sleeping.
	pfBackdateSQLiteReceipt(t, db, in.ID, "pm1", pfReceiptAt())
	if _, err := db.OutboxItem(context.Background(), "notice:intake:"+in.ID+":preflight:pm1"); err != nil {
		t.Fatalf("resume notice missing from SQLite: %v", err)
	}
	rows, err := db.Messages(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	var markerIntent string
	var receiptSeen bool
	for _, r := range rows {
		if r.MessageID == "preflight:pm1" {
			markerIntent = r.Intent
		}
		if r.Intent == store.PreflightReceiptIntent && r.Handled {
			receiptSeen = true
		}
		if r.MessageID == "pm1" && !r.Handled {
			t.Fatal("resume must advance the watermark in SQLite")
		}
	}
	if markerIntent != assistantIntentPreflight {
		t.Fatalf("marker intent = %q, want %q (existing schema)", markerIntent, assistantIntentPreflight)
	}
	if !receiptSeen {
		t.Fatal("confirmed delivery must persist the atomic handled receipt row")
	}

	// A post-notice turn reaches the next batch pending and annotated,
	// admitted through the real Submit path with a sender-side source time.
	pfSubmitSQLiteTurn(t, svc, in, "pm2", "还要支持导出Excel，请重新建单", time.Now())
	ag.results = []Result{{Intent: IntentSupplement, Reply: "请明确差异"}}
	svc.processIntake(ctx, in)
	if ag.callCount() != 1 {
		t.Fatalf("model calls = %d, want 1", ag.callCount())
	}
	if !ag.calls[0].PendingPreflight {
		t.Fatal("pending preflight must be recovered in SQLite")
	}
	for _, turn := range ag.calls[0].Turns {
		if turn.MessageID == "pm2" && !turn.AfterPreflight {
			t.Fatal("post-notice turn must be annotated AfterPreflight")
		}
	}
}

// ---------------------------------------------------------------------------
// F2 delivery barrier: both COMPLETE and CANCEL require an eligible
// requester decision admitted strictly after the confirmed delivery of the
// specific preflight notice. The receipt committed by store.CompleteOutbox
// is the position barrier; queued-before-delivery turns stay ineligible
// forever; everything unproven fails closed. Real SQLite throughout.
// ---------------------------------------------------------------------------

// pfBarrierSQLite opens a real store, runs the preflight hit for m1 and
// returns the pieces the barrier scenarios share.
func pfBarrierSQLite(t *testing.T, ag *fakeAgent, gh *fakeGH, intakeID string) (*Service, *store.Store, store.Intake) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc, _, _ := newTestService(t, db, ag, gh)
	// The debounce is disabled entirely after New: batches run immediately
	// with no sleeps, and every clock anchor is set explicitly (backdated
	// receipt via db.Change, source times via Service.Submit).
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
	svc.processIntake(ctx, in)
	if ag.callCount() != 1 {
		t.Fatalf("model calls = %d, want 1 (preflight hit)", ag.callCount())
	}
	item, err := db.OutboxItem(ctx, preflightNoticeKey(in.ID, "m1"))
	if err != nil || item.Status != store.OutboxPending {
		t.Fatalf("notice item = %+v (err=%v), want pending", item, err)
	}
	return svc, db, in
}

// pfBackdateSQLiteReceipt rewinds the confirmed delivery receipt's
// admission time (fixture only: the runner itself never backdates) so
// turns admitted afterwards carry source times strictly after the receipt
// without sleeping. Goes through db.Change like every store mutation.
func pfBackdateSQLiteReceipt(t *testing.T, db *store.Store, intakeID, through string, at time.Time) {
	t.Helper()
	receiptID := store.PreflightReceiptMessageID(preflightNoticeKey(intakeID, through))
	if err := db.Change(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(
			"UPDATE intake_messages SET created_at=? WHERE intake_id=? AND message_id=?",
			at.UnixMilli(), intakeID, receiptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// pfSubmitSQLiteTurn admits one requester turn through the REAL intake
// path (Service.Submit), carrying an explicit sender-side Feishu source
// time so the persisted sent_at payload exercises the eligibility gate.
// The debounce is disabled, so no sleeping is needed.
func pfSubmitSQLiteTurn(t *testing.T, svc *Service, in store.Intake, id, text string, sentAt time.Time) {
	t.Helper()
	msg := feishu.Message{
		MessageID: id, SenderOpenID: in.RequesterOpenID,
		ChatID: testRoute.ChatID, RootID: in.RootMessageID,
		Text: text, CreatedAt: sentAt,
	}
	if err := svc.Submit(context.Background(), testRoute, msg); err != nil {
		t.Fatal(err)
	}
}

// A requester turn already QUEUED before the preflight notice was confirmed
// delivered stays ineligible even though it is processed after delivery; a
// fresh reply after the delivery receipt authorizes the pending COMPLETE,
// and the combination-plus-grounded-difference turn (F1) carries a citable
// business difference. The internal receipt never reaches the prompt.
func TestPreflightBarrierSQLiteCompleteIntent(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, db, in := pfBarrierSQLite(t, ag, gh, "in_bar_c")

	// Queued while the notice was still pending delivery (source time now,
	// admitted before the receipt row ever exists).
	const queuedDifference = "还要支持 UTF-16 编码，请新建 Issue"
	pfSubmitSQLiteTurn(t, svc, in, "m2", queuedDifference, time.Now())
	// Confirmed delivery through the REAL completion path: the atomic
	// receipt lands strictly after m2's admission, then is rewound to the
	// fixed backdated anchor so every later Submit carries a source time
	// strictly after the confirmed delivery without sleeping.
	if err := db.CompleteOutbox(context.Background(), preflightNoticeKey(in.ID, "m1"), "om_pf_1"); err != nil {
		t.Fatal(err)
	}
	pfBackdateSQLiteReceipt(t, db, in.ID, "m1", pfReceiptAt())
	// Fresh reply after the delivery receipt: ack-decorated combination
	// go-ahead plus a literally grounded business difference in one message.
	pfSubmitSQLiteTurn(t, svc, in, "m3", "嗯，好的，可以了，开始吧，另外还要支持 GBK 编码的导出", time.Now())

	seedSQLiteScope(t, svc, db, in, "m3")
	pfSubmitSQLiteTurn(t, svc, in, "m4", "按刚才说的范围建 Issue", time.Now())

	// A fresh decision cannot authorize a difference admitted before delivery.
	ag.results = append(ag.results, Result{
		Intent: IntentComplete, Reply: "好的，把差异整理成新需求",
		DecisionMessageID: "m4", DecisionSenderOpenID: "ou_req",
		Draft:                        pfValidDraft("导出UTF-16"),
		PreflightDifference:          queuedDifference,
		PreflightDifferenceMessageID: "m2",
	})
	svc.processIntake(context.Background(), in)
	got, err := db.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting || gh.attempts != 0 {
		t.Fatalf("queued citation authorized promotion: intake=%+v err=%v write attempts=%d", got, err, gh.attempts)
	}
	svc.clearFailure(in.ID)
	svc.processIntake(context.Background(), in)
	if ag.callCount() != 2 {
		t.Fatalf("invalid citation retried unchanged batch: model calls = %d", ag.callCount())
	}

	// A new clarification and a delivered scope give the owner a fresh
	// decision to authorize. The earlier, eligible difference stays citable.
	pfSubmitSQLiteTurn(t, svc, in, "m5", "GBK 导出适用于桌面客户端", time.Now())
	seedSQLiteScope(t, svc, db, in, "m5")
	pfSubmitSQLiteTurn(t, svc, in, "m6", confirmIssueText, time.Now())

	ag.results = append(ag.results, Result{
		Intent: IntentComplete, Reply: "好的，把差异整理成新需求",
		DecisionMessageID: "m6", DecisionSenderOpenID: "ou_req",
		Draft:                        pfValidDraft("导出GBK"),
		PreflightDifference:          "另外还要支持 GBK 编码的导出",
		PreflightDifferenceMessageID: "m3",
	})
	svc.processIntake(context.Background(), in)

	if ag.callCount() != 3 {
		t.Fatalf("model calls = %d, want 3", ag.callCount())
	}
	req := ag.calls[2]
	for _, turn := range req.Turns {
		switch turn.MessageID {
		case "m3":
			if !turn.AfterPreflight {
				t.Fatal("fresh post-receipt reply must be annotated AfterPreflight")
			}
		case "m2":
			if turn.AfterPreflight {
				t.Fatal("turn queued before the confirmed delivery must stay ineligible")
			}
		}
		if strings.Contains(turn.Text, store.PreflightReceiptText) {
			t.Fatalf("internal delivery receipt leaked into the prompt: %+v", turn)
		}
	}
	if n := gh.createCount(); n != 1 {
		t.Fatalf("CreateIssue calls = %d, want 1", n)
	}
	got, err = db.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StatePromoted {
		t.Fatalf("intake state = %v (err=%v), want promoted", got, err)
	}
}

// The same barrier for the CANCEL intent: a queued-before-delivery closure
// is refused; a fresh post-receipt closure cancels.
func TestPreflightBarrierSQLiteCancelIntent(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, db, in := pfBarrierSQLite(t, ag, gh, "in_bar_x")

	pfSubmitSQLiteTurn(t, svc, in, "m2", "不用建了，关闭吧", time.Now())
	if err := db.CompleteOutbox(context.Background(), preflightNoticeKey(in.ID, "m1"), "om_pf_1"); err != nil {
		t.Fatal(err)
	}
	pfBackdateSQLiteReceipt(t, db, in.ID, "m1", pfReceiptAt())
	pfSubmitSQLiteTurn(t, svc, in, "m3", "好的，不用建了，关闭吧", time.Now())

	// The model must not be able to lift the queued closure past the
	// barrier: citing m2 fails validation and nothing is cancelled.
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	if ag.callCount() != 2 {
		t.Fatalf("model calls = %d, want 2", ag.callCount())
	}
	pfAssertTurnNotAfterPreflight(t, ag.calls[1], "m2", "queued closure")
	got, err := db.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want still collecting", got, err)
	}
	if n := gh.attempts; n != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0", n)
	}

	// A fresh post-receipt closure cancels.
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m3", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	got, err = db.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCancelled {
		t.Fatalf("intake state = %v (err=%v), want cancelled", got, err)
	}
}

// Fail closed on the EMPTY-ACK shape: a notice completed without a remote
// message id never proves delivery, so even a fresh reply cannot authorize.
func TestPreflightBarrierSQLiteEmptyAckFailsClosed(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, db, in := pfBarrierSQLite(t, ag, gh, "in_bar_ack")

	if err := db.CompleteOutbox(context.Background(), preflightNoticeKey(in.ID, "m1"), ""); err != nil {
		t.Fatal(err)
	}
	pfSubmitSQLiteTurn(t, svc, in, "m2", "不用建了，关闭吧", time.Now())

	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	pfAssertTurnNotAfterPreflight(t, ag.calls[1], "m2", "empty-ack notice")
	got, err := db.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want still collecting", got, err)
	}
}

// The sender-side source-time gate on real SQLite: the debounce is
// disabled, the confirmed receipt is rewound to a fixed anchor, and every
// admission goes through the real Service.Submit. Every unverifiable shape
// (missing/malformed CreateTime normalized to zero, exact-millisecond tie
// with the receipt, future/impossible stamps, delayed redelivery admitted
// after the receipt, duplicate replay keeping the first stamp) must never
// annotate the turn, never close, never create, and leave the existing
// analysis-retry feedback carrying the resend guidance for each
// ineligible batch — while a strictly newer source time still authorizes
// the closure.
func TestPreflightBarrierSQLiteSentAtEligibilityGate(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	svc, db, in := pfBarrierSQLite(t, ag, gh, "in_bar_sentat")
	ctx := context.Background()

	if err := db.CompleteOutbox(ctx, preflightNoticeKey(in.ID, "m1"), "om_pf_1"); err != nil {
		t.Fatal(err)
	}
	receiptAt := pfReceiptAt()
	pfBackdateSQLiteReceipt(t, db, in.ID, "m1", receiptAt)

	cancelCiting := func(messageID string) Result {
		return Result{
			Intent: IntentCancel, Reply: "好的，不建了",
			DecisionMessageID: messageID, DecisionSenderOpenID: "ou_req",
		}
	}
	assertIneligible := func(turnID, decisionID, why string) {
		t.Helper()
		calls := ag.callCount()
		pfAssertTurnNotAfterPreflight(t, ag.calls[calls-1], turnID, why)
		got, err := db.IntakeByID(ctx, in.ID)
		if err != nil || got.State != StateCollecting {
			t.Fatalf("%s: intake state = %v (err=%v), want still collecting", why, got, err)
		}
		if n := gh.attempts; n != 0 {
			t.Fatalf("%s: GitHub write attempts = %d, want 0", why, n)
		}
		// The existing analysis-retry feedback, keyed by the latest decision
		// id, must carry the resend guidance for timing/eligibility failures.
		item, err := db.OutboxItem(ctx, "notice:intake:"+in.ID+":analysis-retry:"+decisionID)
		if err != nil || !strings.Contains(string(item.Payload), "重新发送") {
			t.Fatalf("%s: analysis-retry feedback missing resend guidance (err=%v payload=%s)", why, err, item.Payload)
		}
	}

	// Missing or malformed CreateTime normalizes to zero: unknown source
	// time can never prove post-delivery provenance.
	pfSubmitSQLiteTurn(t, svc, in, "m_zero", "不用建了，关闭吧", time.Time{})
	ag.results = append(ag.results, cancelCiting("m_zero"))
	svc.processIntake(ctx, in)
	assertIneligible("m_zero", "m_zero", "zero normalized stamp")

	// Exact-millisecond tie with the receipt fails the strictly-after rule.
	pfSubmitSQLiteTurn(t, svc, in, "m_tie", "不用建了，关闭吧", receiptAt)
	ag.results = append(ag.results, cancelCiting("m_tie"))
	svc.processIntake(ctx, in)
	assertIneligible("m_tie", "m_tie", "receipt-tied stamp")

	// Future/impossible stamps are demoted to unknown on read.
	pfSubmitSQLiteTurn(t, svc, in, "m_future", "不用建了，关闭吧", time.Now().Add(time.Hour))
	ag.results = append(ag.results, cancelCiting("m_future"))
	svc.processIntake(ctx, in)
	assertIneligible("m_future", "m_future", "future stamp")
	for _, r := range mustRows(t, db, in.ID) {
		if r.MessageID == "m_future" && !r.SentAt.IsZero() {
			t.Fatalf("future stamp must read back unknown, got %v", r.SentAt)
		}
	}

	// Delayed redelivery: sent BEFORE the confirmed delivery (stale stamp)
	// but admitted AFTER it — the position gate alone would pass this.
	pfSubmitSQLiteTurn(t, svc, in, "m_delayed", "不用建了，关闭吧", receiptAt.Add(-2*time.Second))
	ag.results = append(ag.results, cancelCiting("m_delayed"))
	svc.processIntake(ctx, in)
	assertIneligible("m_delayed", "m_delayed", "delayed CANCEL")

	// Delayed COMPLETE: the decision turn is fresh and eligible, but the
	// cited difference predates the delivery, so the citation fails and
	// nothing is created; rejection must come from the stale citation,
	// not from the decision turn's own eligibility.
	pfSubmitSQLiteTurn(t, svc, in, "m_stale_diff", "还要支持导出CSV之外的Excel格式，请重新建单", receiptAt.Add(-time.Second))
	pfSubmitSQLiteTurn(t, svc, in, "m_fresh_ok", "好的，按这个差异建吧", time.Now())
	ag.results = append(ag.results, Result{
		Intent: IntentComplete, Reply: "好的，把差异整理成新需求",
		DecisionMessageID: "m_fresh_ok", DecisionSenderOpenID: "ou_req",
		Draft:                        pfValidDraft("导出Excel"),
		PreflightDifference:          "还要支持导出CSV之外的Excel格式，请重新建单",
		PreflightDifferenceMessageID: "m_stale_diff",
	})
	svc.processIntake(ctx, in)
	// The cited stale difference is flagged; the feedback is keyed by the
	// fresh decision id (the batch tail), which itself stays eligible.
	assertIneligible("m_stale_diff", "m_fresh_ok", "delayed COMPLETE citation")
	for _, turn := range ag.calls[ag.callCount()-1].Turns {
		if turn.MessageID == "m_fresh_ok" && !turn.AfterPreflight {
			t.Fatal("fresh decision turn must stay eligible; rejection must come from the stale citation")
		}
	}
	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0 after every ineligible shape", n)
	}

	// Delayed COMPLETE where the same delayed turn serves as BOTH the
	// decision and the verbatim substantive quote: its source time is one
	// millisecond before the confirmed delivery, so neither the decision
	// tag nor the citation can be established. Nothing closes, nothing is
	// created, and the analysis-retry feedback (keyed by the latest
	// decision id) carries the resend guidance.
	pfSubmitSQLiteTurn(t, svc, in, "m_delayed_complete", "还要支持导出CSV之外的Excel格式，请重新建单", receiptAt.Add(-time.Millisecond))
	ag.results = append(ag.results, Result{
		Intent: IntentComplete, Reply: "好的，把差异整理成新需求",
		DecisionMessageID: "m_delayed_complete", DecisionSenderOpenID: "ou_req",
		Draft:                        pfValidDraft("导出Excel"),
		PreflightDifference:          "还要支持导出CSV之外的Excel格式，请重新建单",
		PreflightDifferenceMessageID: "m_delayed_complete",
	})
	svc.processIntake(ctx, in)
	assertIneligible("m_delayed_complete", "m_delayed_complete", "delayed COMPLETE decision+quote")

	// Duplicate replay with a different sent time keeps the FIRST stamp:
	// the replay is a no-op and cannot upgrade eligibility.
	stale := receiptAt.Add(-3 * time.Second)
	pfSubmitSQLiteTurn(t, svc, in, "m_dup", "不用建了，关闭吧", stale)
	pfSubmitSQLiteTurn(t, svc, in, "m_dup", "不用建了，关闭吧", time.Now())
	var dupSeen int
	for _, r := range mustRows(t, db, in.ID) {
		if r.MessageID == "m_dup" {
			dupSeen++
			if r.SentAt.UnixMilli() != stale.UnixMilli() {
				t.Fatalf("replayed row stamp = %v, want the first stamp %v", r.SentAt, stale)
			}
		}
	}
	if dupSeen != 1 {
		t.Fatalf("replayed rows = %d, want exactly 1 (idempotency)", dupSeen)
	}
	ag.results = append(ag.results, cancelCiting("m_dup"))
	svc.processIntake(ctx, in)
	assertIneligible("m_dup", "m_dup", "replayed stamp")

	// Positive: a strictly newer source time authorizes the closure.
	pfSubmitSQLiteTurn(t, svc, in, "m_new", "刚看到了，不用建了，关闭吧", time.Now())
	ag.results = append(ag.results, cancelCiting("m_new"))
	svc.processIntake(ctx, in)
	for _, turn := range ag.calls[ag.callCount()-1].Turns {
		if turn.MessageID == "m_new" && !turn.AfterPreflight {
			t.Fatal("strictly newer source time must be annotated AfterPreflight")
		}
	}
	got, err := db.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StateCancelled {
		t.Fatalf("intake state = %v (err=%v), want cancelled with a provable stamp", got, err)
	}
	if n := gh.attempts; n != 0 {
		t.Fatalf("GitHub write attempts = %d, want 0 (cancel never creates)", n)
	}
}

// mustRows reads the full conversation from the real store.
func mustRows(t *testing.T, db *store.Store, intakeID string) []store.Message {
	t.Helper()
	rows, err := db.Messages(context.Background(), intakeID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// Fail closed on a notice PARKED past the retry deadline: the delivery is
// unproven forever, so a fresh reply cannot authorize either intent. The
// missing recovery is staged exactly once for the parked legacy row, and
// the timing feedback rides the plain text path under the wait key — the
// operator copy only appears once the recovery row itself expires.
func TestPreflightBarrierParkedNoticeFailsClosed(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	fs := newFakeStore()
	svc, _, _ := newTestService(t, fs, ag, gh)
	in := pfSeedIntake(t, fs, "in_bar_park")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", false)
	svc.processIntake(context.Background(), in)
	pfForceNoticeStatus(t, fs, in.ID, "m1", store.OutboxParked, "")
	// Model the journaled dispatch checkpoint a real park always leaves.
	pfStampNoticeMarker(t, fs, in.ID, "m1", "om_card_target")
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "不用建了，关闭吧", false)

	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	if n := gh.createCount(); n != 0 || gh.attempts != 0 {
		t.Fatalf("GitHub writes = %d/%d, want 0/0", gh.createCount(), gh.attempts)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want still collecting", got, err)
	}
	svc.mu.Lock()
	backoffArmed := !svc.failureBackoff[in.ID].IsZero()
	svc.mu.Unlock()
	if !backoffArmed {
		t.Fatal("bounded backoff must stay armed on the wait feedback path")
	}
	// The recovery is staged exactly once for the parked legacy row.
	recoveryKey := store.PreflightRecoveryKey(in.ID, "m1")
	if item, err := fs.OutboxItem(context.Background(), recoveryKey); err != nil {
		t.Fatalf("recovery row missing: %v", err)
	} else if item.Status != store.OutboxPending {
		t.Fatalf("recovery row = %+v, want pending", item)
	}
	// The feedback rides the plain text path under the wait key and asks to
	// wait for the evidence notice — no operator path, no resend ask, and
	// no analysis-retry row for a parked notice.
	feedback, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":preflight-wait:m2")
	if err != nil {
		t.Fatalf("wait feedback missing: %v", err)
	}
	var fp store.OutboundPayload
	if err := json.Unmarshal(feedback.Payload, &fp); err != nil {
		t.Fatal(err)
	}
	if fp.IntakeCard != nil || !strings.Contains(fp.Text, "等待通知送达") {
		t.Fatalf("wait feedback = %+v, want plain text asking to wait", fp)
	}
	if strings.Contains(fp.Text, "重新发送") || strings.Contains(fp.Text, "--status") {
		t.Fatalf("wait feedback must neither resend nor page the operator: %s", fp.Text)
	}
	if _, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":analysis-retry:m2"); !errors.Is(err, errNotFound) {
		t.Fatalf("analysis-retry staged on the parked path: %v", err)
	}
}

// A notice confirmed delivered before receipts existed (legacy sent-with-id
// row) gets a FRESH, never-backdated barrier: turns already stored stay
// ineligible; only admissions after the receipt establish authorization.
func TestPreflightBarrierLegacyNoticeFreshBarrierWithoutBackdating(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	fs := newFakeStore()
	svc, _, _ := newTestService(t, fs, ag, gh)
	in := pfSeedIntake(t, fs, "in_bar_legacy")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", false)
	svc.processIntake(context.Background(), in)
	// Delivered before receipts existed; the requester already answered
	// while the receipt was still missing.
	pfMarkNoticeDeliveredLegacy(t, fs, in.ID, "m1")
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "不用建了，关闭吧", false)

	// First pass after the upgrade: establishes the fresh barrier at the
	// tail — m2 predates it and must not authorize.
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	pfAssertAnalysisFailure(t, svc, fs, gh, in, "m2", "没有通过校验")
	if intent, ok := pfMessageIntent(t, fs, in.ID, store.PreflightReceiptMessageID(preflightNoticeKey(in.ID, "m1"))); !ok || intent != store.PreflightReceiptIntent {
		t.Fatalf("legacy receipt row = %q (ok=%v), want %q", intent, ok, store.PreflightReceiptIntent)
	}

	// A turn admitted after the receipt authorizes: the session recovers
	// with one fresh confirmation instead of deadlocking. The fixture
	// backdates the runner-generated receipt (the runner itself never
	// backdates anything) so m3's sender-side source time is
	// deterministically after the confirmed delivery.
	pfBackdateMessage(t, fs, in.ID,
		store.PreflightReceiptMessageID(preflightNoticeKey(in.ID, "m1")), pfReceiptAt())
	pfAddUser(t, fs, in.ID, "m3", "ou_req", "刚看到了，不用建了，关闭吧", false)
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m3", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCancelled {
		t.Fatalf("intake state = %v (err=%v), want cancelled", got, err)
	}
}

// Storage failure while establishing the legacy receipt: fail closed, keep
// the batch pending with backoff, no create; the next healthy pass recovers.
func TestPreflightBarrierReceiptFailureFailsClosed(t *testing.T) {
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	gh := &fakeGH{}
	fs := newFakeStore()
	wrapped := &failingReceiptStore{fakeStore: fs}
	svc, _, _ := newTestService(t, wrapped, ag, gh)
	in := pfSeedIntake(t, fs, "in_bar_rcfail")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", false)
	svc.processIntake(context.Background(), in)
	pfMarkNoticeDeliveredLegacy(t, fs, in.ID, "m1")
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "不用建了，关闭吧", false)

	logs := captureWarnLogs(t)
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_req",
	})
	svc.processIntake(context.Background(), in)
	// The failed receipt leaves the notice unproven: the timing feedback is
	// the WAIT copy on the plain text wait key (not the proven analysis-retry
	// card), and nothing is cancelled.
	if n := gh.createCount(); n != 0 || gh.attempts != 0 {
		t.Fatalf("GitHub writes = %d/%d, want 0/0", gh.createCount(), gh.attempts)
	}
	got, gerr := fs.IntakeByID(context.Background(), in.ID)
	if gerr != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want still collecting", got, gerr)
	}
	wait, werr := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":preflight-wait:m2")
	if werr != nil {
		t.Fatalf("wait feedback missing: %v", werr)
	}
	var wp store.OutboundPayload
	if err := json.Unmarshal(wait.Payload, &wp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wp.Text, "等待通知送达") {
		t.Fatalf("wait feedback copy wrong: %s", wp.Text)
	}
	line := findLogLine(t, logs.String(), "preflight delivery receipt could not be established")
	if !strings.Contains(line, "receipt append failed") {
		t.Fatalf("sanitized cause missing from log: %s", line)
	}
	if _, ok := pfMessageIntent(t, fs, in.ID, store.PreflightReceiptMessageID(preflightNoticeKey(in.ID, "m1"))); ok {
		t.Fatal("failed receipt append must not leave a partial row")
	}

	// Recovery on a healthy store: the receipt is established at the tail
	// (never backdated), so m3 — already admitted before it — still cannot
	// authorize. The pass proves nothing was cancelled and the receipt row
	// finally exists.
	svc2, _, _ := newTestService(t, fs, ag, gh)
	pfAddUser(t, fs, in.ID, "m3", "ou_req", "刚看到了，不用建了，关闭吧", false)
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m3", DecisionSenderOpenID: "ou_req",
	})
	svc2.processIntake(context.Background(), in)
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want still collecting (receipt lands after m3)", got, err)
	}
	if _, ok := pfMessageIntent(t, fs, in.ID, store.PreflightReceiptMessageID(preflightNoticeKey(in.ID, "m1"))); !ok {
		t.Fatal("healthy recovery must establish the receipt row")
	}

	// A turn admitted after the recovered receipt authorizes; the fixture
	// backdates the recovered receipt so m4's source time is provably after
	// the confirmed delivery.
	pfBackdateMessage(t, fs, in.ID,
		store.PreflightReceiptMessageID(preflightNoticeKey(in.ID, "m1")), pfReceiptAt())
	pfAddUser(t, fs, in.ID, "m4", "ou_req", "再确认一次，不用建了，关闭吧", false)
	ag.results = append(ag.results, Result{
		Intent: IntentCancel, Reply: "好的，不建了",
		DecisionMessageID: "m4", DecisionSenderOpenID: "ou_req",
	})
	svc2.processIntake(context.Background(), in)
	got, err = fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCancelled {
		t.Fatalf("intake state = %v (err=%v), want cancelled after recovery", got, err)
	}
}

// A literally grounded real difference rides on the same turn as an
// ack-prefixed punctuation-joined combination of go-ahead formulas: the
// business content keeps the difference citable and the create path
// proceeds (F1 positive).
func TestPreflightGroundedCombinationDifferenceCreates(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)
	in := pfSeedIntake(t, fs, "in_pf_combo")
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", true)
	pfAddMarker(t, fs, in.ID, "m1", "已核对：已支持")
	pfSeedDeliveredNotice(t, fs, in.ID, "m1")
	const message = "嗯，好的，可以了，开始吧，另外还要支持 GBK 编码的导出"
	pfAddUser(t, fs, in.ID, "m2", "ou_req", message, false)
	svc.recordScopeReply(t.Context(), &in, "核对导出 GBK 的范围。", "m2", scopeIntent)
	deliverFakeScopeByRoot(t, fs, in.RootMessageID, "m2")
	pfAddUser(t, fs, in.ID, "m3", "ou_req", confirmIssueText, false)

	ag.results = []Result{{
		Intent: IntentComplete, Reply: "好的，把差异整理成新需求",
		DecisionMessageID: "m3", DecisionSenderOpenID: "ou_req",
		Draft:                        pfValidDraft("导出GBK"),
		PreflightDifference:          message,
		PreflightDifferenceMessageID: "m2",
	}}
	svc.processIntake(context.Background(), in)

	if n := gh.createCount(); n != 1 {
		t.Fatalf("CreateIssue calls = %d, want 1", n)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StatePromoted {
		t.Fatalf("intake state = %v (err=%v), want promoted", got, err)
	}
}

// ---------------------------------------------------------------------------
// F3: the four durable preflight persistence failures are logged with their
// phase and the existing single-line redacted bounded sanitizer, keeping
// backoff, replay recovery and no-create behavior intact.
// ---------------------------------------------------------------------------

func TestPreflightStorageFailuresLogRedactedPhaseAndRecover(t *testing.T) {
	const secret = "ghp_sup3rsecret"
	cause := "write failed " + secret + " via https://api.github.com/repos/x\nsecond line"
	phases := []struct {
		name          string
		phase         string
		method        string
		seedDuplicate bool
		// replayResume marks phases whose recovery finishes the original
		// batch from the persisted marker without re-running the model.
		replayResume bool
	}{
		{name: "marker append", phase: "preflight:marker", method: "AddMessage"},
		{name: "duplicate reset", phase: "preflight:duplicate-reset", method: "SetDuplicate", seedDuplicate: true, replayResume: true},
		{name: "notice enqueue", phase: "preflight:notice-enqueue", method: "EnqueueOutbox", seedDuplicate: true, replayResume: true},
		{name: "watermark advance", phase: "preflight:watermark", method: "MarkMessagesHandled", seedDuplicate: true, replayResume: true},
	}
	for _, tc := range phases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GH_TOKEN", secret)
			fs := newFakeStore()
			wrapped := &failingPreflightStore{fakeStore: fs, failCalls: map[string]int{tc.method: 1}, cause: cause}
			ag := &fakeAgent{results: []Result{pfHitResult()}}
			gh := &fakeGH{}
			svc, _, _ := newTestService(t, wrapped, ag, gh)
			in := pfSeedIntake(t, fs, "in_pf_f3")
			if tc.seedDuplicate {
				if err := fs.SetDuplicate(context.Background(), in.ID, "1b-coach/mr-1b#7"); err != nil {
					t.Fatal(err)
				}
			}
			pfAddUser(t, fs, in.ID, "m1", "ou_req", "帮我加一个导出功能", false)

			logs := captureWarnLogs(t)
			svc.processIntake(context.Background(), in)

			line := findLogLine(t, logs.String(), "phase="+tc.phase)
			if !strings.Contains(line, "[REDACTED]") || !strings.Contains(line, "[URL]") {
				t.Fatalf("cause not sanitized: %s", line)
			}
			if strings.Contains(line, secret) || strings.Contains(line, "api.github.com") {
				t.Fatalf("secret or raw URL leaked into the log: %s", line)
			}
			if !strings.Contains(line, "second line") {
				t.Fatalf("underlying cause dropped: %s", line)
			}
			// Single-line record: the newline was collapsed into a space.
			if strings.Count(logs.String(), "write failed") != 1 {
				t.Fatalf("cause spread over multiple lines: %q", logs.String())
			}
			if n := gh.createCount(); n != 0 {
				t.Fatalf("CreateIssue calls = %d, want 0", n)
			}
			got, err := fs.IntakeByID(context.Background(), in.ID)
			if err != nil || got.State != StateCollecting {
				t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
			}
			svc.mu.Lock()
			until, active := svc.failureBackoff[in.ID]
			svc.mu.Unlock()
			if !active || time.Now().After(until) {
				t.Fatalf("failureBackoff not active: now=%v until=%v active=%v", time.Now(), until, active)
			}
			rows, err := fs.Messages(context.Background(), in.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.MessageID == "m1" && r.Handled {
					t.Fatalf("batch advanced despite the %s failure", tc.phase)
				}
			}

			// Recovery: the injected failure is over. Phases after the
			// marker recover from the persisted marker WITHOUT re-running
			// the model; a failed marker append re-runs the next batch.
			wrapped.failCalls = map[string]int{}
			if tc.replayResume {
				svc.processIntake(context.Background(), in)
				if ag.callCount() != 1 {
					t.Fatalf("model calls after recovery = %d, want 1 (replay must not re-run the model)", ag.callCount())
				}
			} else {
				ag.results = append(ag.results, pfHitResult())
				svc.processIntake(context.Background(), in)
				if ag.callCount() != 2 {
					t.Fatalf("model calls after recovery = %d, want 2", ag.callCount())
				}
			}
			if _, err := fs.OutboxItem(context.Background(), preflightNoticeKey(in.ID, "m1")); err != nil {
				t.Fatalf("recovery notice missing: %v", err)
			}
			freshRows, err := fs.Messages(context.Background(), in.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range freshRows {
				if r.MessageID == "m1" && !r.Handled {
					t.Fatal("recovery must advance the watermark")
				}
			}
			if tc.seedDuplicate {
				got, err = fs.IntakeByID(context.Background(), in.ID)
				if err != nil || got.DuplicateIssueKey != "" {
					t.Fatalf("duplicate key = %q (err=%v), want reset on recovery", got.DuplicateIssueKey, err)
				}
			}
			svc.mu.Lock()
			_, stillActive := svc.failureBackoff[in.ID]
			svc.mu.Unlock()
			if stillActive {
				t.Fatal("recovery must clear the failure backoff")
			}
		})
	}
}
