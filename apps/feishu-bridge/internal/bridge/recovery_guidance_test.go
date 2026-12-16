package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Keep flags attached so a confirmation never counts as plain /resume.
var guidanceCommandPattern = regexp.MustCompile(`/[a-zA-Z][a-zA-Z0-9_-]*(?:[ \t]+--[a-zA-Z][a-zA-Z0-9_-]*)*`)

func TestRecoveryNoticeCommandMatrix(t *testing.T) {
	states := []struct {
		state         string
		attentionKind string
		externalWait  bool
		partial       bool
		want          []string
	}{
		{state: stateRunning, want: []string{"/steer"}},
		{state: stateReviewing, want: []string{"/steer"}},
		{state: stateNeedsInput, attentionKind: kindNeedsInput, want: []string{"/reply"}},
		{state: stateNeedsInput, attentionKind: kindReviewTakeover, want: []string{"/reply"}},
		{state: stateReadyMerge, attentionKind: kindReadyToMerge, want: []string{"/approve", "/merge", "/reply"}},
		{state: stateQueued},
		{state: stateWaitingDeps},
		// Issue #455: a confirmed external wait accepts exactly /cancel from
		// an authorized sender — never /resume, the wait recovers on its own.
		{state: stateQueued, externalWait: true, want: []string{"/cancel"}},
		{state: stateMerging},
		{state: stateMerged},
		// Issue #478: a merged task carrying a partial-delivery record can
		// start the next round from the topic; a plain merged task stays
		// silent above.
		{state: stateMerged, partial: true, want: []string{"/continue"}},
		{state: stateCancelled},
		{state: "future-unknown-state"},
		{state: stateReconcile, attentionKind: kindReconcile},
	}
	const head = "0123456789abcdef0123456789abcdef01234567"
	// Reconcile uses the effect's expected set. In every other state the
	// journal entry must leave the state-specific commands alone.
	effects := []struct {
		name, pending string
		want          []string
	}{
		{"absent", "", []string{"/cancel", "/resume"}},
		{"push", "push:" + head, []string{"/cancel", "/resume", "/resume --confirm"}},
		{"create_pr", "create_pr:" + head, []string{"/cancel", "/resume", "/resume --confirm"}},
		{"update_pr_body", "update_pr_body:" + head, []string{"/cancel", "/resume", "/resume --confirm"}},
		{"update_github_metadata", "update_github_metadata:" + head, []string{"/cancel", "/resume", "/resume --confirm"}},
		{"merge", "merge:" + head, []string{"/cancel", "/resume", "/retry-merge"}},
		{"verify_merge", "verify_merge:" + head, []string{"/cancel", "/resume"}},
		{"close_issue", "close_issue:" + head, []string{"/cancel", "/resume"}},
		{"malformed", "merge:", []string{"/cancel"}},
		{"unknown", "future_effect:" + head, []string{"/cancel"}},
	}

	route := testRoute("compact")
	binding := &store.Binding{TaskID: "t1", IssueKey: testIssue, RequesterOpenID: testRequester}
	msg := &Message{SenderOpenID: testApprover, Text: "请继续处理", CreatedAt: testMsgAt}
	for _, phase := range states {
		for _, effect := range effects {
			t.Run(phase.state+"/"+effect.name, func(t *testing.T) {
				detail := daemonclient.TaskDetail{
					Task: testTask(phase.state),
					Runs: []daemonclient.TaskRun{{Status: "interrupted"}},
				}
				detail.PendingEffect = effect.pending
				if phase.attentionKind != "" {
					detail.Attention = testAttention(phase.attentionKind, 11, detail.Revision)
				}
				if phase.partial {
					detail.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 12}
				}
				if phase.externalWait {
					detail.ExternalWait = parkedWait(2, waitFailedAt, waitNextAt)
					// The integrated daemon's detail marker is the capability
					// signal that makes /cancel advertisable.
					detail.ExternalWaitEpisode = &daemonclient.ExternalWaitEpisode{}
				}
				want := phase.want
				if phase.state == stateReconcile {
					want = effect.want
				}

				notice := recoveryNotice("暂时无法处理这条消息。", route, binding, &detail, msg)
				if strings.Contains(notice, "/resolve-unmerged") {
					t.Errorf("notice contains /resolve-unmerged: %q", notice)
				}
				got := guidanceCommandPattern.FindAllString(notice, -1)
				slices.Sort(got)
				if got := slices.Compact(got); !slices.Equal(got, want) {
					t.Errorf("advertised commands = %q, want %q in %q", got, want, notice)
				}
			})
		}
	}
}

