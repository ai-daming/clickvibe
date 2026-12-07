package intake

import (
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestDirectCreateRequiresExplicitUnquotedCommand(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"请新建 Issue：把网页控制台的 logo 换成新版", true},
		{"Create an issue: fix broken export button", true},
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

func TestScopeAuthorizationBarriers(t *testing.T) {
	for _, scenario := range []string{
		"delivered", "queued", "parked", "sent empty", "missing receipt", "sent before receipt",
		"admitted before receipt", "unrelated assistant reply", "non-owner decision", "older decision",
		"attachment-only supplement", "handled third-party supplement", "attachment on confirmation",
		"scope snapshot superseded during inference", "quoted confirmation", "negated confirmation", "unknown time",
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
				Text: confirmIssueText, SentAt: at.Add(time.Second)}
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
				owner.Text = "「确认建单」"
			case "negated confirmation":
				owner.Text = "不要确认建单"
			}
			add(owner)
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
