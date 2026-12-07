package intake

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

type summaryFailureAgent struct {
	fakeAgent
	res Result
	err error
}

type retrySummaryAgent struct{ fakeAgent }

func (a *retrySummaryAgent) Intake(_ context.Context, req Request) (Result, error) {
	a.calls = append(a.calls, req)
	if req.phase != phaseSummary {
		return Result{Intent: IntentSupplement, Reply: "请重新核对范围。"}, nil
	}
	if len(a.calls) == 1 {
		return Result{}, errors.New("timeout after 3s\nAuthorization: Bearer secret-fixture")
	}
	return Result{Intent: IntentComplete, DecisionMessageID: req.authority.messageID,
		DecisionSenderOpenID: req.RequesterOpenID, Draft: pfValidDraft("修复导出按钮")}, nil
}

func TestRunnerSummaryTimeoutRequiresExactFreshOwnerDecision(t *testing.T) {
	const direct = "请新建 Issue：修复导出按钮"
	for _, scenario := range []string{
		"direct", "scoped", "scope receipt no longer sent", "scope reply predates receipt",
		"scope superseded by public reply", "scope superseded by handled supplement",
		"attachment", "changed scope", "intervening material", "veto", "different sender", "quoted", "generic",
		"pending preflight",
	} {
		t.Run(scenario, func(t *testing.T) {
			fs, gh := newFakeStore(), &fakeGH{}
			ag := &retrySummaryAgent{}
			s, _, _ := newTestService(t, fs, ag, gh)
			in := pfSeedIntake(t, fs, "summary-timeout")
			ctx := t.Context()
			at := time.Now().Add(-time.Second)
			decision, guidance := direct, "原样重发刚才的建单指令"
			scoped := strings.HasPrefix(scenario, "scope")
			if scoped {
				pfAddUser(t, fs, in.ID, "scope", in.RequesterOpenID, "修复导出按钮", false)
				s.recordScopeReply(ctx, &in, "修复导出按钮。请回复确认建单。", "scope", scopeIntent)
				deliverFakeScopeByRoot(t, fs, in.RootMessageID, "scope")
				decision, guidance = confirmIssueText, "原样重发刚才的确认消息"
			}
			add := func(id, sender, text string, sent time.Time) {
				t.Helper()
				if _, err := fs.AddMessage(ctx, store.Message{
					IntakeID: in.ID, Role: RoleUser, MessageID: id, SenderOpenID: sender,
					Text: text, SentAt: sent, CreatedAt: at,
				}); err != nil {
					t.Fatal(err)
				}
			}
			add("first", in.RequesterOpenID, decision, at)
			if scenario == "direct" {
				if err := fs.AddAttachment(ctx, store.Attachment{
					IntakeID: in.ID, MessageID: "first", FileName: "original.png", FileType: AttachmentKindImage,
				}); err != nil {
					t.Fatal(err)
				}
			}
			s.processIntake(ctx, in)
			// A polling replay of the same message must wait for a new input.
			s.processIntake(ctx, in)
			notices := strings.Join(fs.noticeTexts(), "\n")
			if ag.callCount() != 1 || ag.calls[0].phase != phaseSummary || len(gh.cfgDirs) != 0 ||
				!strings.Contains(notices, guidance) || strings.Contains(notices, "secret-fixture") {
				t.Fatalf("timeout setup: calls=%+v GitHub=%v notices=%q", ag.calls, gh.cfgDirs, notices)
			}
			// Reconstruct the service so eligibility comes from the persisted outcome.
			s, _, _ = newTestService(t, fs, ag, gh)
			sender, sent := in.RequesterOpenID, at
			switch scenario {
			case "scope receipt no longer sent":
				fs.outbox[0].Status = store.OutboxParked
			case "scope reply predates receipt":
				sent = at.Add(-2 * time.Minute)
			case "scope superseded by public reply", "scope superseded by handled supplement":
				m := store.Message{IntakeID: in.ID, MessageID: "intervening", Role: RoleAssistant,
					Text: "另一个范围需要确认。", CreatedAt: at, Handled: true}
				if scenario == "scope superseded by handled supplement" {
					m.Role, m.SenderOpenID = RoleUser, sender
				}
				if _, err := fs.AddMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
			case "attachment":
				if err := fs.AddAttachment(ctx, store.Attachment{
					IntakeID: in.ID, MessageID: "fresh", FileName: "new.png", FileType: AttachmentKindImage,
				}); err != nil {
					t.Fatal(err)
				}
			case "changed scope":
				decision += "，还要支持 PDF"
			case "intervening material":
				add("material", sender, "还要支持 PDF", sent)
			case "veto":
				decision += "，但先不要创建 Issue"
			case "different sender":
				sender = "other"
			case "quoted":
				decision = "「" + decision + "」"
			case "generic":
				decision = "继续"
			case "pending preflight":
				if _, err := fs.AddMessage(ctx, store.Message{
					IntakeID: in.ID, Role: RoleAssistant, MessageID: "preflight:earlier",
					Intent: assistantIntentPreflight, Text: "预检结果", CreatedAt: at,
				}); err != nil {
					t.Fatal(err)
				}
			}
			add("fresh", sender, decision, sent)
			s.processIntake(ctx, in)
			s.processIntake(ctx, in)
			want := scenario == "direct" || scenario == "scoped"
			if ag.callCount() != 2 || (ag.calls[1].phase == phaseSummary) != want ||
				(gh.createCount() == 1) != want || (!want && len(gh.cfgDirs) != 0) {
				t.Fatalf("retry eligibility: calls=%+v creates=%d GitHub=%v", ag.calls, gh.createCount(), gh.cfgDirs)
			}
			if want && ag.calls[1].authority.messageID != "fresh" {
				t.Fatal("summary retry did not cite the new owner message")
			}
			if scenario == "direct" && (len(ag.calls[1].Turns) != 2 || len(ag.calls[1].Turns[0].Attachments) != 1 ||
				ag.calls[1].Turns[0].Attachments[0].Name != "original.png") {
				t.Fatalf("retry lost original input: %+v", ag.calls[1].Turns)
			}
		})
	}
}