func TestRecoveryRequestLocalFacts(t *testing.T) {
	for _, tc := range []struct {
		name, sender, text, tag string
		shape                   []func(*Message)
		want                    bool
	}{
		{"natural guidance", testApprover, "怎么处理", "phase-guidance", nil, true},
		{"misplaced slash", testApprover, "/reply 继续", "slash-invalid", nil, true},
		{"misplaced slash without role", testOther, "/reply 继续", "slash-invalid", nil, false},
		{"disqualified slash", testApprover, "/resume", "slash-invalid", []func(*Message){attach}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateReconcile, testAttention(kindReconcile, 11, 8))
			reads := countRecoveryTaskReads(svc, daemon)
			deliver(t, svc, tc.sender, tc.text, tc.shape...)
			text := outboxText(t, st, outboxKey("hint", testIssue, tc.tag, testMsgID))
			if hasPlainResume(text) != tc.want || strings.Contains(text, "/reply") ||
				strings.Contains(text, "/retry-merge") {
				t.Fatalf("unexpected recovery commands in %q", text)
			}
			if *reads != 1 || len(daemon.recorded()) != 0 {
				t.Fatalf("got %d detail reads, writes %v", *reads, daemon.recorded())
			}
		})
	}
}

func countRecoveryTaskReads(svc *Service, daemon *mockDaemon) *int {
	reads := 0
	svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks/t1" {
				reads++
			}
			return daemon.transport(nil)(r)
		}),
	})
	return &reads
}

// TestQueuedRecoveryOffersNoCancel: recovery guidance in queued phases
// never offers /cancel or any other command — Feishu cancellation is
// disabled there.
func TestQueuedRecoveryOffersNoCancel(t *testing.T) {
	for _, state := range []string{stateQueued, stateWaitingDeps} {
		for _, tc := range []struct {
			name, text, tag string
		}{
			{name: "natural guidance", text: "现在什么情况", tag: "phase-guidance"},
			{name: "misplaced slash", text: "/reply 继续", tag: "slash-invalid"},
		} {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				svc, st, daemon := boundRoutingHarness(t, state, nil)
				deliver(t, svc, testRequester, tc.text)
				if got := daemon.recorded(); len(got) != 0 {
					t.Fatalf("queued recovery made writes: %+v", got)
				}
				text := outboxText(t, st, outboxKey("hint", testIssue, tc.tag, testMsgID))
				for _, banned := range []string{"/cancel", "取消", "/reply", "/steer", "/resume", "ghp_SECRETVALUE123"} {
					if strings.Contains(text, banned) {
						t.Fatalf("queued recovery must offer no commands: %q", text)
					}
				}
			})
		}
	}
}

func TestLegacyActionWithoutProvenanceDoesNotPostAgain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version json.RawMessage
		outcome bool
	}{
		{name: "legacy plan left by old sender"},
		{name: "unsupported journal version", version: json.RawMessage("2")},
		{name: "unsupported journal format", version: json.RawMessage(`{"version":2}`)},
		{name: "legacy known outcome", outcome: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateRunning, nil)
			ctx := t.Context()
			reads := countRecoveryTaskReads(svc, daemon)
			key := store.ActionKey(testBot, testMsgID)
			command := daemonclient.Command{Text: "缩短标题"}
			raw, err := json.Marshal(actionPlan{JournalVersion: tc.version, NodeID: testNode, TaskID: "t1",
				Kind: actSteer, Key: key, Command: command, SourceMessageID: testMsgID})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SaveAction(ctx, key, raw); err != nil {
				t.Fatal(err)
			}
			if err := daemon.roundTripperClient().Steer(ctx, "t1", key, command); err != nil {
				t.Fatal(err)
			}
			wantReads := 1
			if tc.outcome {
				wantReads = 0
				_, err = st.EnqueueOutbox(ctx, store.Outbox{
					Key: outboxKey("hint", testIssue, "act", testMsgID), Bot: testBot, ChatID: testChat,
					IssueKey: testIssue, Payload: []byte(`{"text":"already acknowledged"}`),
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				deliver(t, svc, testOther, "/steer 缩短标题")
			}
			if calls := daemon.countMutations("/steer"); calls != 1 || *reads != wantReads {
				t.Fatalf("got %d POSTs and %d reconciliation reads", calls, *reads)
			}
			if !tc.outcome {
				text := outboxText(t, st, testActKey)
				if !strings.Contains(text, "执行结果未能确认") || !strings.Contains(text, "无法核对原指令的发送记录") ||
					strings.Contains(text, "/steer") {
					t.Fatalf("unexpected legacy action outcome: %q", text)
				}
			}
		})
	}
}

