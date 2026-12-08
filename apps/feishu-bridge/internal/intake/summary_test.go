package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestCodexTerminalSummaryAfterClarificationRetry(t *testing.T) {
	for _, tc := range []struct {
		name, phase, cause, guidance string
		err                          error
	}{
		{"provider", summaryProviderAuthRetryPhase, "HTTP 401", "检查 Codex 服务密钥", errCodexProviderAuth},
		{"server", summaryProviderServerRetryPhase, "HTTP 500", "", &codexProviderServerFailure{status: 500}},
		{"snapshot", summarySnapshotRetryPhase, "407", "检查代理认证", &codexSnapshotFailure{
			phase: "snapshot", cause: "proxy authentication failed (407)", proxyAuth: true,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				fs, gh := newFakeStore(), &fakeGH{}
				in := pfSeedIntake(t, fs, "codex-terminal-round")
				generic := &retryExitAgent{err: errors.New("generic clarification failure")}
				s, _, _ := newTestService(t, scopeDeliveryReadFailure{fs}, generic, gh)
				pfAddUser(t, fs, in.ID, "scope", in.RequesterOpenID, "修复导出按钮", false)
				s.recordScopeReply(ctx, &in, "修复导出按钮。请回复确认建单。", "scope", scopeIntent)
				deliverFakeScopeByRoot(t, fs, in.RootMessageID, "scope")
				addConfirmation := func(id string) {
					t.Helper()
					at := time.Now().Add(-time.Second)
					if _, err := fs.AddMessage(ctx, store.Message{
						IntakeID: in.ID, MessageID: id, Role: RoleUser, SenderOpenID: in.RequesterOpenID,
						Text: confirmIssueText, SentAt: at, CreatedAt: at,
					}); err != nil {
						t.Fatal(err)
					}
				}
				const decision, receipt = "confirmation", "om_intake_card"
				addConfirmation(decision)
				s.processIntake(ctx, in)
				anchor := intakeCardKey(in.ID, decision)
				first := intakeAnalysisRoundKey(in.ID, decision, 1)
				setRetryTestReceipt(t, ctx, fs, anchor, store.OutboxSent, receipt)
				setRetryTestReceipt(t, ctx, fs, first, store.OutboxSent, receipt)
				prior, err := fs.OutboxItem(ctx, first)
				if err != nil {
					t.Fatal(err)
				}
				terminal := &summaryFailureAgent{err: tc.err}
				// Once the delivered-scope read recovers, the same decision can authorize a summary.
				s, _, _ = newTestService(t, fs, terminal, gh)
				s.processIntake(ctx, in)
				if generic.runs != 1 || terminal.callCount() != 1 || terminal.calls[0].phase != phaseSummary {
					t.Fatalf("round 2 did not reach authorized summary: calls=%+v", terminal.calls)
				}
				final, err := fs.OutboxItem(ctx, intakeAnalysisRoundKey(in.ID, decision, 2))
				var p store.OutboundPayload
				if err != nil || json.Unmarshal(final.Payload, &p) != nil || p.IntakeCard == nil ||
					p.IntakeCard.Phase != tc.phase || !p.IntakeCard.Finished || p.IntakeCard.Anchor != anchor ||
					!strings.Contains(p.Text, "建单摘要") || !strings.Contains(p.Text, tc.cause) ||
					!strings.Contains(p.Text, tc.guidance) || !strings.Contains(p.Text, "需求提出人原样重发刚才的确认消息") ||
					(tc.guidance == "" && strings.Contains(p.Text, "服务密钥")) ||
					strings.ContainsAny(p.Text, "\r\n") || strings.Contains(p.Text, "点点会重试") {
					t.Errorf("round 2 terminal notice: %s, %v", final.Payload, err)
				}
				if current, err := fs.OutboxItem(ctx, first); err != nil ||
					current.Status != prior.Status || current.MessageID != prior.MessageID || !bytes.Equal(current.Payload, prior.Payload) {
					t.Errorf("round 1 receipt changed: %+v, %v", current, err)
				}
				s, _, _ = newTestService(t, fs, terminal, gh)
				s.processIntake(ctx, in)
				if terminal.callCount() != 1 || gh.createCount() != 0 || len(gh.cfgDirs) != 0 {
					t.Errorf("terminal failure replay: calls=%d, creates=%d, GitHub=%v", terminal.callCount(), gh.createCount(), gh.cfgDirs)
				}
				addConfirmation("repeat")
				restored := &summaryFailureAgent{res: completeResult("repeat")}
				restored.res.DecisionSenderOpenID = in.RequesterOpenID
				s, _, _ = newTestService(t, fs, restored, gh)
				s.processIntake(ctx, in)
				if restored.callCount() != 1 || restored.calls[0].phase != phaseSummary ||
					restored.calls[0].authority.messageID != "repeat" || gh.createCount() != 1 {
					t.Errorf("exact repeat failed to recover authorization: calls=%+v creates=%d", restored.calls, gh.createCount())
				}
			})
		})
	}
}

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

