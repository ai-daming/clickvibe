package intake

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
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

// pfAddUser inserts a user row; created defaults to outside the debounce
// window so processIntake can run immediately.
func pfAddUser(t *testing.T, fs *fakeStore, intakeID, id, sender, text string, handled bool) {
	t.Helper()
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: intakeID, MessageID: id, SenderOpenID: sender, Role: RoleUser,
		Text: text, Handled: handled, CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
}

// pfAddMarker inserts the durable preflight assistant marker exactly as
// recordPreflightNotice persists it.
func pfAddMarker(t *testing.T, fs *fakeStore, intakeID, through, text string) {
	t.Helper()
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: intakeID, MessageID: "preflight:" + through, Role: RoleAssistant,
		Text: text, Intent: assistantIntentPreflight, CreatedAt: time.Now(),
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

// pfValidDraft is a complete-enough draft for the create path.
func pfValidDraft(title string) *Draft {
	return &Draft{Title: title, Goal: "目标", AcceptanceCriteria: "验收标准"}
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
	if _, err := fs.OutboxItem(context.Background(), "notice:intake:"+in.ID+":reply:"+through); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("invalid output must not advance as a reply notice, got %v", err)
	}
	for _, text := range fs.noticeTexts() {
		if !strings.Contains(text, feedback) {
			t.Fatalf("feedback must stay generic, got %q", text)
		}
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
	// An earlier handled clarification: the runner already replied to it in
	// a prior round, but it stays citable evidence for the pending complete.
	pfAddUser(t, fs, in.ID, "m2", "ou_req", diffTurn, true)
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: in.ID, MessageID: "assistant:m2", Role: RoleAssistant,
		Text: "收到，这条差异我记下了", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	pfAddUser(t, fs, in.ID, "m3", "ou_req", "可以了，按这个差异建吧", false)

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
			for _, m := range tc.turns {
				pfAddUser(t, fs, in.ID, m.MessageID, m.SenderOpenID, m.Text, false)
			}

			svc.processIntake(context.Background(), in)

			if ag.callCount() != 1 {
				t.Fatalf("model calls = %d, want 1", ag.callCount())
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
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "还要支持导出Excel", false)

	// Pass 1: crash recovery finishes the original batch only.
	svc.processIntake(context.Background(), in)
	if ag.callCount() != 0 {
		t.Fatalf("model calls = %d, want 0 during resume", ag.callCount())
	}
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
		{Intent: IntentSupplement, Reply: "收到，请描述没被覆盖到的差异"},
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
	pfAddUser(t, fs, in.ID, "m1", "ou_req", "登录的问题帮我看看", false)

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

	// Round 2: post-notice difference keeps collecting (pending preserved).
	pfAddUser(t, fs, in.ID, "m2", "ou_req", "其实还要支持导出Excel，现在的导出只有CSV格式", false)
	svc.processIntake(ctx, in)
	if ag.callCount() != 2 || dedupeCalls != 0 {
		t.Fatalf("round2 calls = %d dedupe = %d, want 2/0", ag.callCount(), dedupeCalls)
	}

	// Round 3: authorization with a grounded difference resumes the normal
	// route: fresh dedupe (not the stale reuse shortcut).
	pfAddUser(t, fs, in.ID, "m3", "ou_req", "可以了，按差异新建吧", false)
	svc.processIntake(ctx, in)
	if dedupeCalls != 1 {
		t.Fatalf("dedupe calls = %d, want 1", dedupeCalls)
	}
	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0 (duplicate question pending)", n)
	}

	// Round 4: the reuse/new answer cites the earlier difference again.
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
		Debounce: time.Millisecond, Agent: ag, GitHub: gh,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, nil
		},
		Store: db, pollInterval: time.Millisecond,
	})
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
	if _, err := db.OutboxItem(context.Background(), "notice:intake:"+in.ID+":preflight:pm1"); err != nil {
		t.Fatalf("resume notice missing from SQLite: %v", err)
	}
	rows, err := db.Messages(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	var markerIntent string
	for _, r := range rows {
		if r.MessageID == "preflight:pm1" {
			markerIntent = r.Intent
		}
		if r.MessageID == "pm1" && !r.Handled {
			t.Fatal("resume must advance the watermark in SQLite")
		}
	}
	if markerIntent != assistantIntentPreflight {
		t.Fatalf("marker intent = %q, want %q (existing schema)", markerIntent, assistantIntentPreflight)
	}

	// A post-notice turn reaches the next batch pending and annotated.
	if _, err := db.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: "pm2", SenderOpenID: "ou_req", Role: RoleUser,
		Text: "还要支持导出Excel，请重新建单", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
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