func TestNeedsInputReplyFailureGuidance(t *testing.T) {
	t.Run(kindNeedsInput, func(t *testing.T) {
		testNeedsInputReplyFailureGuidance(t, kindNeedsInput, needsInputFailurePhase)
	})
	t.Run(kindReviewTakeover, func(t *testing.T) {
		testNeedsInputReplyFailureGuidance(t, kindReviewTakeover, reviewTakeoverFailurePhase)
	})
}

func testNeedsInputReplyFailureGuidance(t *testing.T, kind, phase string) {
	t.Helper()
	const zaiKey = "configured-zai-fixture-value"
	const zaiCodingKey = "configured-coding-fixture-value"
	const ghToken = "configured-github-fixture-value"
	const daemonToken = "configured-daemon-fixture-value"
	const feishuSecret = "configured-feishu-fixture-value"
	t.Setenv("ZAI_API_KEY", zaiKey)
	t.Setenv("ZAI_CODING_CN_API_KEY", zaiCodingKey)
	t.Setenv("GH_TOKEN", ghToken)

	message := "answer rejected /cancel /resume /reply\n" + zaiKey + " " + zaiCodingKey + " " +
		ghToken + " " + daemonToken + " " + feishuSecret + "\r\n" + strings.Repeat("原因", 200)
	body, err := json.Marshal(map[string]any{"error": map[string]string{"code": "reply_fixture", "message": message}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, change string
		status       int
		wantReads    int
		wantReply    bool
		uncertain    bool
	}{
		{name: "known rejection with same attention", status: 400, wantReads: 2, wantReply: true},
		{name: "known rejection with advanced phase", change: "phase", status: 400, wantReads: 2},
		{name: "known rejection with replaced attention", change: "attention", status: 400, wantReads: 2},
		{name: "known rejection with closed attention", change: "closed", status: 400, wantReads: 2},
		{name: "known rejection with different task", change: "wrong task", status: 400, wantReads: 2},
		{name: "known rejection with replaced binding", change: "binding", status: 400, wantReads: 2},
		{name: "known rejection with failed refresh", change: "refresh error", status: 400, wantReads: 2},
		{name: "stale CAS rejection", status: 409, wantReads: 1},
		{name: "unknown write result", status: 503, wantReads: 1, uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateNeedsInput, testAttention(kind, 7, 3))
			svc.Config.Daemons = []config.Daemon{{Token: daemonToken}}
			svc.Config.Bots = map[string]config.Bot{testBot: {AppSecret: feishuSecret}}
			daemon.setFailureBody("/t1/reply", tc.status, string(body))
			reads := 0
			svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", daemonToken, &http.Client{
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						switch tc.change {
						case "phase":
							daemon.setTask(testTask(stateReadyMerge), testAttention(kindReadyToMerge, 10, 4))
						case "attention":
							daemon.setTask(testTask(stateNeedsInput), testAttention(kind, 7, 4))
						case "closed":
							daemon.setTask(testTask(stateNeedsInput), closedAttention(kind, 7, 3))
						case "binding":
							err := st.Change(r.Context(), func(tx *store.Tx) error {
								_, err := tx.Exec("UPDATE thread_bindings SET task_id=? WHERE issue_key=?", "replacement-task", testIssue)
								return err
							})
							if err != nil {
								t.Fatal(err)
							}
						}
					} else {
						if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/t1" {
							t.Fatalf("unexpected daemon request %s %s", r.Method, r.URL)
						}
						reads++
						if reads == 2 {
							deadline, ok := r.Context().Deadline()
							if !ok || time.Until(deadline) > recoveryReadTimeout {
								t.Fatalf("reply refresh must be bounded, deadline=%v", deadline)
							}
							switch tc.change {
							case "refresh error":
								rec := httptest.NewRecorder()
								writeJSON(rec, http.StatusServiceUnavailable, errBody("unavailable", "refresh unavailable\n"+zaiKey+" /steer"))
								return rec.Result(), nil
							case "wrong task":
								rec := httptest.NewRecorder()
								task := testTask(stateNeedsInput)
								task.ID = "another-task"
								writeJSON(rec, http.StatusOK, daemonclient.TaskDetail{Task: task, Attention: testAttention(kind, 7, 3)})
								return rec.Result(), nil
							}
						}
					}
					return daemon.transport(nil)(r)
				}),
			})
			deliver(t, svc, testOther, "蓝色可以吗？")
			// The same source redelivered with different text still uses the
			// saved action and outcome, including after a binding change.
			deliver(t, svc, testOther, "/reply attempt to replace original")
			if calls := daemon.recorded(); len(calls) != 1 || reads != tc.wantReads {
				t.Fatalf("reads=%d, want %d; calls=%+v", reads, tc.wantReads, calls)
			}

			hint := outboxText(t, st, testActKey)
			if strings.ContainsAny(hint, "\r\n") || !strings.HasPrefix(hint, phase) ||
				!strings.Contains(hint, "reply_fixture") || !strings.Contains(hint, "answer rejected") ||
				!strings.Contains(hint, "[REDACTED]") {
				t.Fatalf("phase or safe cause missing from notice %q", hint)
			}
			for _, secret := range []string{zaiKey, zaiCodingKey, ghToken, daemonToken, feishuSecret} {
				if strings.Contains(hint, secret) {
					t.Fatalf("configured credential leaked: %q", hint)
				}
			}
			_, afterOpen, _ := strings.Cut(strings.TrimPrefix(hint, phase), "（")
			cause, _, _ := strings.Cut(afterOpen, "）")
			if utf8.RuneCountInString(cause) > recoveryCauseBudget+1 || !strings.HasSuffix(cause, "…") {
				t.Fatalf("cause exceeds bound or lost truncation marker: %q", cause)
			}
			var wantCommands []string
			if tc.wantReply {
				wantCommands = []string{"/reply"}
			}
			if commands := guidanceCommandPattern.FindAllString(hint, -1); !slices.Equal(commands, wantCommands) {
				t.Fatalf("commands=%q, want %q in %q", commands, wantCommands, hint)
			}
			if tc.uncertain && !strings.Contains(hint, "暂勿重复发送") {
				t.Fatalf("missing uncertain-write guidance: %q", hint)
			}
			if tc.change == "refresh error" && !strings.Contains(hint, "refresh unavailable") {
				t.Fatalf("missing refresh failure: %q", hint)
			}
		})
	}
}