func TestCodexProviderAuthPreflightAndDedupeNotices(t *testing.T) {
	for _, pf := range []struct {
		name, status, keyAdvice string
		err                     error
	}{
		{"auth", "HTTP 401", "请联系管理员检查 Codex 服务密钥", errCodexProviderAuth},
		{"server500", "HTTP 500", "", &codexProviderServerFailure{status: 500}},
	} {
		for _, name := range []string{"preflight delivery pending", "preflight authorized summary", "dedupe"} {
			t.Run(pf.name+"/"+name, func(t *testing.T) {
				ctx := t.Context()
				fs, gh := newFakeStore(), &fakeGH{}
				be := &failedSummaryNoticeStore{fakeStore: fs}
				agent := &summaryFailureAgent{err: pf.err}
				s, _, _ := newTestService(t, be, agent, gh)
				in := pfSeedIntake(t, fs, "provider-"+pf.name)
				decision, phase, guidance := confirmIssueText, "需求澄清", "等待预检结果通知送达"
				var dedupeCalls int
				wantPhase, wantReads := phaseDiscussion, 0
				if name != "dedupe" {
					pfAddUser(t, fs, in.ID, "original", in.RequesterOpenID, "请支持导出", true)
					pfAddMarker(t, fs, in.ID, "original", "已核对：支持 UTF-8 导出")
				}
				switch name {
				case "preflight authorized summary":
					pfSeedDeliveredNotice(t, fs, in.ID, "original")
					pfAddUser(t, fs, in.ID, "scope", in.RequesterOpenID, "还要支持 GBK 编码的导出", false)
					s.recordScopeReply(ctx, &in, "还要支持 GBK 编码的导出。请回复确认建单。", "scope", scopeIntent)
					deliverFakeScopeByRoot(t, fs, in.RootMessageID, "scope")
					phase, guidance, wantPhase = "建单摘要", "差异", phaseSummary
				case "dedupe":
					phase, guidance, wantPhase, wantReads = "相似 Issue 核对", "范围", phaseSummary, 1
					decision = "请新建 Issue：修复导出按钮坏了"
					agent.err = nil
					agent.res = Result{Intent: IntentComplete, DecisionMessageID: "decision",
						DecisionSenderOpenID: in.RequesterOpenID, Draft: pfValidDraft("修复导出按钮")}
					agent.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
						dedupeCalls++
						return DedupeResult{}, pf.err
					}
					gh.issues = []IssueRef{{Number: 1, Title: "导出"}}
					be.failOnce = true
				}
				pfAddUser(t, fs, in.ID, "decision", in.RequesterOpenID, decision, false)
				s.processIntake(ctx, in)
				if name == "dedupe" {
					if _, err := fs.OutboxItem(ctx, intakeAnalysisFailureKey(in.ID, "decision")); !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("expected injected notice enqueue failure: %v", err)
					}
				}
				s, _, _ = newTestService(t, be, agent, gh)
				s.processIntake(ctx, in)
				notices := fs.noticeTexts()
				if len(notices) == 0 {
					t.Fatal("missing persisted provider notice")
				}
				notice := notices[len(notices)-1]
				if !strings.Contains(notice, phase) || !strings.Contains(notice, guidance) ||
					!strings.Contains(notice, pf.keyAdvice) || !strings.Contains(notice, pf.status) ||
					(pf.keyAdvice == "" && strings.Contains(notice, "服务密钥")) ||
					strings.Contains(notice, "点点会重试") ||
					(name == "preflight delivery pending" && strings.Contains(notice, confirmIssueText)) {
					t.Fatalf("unexpected persisted guidance: %q", notice)
				}
				fresh, err := fs.IntakeByID(ctx, in.ID)
				if err != nil || fresh.State != StateCollecting || fresh.DuplicateIssueKey != "" ||
					agent.callCount() != 1 || agent.calls[0].phase != wantPhase ||
					len(gh.cfgDirs) != wantReads || gh.createCount() != 0 || dedupeCalls != wantReads {
					t.Fatalf("unexpected replay or promotion: state=%+v err=%v turns=%+v dedupe=%d GitHub=%v creates=%d",
						fresh, err, agent.calls, dedupeCalls, gh.cfgDirs, gh.createCount())
				}
			})
		}
	}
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

