package intake

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

type scopeDeliveryReadFailure struct{ *fakeStore }

func (f scopeDeliveryReadFailure) OutboxItem(ctx context.Context, key string) (store.Outbox, error) {
	if strings.HasSuffix(key, ":scope:scope") {
		return store.Outbox{}, errors.New("local scope delivery read failed\nAuthorization: Bearer secret-fixture")
	}
	return f.fakeStore.OutboxItem(ctx, key)
}

func TestRunnerScopeDeliveryReadFailureIsRedactedAndCannotAuthorize(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
	fs, gh := newFakeStore(), &fakeGH{}
	ag := &fakeAgent{}
	s, _, _ := newTestService(t, scopeDeliveryReadFailure{fs}, ag, gh)
	in := pfSeedIntake(t, fs, "scope-read-failure")
	pfAddUser(t, fs, in.ID, "scope", in.RequesterOpenID, "修复导出按钮", false)
	s.recordScopeReply(t.Context(), &in, "修复导出按钮。请回复确认建单。", "scope", scopeIntent)
	deliverFakeScopeByRoot(t, fs, in.RootMessageID, "scope")
	at := time.Now().Add(-time.Second)
	if _, err := fs.AddMessage(t.Context(), store.Message{
		IntakeID: in.ID, MessageID: "confirmation", SenderOpenID: in.RequesterOpenID,
		Role: RoleUser, Text: confirmIssueText, SentAt: at, CreatedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	s.processIntake(t.Context(), in)
	output := logs.String()
	if ag.callCount() != 1 || ag.calls[0].phase != phaseDiscussion || len(gh.cfgDirs) != 0 ||
		!strings.Contains(output, "需求确认") || !strings.Contains(output, "local scope delivery read failed") ||
		strings.Contains(output, "secret-fixture") || strings.Count(output, "\n") != 1 {
		t.Fatalf("scope receipt read failure: calls=%+v GitHub=%v logs=%q", ag.calls, gh.cfgDirs, output)
	}
}

func TestDirectCreateRequiresExplicitUnquotedCommand(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"请新建 Issue：把网页控制台的 logo 换成新版", true},
		{"Create an issue: fix broken export button", true},
		{"Create an issue: fix the export dialog that does not open", true},
		{"Create an issue: fix the export dialog but do not open a new tab", true},
		{"请新建 Issue：修复用户不能创建共享链接的问题", true},
		{"请新建 Issue：新增 PDF 导出，但不创建新服务", true},
		{"把网页控制台的 logo 换成新版", false},
		{"创建 Issue", false},
		{"请新建 Issue：继续", false},
		{"继续", false},
		{"不要新建 Issue：修复导出按钮", false},
		{"请新建 Issue：修复导出按钮，不要建单", false},
		{"他说「请新建 Issue：修复导出按钮」", false},
		{"「请新建 Issue：修复导出按钮」", false},
		{"> Create an issue: fix broken export button", false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if got := directCreate(tc.text); got != tc.want {
				t.Fatalf("direct create = %v, want %v", got, tc.want)
			}
		})
	}
}