func TestNeedsInputAttemptReplayDoesNotOfferResend(t *testing.T) {
	t.Run(kindNeedsInput, func(t *testing.T) {
		testNeedsInputAttemptReplayDoesNotOfferResend(t, kindNeedsInput, needsInputFailurePhase)
	})
	t.Run(kindReviewTakeover, func(t *testing.T) {
		testNeedsInputAttemptReplayDoesNotOfferResend(t, kindReviewTakeover, reviewTakeoverFailurePhase)
	})
}

func testNeedsInputAttemptReplayDoesNotOfferResend(t *testing.T, kind, phase string) {
	t.Helper()
	svc, st, daemon := boundRoutingHarness(t, stateNeedsInput, testAttention(kind, 7, 3))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := daemon.transport(nil)(r)
			if r.Method == http.MethodPost {
				_ = resp.Body.Close()
				cancel()
				return nil, errors.New("response lost after POST")
			}
			reads++
			return resp, err
		}),
	})
	msg := Message{Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "蓝色可以吗？"}
	if _, err := svc.HandleMessage(ctx, msg); !errors.Is(err, context.Canceled) {
		t.Fatalf("first delivery should leave attempt for replay, got %v", err)
	}
	for range 2 {
		deliver(t, svc, testOther, "/reply 不同的内容")
	}
	hint := outboxText(t, st, testActKey)
	if calls := daemon.recorded(); len(calls) != 1 || reads != 2 || len(guidanceCommandPattern.FindAllString(hint, -1)) != 0 ||
		!strings.HasPrefix(hint, phase) || !strings.Contains(hint, "暂勿重复发送") ||
		!strings.Contains(hint, "缺少可核对的响应") {
		t.Fatalf("reads=%d, calls=%+v, hint=%q", reads, calls, hint)
	}
}