type failedSummaryNoticeStore struct {
	*fakeStore
	failOnce bool
}

func (f *failedSummaryNoticeStore) EnqueueOutbox(ctx context.Context, item store.Outbox) (bool, error) {
	if f.failOnce && strings.Contains(item.Key, ":analysis-retry:") {
		f.failOnce = false
		return false, errors.New("enqueue unavailable\nAuthorization: Bearer secret-fixture")
	}
	return f.fakeStore.EnqueueOutbox(ctx, item)
}

func TestPendingPreflightInvalidSummaryWaitsForFreshScope(t *testing.T) {
	const difference = "还要支持 GBK 编码的导出"
	const alias = "按刚才说的范围建 Issue"
	const freshDifference = "还要允许选择分隔符"
	complete := Result{Intent: IntentComplete, DecisionMessageID: "confirm", DecisionSenderOpenID: "ou_req",
		Draft: pfValidDraft("导出 GBK"), PreflightDifference: difference, PreflightDifferenceMessageID: "scope"}
	incomplete := complete
	incomplete.Draft = &Draft{Title: "导出 GBK"}
	confirmationOnly := complete
	confirmationOnly.PreflightDifference = "按刚才说的范围"
	confirmationOnly.PreflightDifferenceMessageID = "confirm"
	_, malformed := parseIntakePhaseResult([]byte(`{"intent":"private-model-value",BROKEN}`), phaseSummary)
	for _, tc := range []struct {
		name, cause string
		res         Result
		err         error
		failEnqueue bool
	}{
		{name: "Pi JSON", cause: "output is not valid JSON", err: malformed},
		{name: "incomplete draft", cause: "minimum business draft", res: incomplete, failEnqueue: true},
		{name: "alias as difference", cause: "generic authorization phrase", res: confirmationOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fs, gh := newFakeStore(), &fakeGH{}
			be := &failedSummaryNoticeStore{fakeStore: fs}
			ag := &summaryFailureAgent{res: tc.res, err: tc.err}
			var dedupeCalls int
			ag.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
				dedupeCalls++
				return DedupeResult{}, nil
			}
			s, _, _ := newTestService(t, be, ag, gh)
			in := pfSeedIntake(t, fs, "invalid-preflight-summary")
			pfAddUser(t, fs, in.ID, "original", in.RequesterOpenID, "请支持导出", true)
			pfAddMarker(t, fs, in.ID, "original", "已核对：支持 UTF-8 导出")
			pfSeedDeliveredNotice(t, fs, in.ID, "original")
			pfAddUser(t, fs, in.ID, "scope", in.RequesterOpenID, difference, false)
			if err := fs.AddAttachment(ctx, store.Attachment{IntakeID: in.ID, MessageID: "scope",
				FileName: "export.png", FileType: AttachmentKindImage}); err != nil {
				t.Fatal(err)
			}
			s.recordScopeReply(ctx, &in, scopeReplyText(Result{ScopeRestatement: difference, Reply: "仅修改导出。"}), "scope", scopeIntent)
			deliverFakeScopeByRoot(t, fs, in.RootMessageID, "scope")
			pfAddUser(t, fs, in.ID, "confirm", in.RequesterOpenID, alias, false)

			be.failOnce = tc.failEnqueue
			s.processIntake(ctx, in)
			if ag.callCount() != 1 || ag.calls[0].phase != phaseSummary || !ag.calls[0].PendingPreflight {
				t.Fatalf("summary setup did not reach the intended phase: %+v", ag.calls)
			}
			key := intakeAnalysisFailureKey(in.ID, "confirm")
			if tc.failEnqueue {
				if _, err := fs.OutboxItem(ctx, key); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("expected failure to enqueue notice: %v", err)
				}
				// This turn arrives while the failure notice is still pending.
				pfAddUser(t, fs, in.ID, "fresh-scope", in.RequesterOpenID, freshDifference, false)
			}

			s.clearFailure(in.ID)
			s, _, _ = newTestService(t, be, ag, gh)
			s.processIntake(ctx, in)
			got, err := fs.IntakeByID(ctx, in.ID)
			if err != nil || got.State != StateCollecting || ag.callCount() != 1 || dedupeCalls != 0 ||
				len(gh.cfgDirs) != 0 || gh.createCount() != 0 {
				t.Fatalf("invalid summary triggered work after restart: intake=%+v err=%v model=%d dedupe=%d GitHub=%v creates=%d",
					got, err, ag.callCount(), dedupeCalls, gh.cfgDirs, gh.createCount())
			}
			notices := fs.noticeTexts()
			if len(notices) != 3 || !strings.Contains(notices[1], "回复「确认建单」") {
				t.Fatalf("unexpected offline scope and summary notices: %q", notices)
			}
			notice := notices[2]
			if !strings.HasPrefix(notice, "建单摘要") || !strings.Contains(notice, tc.cause) ||
				!strings.Contains(notice, "请补充") || !strings.Contains(notice, confirmIssueText) ||
				strings.ContainsAny(notice, "\r\n") || len([]rune(notice)) > 360 ||
				strings.Contains(notice, "secret-fixture") || strings.Contains(notice, "private-model-value") ||
				strings.Contains(notice, "点点会重试") {
				t.Fatalf("unexpected recovery guidance: %q", notice)
			}

			if !tc.failEnqueue {
				s.processIntake(ctx, in)
				if ag.callCount() != 1 || len(fs.noticeTexts()) != 3 {
					t.Fatal("same batch replayed the model or duplicated the notice")
				}
				pfAddUser(t, fs, in.ID, "fresh-scope", in.RequesterOpenID, freshDifference, false)
			}
			rows, err := fs.Messages(ctx, in.ID)
			if err != nil {
				t.Fatal(err)
			}
			var userIDs []string
			for _, row := range rows {
				if row.Role == RoleUser {
					userIDs = append(userIDs, row.MessageID)
					if row.MessageID == "fresh-scope" && row.Handled {
						t.Fatal("replay consumed newer owner input")
					}
				}
			}
			if strings.Join(userIDs, " ") != "original scope confirm fresh-scope" || len(fs.atts) != 1 {
				t.Fatalf("lost messages or attachments: %v, %+v", userIDs, fs.atts)
			}

			ag.res = Result{Intent: IntentSupplement, ScopeRestatement: difference + "，" + freshDifference, Reply: "已补充范围。"}
			ag.err = nil
			s.clearFailure(in.ID)
			s.processIntake(ctx, in)
			if ag.callCount() != 2 || ag.calls[1].phase != phaseDiscussion || gh.createCount() != 0 {
				t.Fatal("fresh supplement should resume scope discussion")
			}
			deliverFakeScopeByRoot(t, fs, in.RootMessageID, "fresh-scope")
			pfAddUser(t, fs, in.ID, "fresh-confirm", in.RequesterOpenID, confirmIssueText, false)
			ag.res = complete
			ag.res.DecisionMessageID = "fresh-confirm"
			ag.res.PreflightDifference = freshDifference
			ag.res.PreflightDifferenceMessageID = "fresh-scope"
			s.processIntake(ctx, in)
			if ag.callCount() != 3 || ag.calls[2].phase != phaseSummary || gh.createCount() != 1 {
				t.Fatalf("fresh delivered scope and owner authorization failed to recover: calls=%d creates=%d",
					ag.callCount(), gh.createCount())
			}
		})
	}
}