func (a *summaryFailureAgent) Intake(_ context.Context, req Request) (Result, error) {
	a.calls = append(a.calls, req)
	return a.res, a.err
}

func TestSummaryFailurePreservesCollectingHistoryAndFiles(t *testing.T) {
	complete := Result{Intent: IntentComplete, DecisionMessageID: "direct", DecisionSenderOpenID: "ou_req",
		Draft: &Draft{Title: "修复导出", Goal: "使按钮可用"}}
	_, malformed := parseIntakePhaseResult([]byte(`{"intent":"complete","api_key-fixture":}`), phaseSummary)
	for _, tc := range []struct {
		name, want string
		result     Result
		err        error
	}{
		{"timeout", "timeout after 3s", Result{}, errors.New("pi: timeout after 3s\nAuthorization: Bearer secret-fixture")},
		{"malformed", "valid JSON", Result{}, malformed},
		{"incomplete", "minimum business draft", complete, nil},
		{"follow-up", "哪种文件格式", Result{Intent: IntentUnclear, Reply: "哪种文件格式？\ntoken=secret-fixture"}, nil},
		{"already satisfied", "核对到的依据", pfHitResult(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, gh := newFakeStore(), &fakeGH{}
			ag := &summaryFailureAgent{res: tc.result, err: tc.err}
			s, _, _ := newTestService(t, fs, ag, gh)
			in := pfSeedIntake(t, fs, "summary-"+tc.name)
			pfAddUser(t, fs, in.ID, "direct", in.RequesterOpenID, "请新建 Issue：修复导出按钮坏了", false)
			if err := fs.AddAttachment(t.Context(), store.Attachment{
				IntakeID: in.ID, MessageID: "direct", FileName: "export.png", FileType: AttachmentKindImage,
			}); err != nil {
				t.Fatal(err)
			}
			s.processIntake(t.Context(), in)
			s.processIntake(t.Context(), in)
			got, err := fs.IntakeByID(t.Context(), in.ID)
			if err != nil || got.State != StateCollecting || len(gh.cfgDirs) != 0 || ag.callCount() != 1 ||
				ag.calls[0].phase != phaseSummary || len(ag.calls[0].Turns[0].Attachments) != 1 {
				t.Fatalf("summary failure state = %+v, err=%v, calls=%+v, GitHub=%+v", got, err, ag.calls, gh.cfgDirs)
			}
			rows, err := fs.Messages(t.Context(), in.ID)
			if err != nil || len(rows) == 0 || rows[0].MessageID != "direct" || len(fs.atts) != 1 {
				t.Fatalf("input lost: %+v, attachments=%+v, err=%v", rows, fs.atts, err)
			}
			lines := fs.noticeTexts()
			if len(lines) != 1 || !strings.Contains(lines[0], tc.want) ||
				strings.Contains(lines[0], "secret-fixture") || strings.Contains(lines[0], "api_key-fixture") {
				t.Fatalf("unsafe or absent phase response = %q", lines)
			}
			if tc.name != "already satisfied" && (!strings.Contains(lines[0], "建单摘要") || strings.ContainsAny(lines[0], "\r\n")) {
				t.Fatalf("summary failure must be a single-line phase notice: %q", lines[0])
			}
		})
	}
}

func TestDiscussionWireRejectsSummaryPayloadEvenWhenNull(t *testing.T) {
	for _, extra := range []string{`"issue_draft":null`, `"duplicate_choice":""`, `"preflight_difference":""`} {
		raw := []byte(`{"intent":"supplement","reply":"请确认",` + extra + `}`)
		if _, err := parseIntakePhaseResult(raw, phaseDiscussion); err == nil {
			t.Fatalf("discussion accepted summary field %s", extra)
		}
	}
}

func TestRunnerCreateTimeoutIsNeverRetriedByRepeatedDirectRequest(t *testing.T) {
	const direct = "请新建 Issue：修复导出按钮"
	fs := newFakeStore()
	gh := &fakeGH{createErr: errors.New("timeout after 3s")}
	ag := &fakeAgent{results: []Result{{
		Intent: IntentComplete, DecisionMessageID: "first", DecisionSenderOpenID: "ou_req",
		Draft: pfValidDraft("修复导出按钮"),
	}}}
	s, _, _ := newTestService(t, fs, ag, gh)
	in := pfSeedIntake(t, fs, "create-timeout")
	pfAddUser(t, fs, in.ID, "first", in.RequesterOpenID, direct, false)
	s.processIntake(t.Context(), in)
	pfAddUser(t, fs, in.ID, "fresh", in.RequesterOpenID, direct, false)
	s, _, _ = newTestService(t, fs, ag, gh)
	s.processIntake(t.Context(), in)
	got, err := fs.IntakeByID(t.Context(), in.ID)
	if err != nil || got.State != store.IntakePromotionUnknown || ag.callCount() != 1 || gh.attempts != 1 {
		t.Fatalf("uncertain create replay: intake=%+v err=%v model=%d attempts=%d", got, err, ag.callCount(), gh.attempts)
	}
}