// scopeConfirmation only accepts whole normalized replies. Near misses,
// quoted, negated or extended variants must stay in conversation.
func TestScopeConfirmationAcceptsOnlyDocumentedWholeReplies(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{confirmIssueText, true},
		{"确认建单。", true},
		{"按刚才说的范围建 Issue", true},
		{"按刚才说的范围建 issue", true},
		{"确认创建 issue", true},
		{"就按这个范围建单", true},
		{"按这个范围新建 issue", true},
		{"confirm issue creation", true},
		{"请确认建单", false},
		{"确认建单吧", false},
		{"确认建单前请补充截图", false},
		{"「确认建单」", false},
		{"不要按刚才说的范围建 Issue", false},
		{"按刚才说的范围建 Issue 吧", false},
		{"好的，按刚才说的范围建 Issue", false},
		{"按刚才说的范围建 Issue，另外换个标题", false},
		{"按刚才说的范围建", false},
		{"按这个范围建 issue", false},
		{"先按刚才说的范围建 issue", false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if got := scopeConfirmation(tc.text); got != tc.want {
				t.Fatalf("scopeConfirmation(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

func TestRunnerDirectCreateVetoAndAuthorization(t *testing.T) {
	const direct = "请新建 Issue：修复导出按钮"
	for _, tc := range []struct {
		name, first, follow string
		other, veto, create bool
	}{
		{name: "direct", first: direct, create: true},
		{name: "original veto", first: direct + "，但先不要创建 Issue", veto: true},
		{name: "Chinese defer", first: direct + "，等我确认后再建单", veto: true},
		{name: "Chinese soft hold", first: direct + "，先缓缓，等我确认后再建", veto: true},
		{name: "Chinese do not file", first: direct + "，但别急着开单", veto: true},
		{name: "Chinese implicit object", first: direct + "（暂时别真的建）", veto: true},
		{name: "Chinese no creation yet", first: direct + "但先不创建", veto: true},
		{name: "English direct", first: "Create an issue: fix the export button", create: true},
		{name: "English defer", first: "Create an issue: fix the export button, but hold off filing until I confirm", veto: true},
		{name: "English curly apostrophe", first: "Create an issue: fix the export button, but don’t open it yet", veto: true},
		{name: "English wait", first: "Create an issue: fix the export button. Actually, wait until tomorrow", veto: true},
		{name: "English implicit object", first: "Create an issue: fix the export button but don't open yet", veto: true},
		{name: "later veto", first: direct, follow: "先不要创建 Issue", veto: true},
		{name: "veto followed by pace", first: direct + "，但先不要创建 Issue", follow: "继续", veto: true},
		{name: "material supplement", first: direct, follow: "还要支持 PDF 导出"},
		{name: "another sender", first: direct, other: true},
		{name: "quoted", first: "「" + direct + "」"},
		{name: "generic", first: "请新建 Issue：继续"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, gh := newFakeStore(), &fakeGH{}
			ag := &fakeAgent{results: []Result{{
				Intent: IntentComplete, DecisionMessageID: "m1", DecisionSenderOpenID: "ou_req",
				Draft: pfValidDraft("修复导出按钮"),
			}}}
			s, _, _ := newTestService(t, fs, ag, gh)
			in := pfSeedIntake(t, fs, "veto")
			sender := in.RequesterOpenID
			if tc.other {
				sender = "another-user"
			}
			pfAddUser(t, fs, in.ID, "m1", sender, tc.first, false)
			if tc.follow != "" {
				pfAddUser(t, fs, in.ID, "m2", in.RequesterOpenID, tc.follow, false)
			}
			s.processIntake(t.Context(), in)
			s.processIntake(t.Context(), in)
			if ag.callCount() != 1 || (ag.calls[0].phase == phaseSummary) != tc.create ||
				(gh.createCount() == 1) != tc.create || (!tc.create && len(gh.cfgDirs) != 0) {
				t.Fatalf("authorization mismatch: calls=%+v creates=%d GitHub=%v", ag.calls, gh.createCount(), gh.cfgDirs)
			}
			if tc.veto {
				got, err := fs.IntakeByID(t.Context(), in.ID)
				notices := strings.Join(fs.noticeTexts(), "\n")
				if err != nil || got.State != StateCollecting || !strings.Contains(notices, "暂不建单") ||
					!strings.Contains(notices, "核对范围") || ag.calls[0].checkRepo {
					t.Fatalf("veto result: state=%+v err=%v notices=%q", got, err, notices)
				}
			}
		})
	}
}

func TestScopeAuthorizationBarriers(t *testing.T) {
	for _, confirmation := range []string{confirmIssueText, "按刚才说的范围建 Issue"} {
		t.Run(confirmation, func(t *testing.T) {
			checkScopeAuthorizationBarriers(t, confirmation)
		})
	}
}

func checkScopeAuthorizationBarriers(t *testing.T, confirmation string) {
	t.Helper()
	for _, scenario := range []string{
		"delivered", "queued", "parked", "sent empty", "missing receipt", "sent before receipt",
		"admitted before receipt", "unrelated assistant reply", "non-owner decision", "older decision",
		"attachment-only supplement", "handled third-party supplement", "attachment on confirmation",
		"scope snapshot superseded during inference", "quoted confirmation", "negated confirmation", "unknown time",
		"preflight pending delivery", "confirmation admitted before preflight receipt",
	} {
		t.Run(scenario, func(t *testing.T) {
			fs, gh := newFakeStore(), &fakeGH{}
			ag := &fakeAgent{results: []Result{
				{Intent: IntentComplete, DecisionMessageID: "owner", DecisionSenderOpenID: "ou_req", Draft: pfValidDraft("更换 Logo")},
			}}
			s, _, _ := newTestService(t, fs, ag, gh)
			in := pfSeedIntake(t, fs, "scope-"+scenario)
			at := time.Now().Add(-time.Minute)
			add := func(m store.Message) {
				t.Helper()
				m.IntakeID = in.ID
				if m.CreatedAt.IsZero() {
					m.CreatedAt = at.Add(10 * time.Second)
				}
				if _, err := fs.AddMessage(t.Context(), m); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "preflight pending delivery" || scenario == "confirmation admitted before preflight receipt" {
				pfAddUser(t, fs, in.ID, "preflight-input", in.RequesterOpenID, "请更新网页 Logo", true)
				pfAddMarker(t, fs, in.ID, "preflight-input", "已核对：桌面 Logo 已更新")
			}
			add(store.Message{MessageID: "logo", Role: RoleUser, SenderOpenID: in.RequesterOpenID,
				Text: "把网页控制台的 logo 换成新版", Handled: true})
			if scenario == "scope snapshot superseded during inference" {
				add(store.Message{MessageID: "race", Role: RoleUser, SenderOpenID: "ou_other",
					Text: "另外把按钮换成新版", Handled: true})
			}
			s.recordScopeReply(t.Context(), &in, "本次只换 logo。请核对后回复确认建单。", "logo", scopeIntent)
			key := "notice:intake:" + in.ID + ":scope:logo"
			status, remoteID := store.OutboxSent, "remote-scope"
			switch scenario {
			case "queued":
				status = store.OutboxPending
			case "parked":
				status = store.OutboxParked
			case "sent empty":
				remoteID = ""
			}
			fs.outbox[0].Status, fs.outbox[0].MessageID = status, remoteID
			receipt := func() {
				add(store.Message{MessageID: store.IntakeScopeReceiptMessageID(key), Role: RoleAssistant,
					Intent: store.IntakeScopeReceiptIntent, CreatedAt: at})
			}
			switch scenario {
			case "admitted before receipt", "missing receipt":
			default:
				receipt()
			}
			owner := store.Message{MessageID: "owner", Role: RoleUser, SenderOpenID: in.RequesterOpenID,
				Text: confirmation, SentAt: at.Add(time.Second)}
			switch scenario {
			case "sent before receipt":
				owner.SentAt = at.Add(-time.Second)
			case "unknown time":
				owner.SentAt = time.Time{}
			case "unrelated assistant reply":
				add(store.Message{MessageID: "assistant:unrelated", Role: RoleAssistant, Text: "我记下了另一个问题。"})
			case "attachment-only supplement", "handled third-party supplement":
				add(store.Message{MessageID: "other-file", Role: RoleUser, SenderOpenID: "ou_other",
					Handled: scenario == "handled third-party supplement"})
				if err := fs.AddAttachment(t.Context(), store.Attachment{IntakeID: in.ID, MessageID: "other-file", FileName: "new-logo.png"}); err != nil {
					t.Fatal(err)
				}
			case "attachment on confirmation":
				if err := fs.AddAttachment(t.Context(), store.Attachment{IntakeID: in.ID, MessageID: "owner", FileName: "new-logo.png"}); err != nil {
					t.Fatal(err)
				}
			case "non-owner decision":
				owner.SenderOpenID = "ou_other"
			case "quoted confirmation":
				owner.Text = "「" + confirmation + "」"
			case "negated confirmation":
				owner.Text = "不要" + confirmation
			}
			add(owner)
			if scenario == "preflight pending delivery" {
				pfEnqueueNoticeItem(t, fs, in.ID, "preflight-input")
			}
			if scenario == "confirmation admitted before preflight receipt" {
				pfSeedDeliveredNotice(t, fs, in.ID, "preflight-input")
			}
			if scenario == "admitted before receipt" {
				receipt()
			}
			if scenario == "older decision" {
				add(store.Message{MessageID: "hold", Role: RoleUser, SenderOpenID: in.RequesterOpenID, Text: "等等"})
			}
			s.processIntake(t.Context(), in)
			want := scenario == "delivered"
			if ag.callCount() != 1 || (ag.calls[0].phase == phaseSummary) != want ||
				(gh.createCount() == 1) != want || (!want && len(gh.cfgDirs) != 0) {
				t.Fatalf("wrong authorization: calls=%+v, GitHub=%+v created=%d", ag.calls, gh.cfgDirs, gh.createCount())
			}
		})
	}
}
