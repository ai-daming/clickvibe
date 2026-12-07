package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/responder"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

type recoveryResponder func(context.Context, responder.Request) (responder.Result, error)

func (f recoveryResponder) Respond(ctx context.Context, req responder.Request) (responder.Result, error) {
	return f(ctx, req)
}

func TestRecoveryNoticeCommandMatrix(t *testing.T) {
	states := []struct {
		state         string
		attentionKind string
		want          []string
	}{
		{state: stateRunning, want: []string{"/steer"}},
		{state: stateReviewing, want: []string{"/steer"}},
		{state: stateNeedsInput, attentionKind: kindNeedsInput, want: []string{"/reply"}},
		{state: stateReadyMerge, attentionKind: kindReadyToMerge, want: []string{"/approve", "/reply"}},
		{state: stateQueued},
		{state: stateWaitingDeps},
		{state: stateMerging},
		{state: stateMerged},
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
		{"merge", "merge:" + head, []string{"/cancel", "/resume", "/retry-merge"}},
		{"verify_merge", "verify_merge:" + head, []string{"/cancel", "/resume"}},
		{"close_issue", "close_issue:" + head, []string{"/cancel", "/resume"}},
		{"malformed", "merge:", []string{"/cancel"}},
		{"unknown", "future_effect:" + head, []string{"/cancel"}},
	}
	// Match all slash commands, keeping flags attached so a confirmation
	// never counts as plain /resume.
	command := regexp.MustCompile(`/[a-zA-Z][a-zA-Z0-9_-]*(?:[ \t]+--[a-zA-Z][a-zA-Z0-9_-]*)*`)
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
				want := phase.want
				if phase.state == stateReconcile {
					want = effect.want
				}

				notice := recoveryNotice("暂时无法处理这条消息。", route, binding, &detail, msg)
				if strings.Contains(notice, "/resolve-unmerged") {
					t.Errorf("notice contains /resolve-unmerged: %q", notice)
				}
				got := command.FindAllString(notice, -1)
				slices.Sort(got)
				if got := slices.Compact(got); !slices.Equal(got, want) {
					t.Errorf("advertised commands = %q, want %q in %q", got, want, notice)
				}
			})
		}
	}
}

func TestRecoveryModelFreshness(t *testing.T) {
	for _, tc := range []struct {
		name, change, intent, tag, cause string
		want                             []string
	}{
		{name: "stable", want: []string{"/resume", "/retry-merge", "/cancel"}},
		{name: "moved to running", change: "phase"},
		{name: "replaced open attention", change: "attention"},
		{name: "revised open attention", change: "attention revision"},
		// An active run fails closed for every suggestion, not just /cancel.
		{name: "same phase active run", change: "run"},
		{name: "same phase no merge effect", change: "effect", want: []string{"/resume", "/cancel"}},
		{name: "refresh failed", change: "missing"},
		{name: "refresh task scope mismatch", change: "repo"},
		{name: "invalid result", intent: "unexpected", tag: "triage-invalid", cause: "模型返回了不可用意图",
			want: []string{"/resume", "/retry-merge", "/cancel"}},
		{name: "invalid result after transition", change: "phase", intent: "unexpected", tag: "triage-invalid", cause: "模型返回了不可用意图"},
		{name: "empty chat outcome", intent: responder.IntentChat, tag: "triage-invalid", cause: "模型返回了空回复",
			want: []string{"/resume", "/retry-merge", "/cancel"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attention := testAttention(kindReconcile, 11, 8)
			svc, st, daemon := frontDeskHarness(t, stateReconcile, attention)
			task := testTask(stateReconcile)
			task.PendingEffect = "merge:pr/12"
			daemon.setTask(task, attention)
			daemon.setRuns(task.ID, []daemonclient.TaskRun{}, true)
			reads := countRecoveryTaskReads(svc, daemon)
			svc.Responder = recoveryResponder(func(_ context.Context, req responder.Request) (responder.Result, error) {
				if req.State != stateReconcile {
					t.Fatalf("unexpected initial state %q", req.State)
				}
				task.Revision++
				switch tc.change {
				case "phase":
					task.State, attention = stateRunning, nil
				case "attention":
					attention = testAttention(kindReconcile, 12, 1)
				case "attention revision":
					attention = testAttention(kindReconcile, 11, 9)
				case "effect":
					task.PendingEffect = "push:branch"
				case "repo":
					task.Repo = "another/repo"
				}
				daemon.setTask(task, attention)
				if tc.change == "run" {
					daemon.setRuns(task.ID, []daemonclient.TaskRun{{Status: "running"}}, true)
				}
				if tc.change == "missing" {
					daemon.clearTask(task.ID)
				}
				if tc.intent != "" {
					return responder.Result{Intent: tc.intent}, nil
				}
				return responder.Result{}, errors.New("temporary provider failure\npassword=synthetic-model-secret")
			})
			deliver(t, svc, testApprover, "请看一下任务进展")
			tag, cause := tc.tag, tc.cause
			if tag == "" {
				tag, cause = "triage-failed", "temporary provider failure"
			}
			text := outboxText(t, st, outboxKey("hint", testIssue, tag, testMsgID))
			if !strings.Contains(text, cause) || strings.ContainsAny(text, "\r\n") ||
				strings.Contains(text, "synthetic-model-secret") {
				t.Fatalf("recovery must retain a safe cause: %q", text)
			}
			for _, command := range []string{"/resume --confirm", "/retry-merge", "/cancel", "/steer", "/reply", "/approve"} {
				if strings.Contains(text, command) != slices.Contains(tc.want, command) {
					t.Errorf("unexpected eligibility for %s in %q", command, text)
				}
			}
			if hasPlainResume(text) != slices.Contains(tc.want, "/resume") {
				t.Errorf("unexpected eligibility for /resume in %q", text)
			}
			// A failed refresh GET keeps its bounded redacted cause in the
			// fail-closed guidance; policy-driven fail-closed cases (phase,
			// attention, effect, run, scope changes) carry no malfunction.
			if got := strings.Contains(text, "任务核对失败"); got != (tc.change == "missing") {
				t.Errorf("refresh-failure cause presence = %v, want %v: %q", got, tc.change == "missing", text)
			}
			if tc.change == "missing" && !strings.Contains(text, "unknown task") {
				t.Errorf("refresh-failure cause must stay informative: %q", text)
			}
			if *reads != 2 || len(daemon.recorded()) != 0 {
				t.Fatalf("got %d detail reads, writes %v", *reads, daemon.recorded())
			}
		})
	}
}

// TestRecoveryRefreshSeesRunSettlementAndDeliveryBinding: the model-refresh
// path re-reads run history and the attention binding, so interactive advice
// flips with live facts. An active run suppresses every suggestion; once the
// same run settles (or an unknown status appears), advice follows the
// refreshed evidence; and /resume --confirm appears only while the open
// attention revision equals the task revision — the daemon binds the
// explicit delivery authorization to that equality — while plain /resume
// and /cancel stay available either way. Merge suggestions are covered by
// the proactive broadcast tests.
func TestRecoveryRefreshSeesRunSettlementAndDeliveryBinding(t *testing.T) {
	for _, tc := range []struct {
		name              string
		runsDuringRespond []daemonclient.TaskRun
		bumpRevision      bool
		wantPlainResume   bool
		wantConfirm       bool
		wantCancel        bool
	}{
		{
			name:              "active run settles before the refresh",
			runsDuringRespond: []daemonclient.TaskRun{{Status: "interrupted"}},
			wantPlainResume:   true, wantConfirm: true, wantCancel: true,
		},
		{
			name:              "run stays active",
			runsDuringRespond: []daemonclient.TaskRun{{Status: "running"}},
		},
		{
			name:              "unknown refreshed status fails closed",
			runsDuringRespond: []daemonclient.TaskRun{{Status: "future-unknown-status"}},
		},
		{
			name:              "settled runs but attention revision left behind",
			runsDuringRespond: []daemonclient.TaskRun{},
			bumpRevision:      true,
			wantPlainResume:   true, wantCancel: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Attention revision matches the seeded task revision (2), so the
			// delivery binding is live until a refresh moves the task ahead.
			attention := testAttention(kindReconcile, 11, 2)
			svc, st, daemon := frontDeskHarness(t, stateReconcile, attention)
			task := testTask(stateReconcile)
			task.PendingEffect = "push:def456"
			daemon.setTask(task, attention)
			daemon.setRuns(task.ID, []daemonclient.TaskRun{{Status: "running"}}, true)
			reads := countRecoveryTaskReads(svc, daemon)
			svc.Responder = recoveryResponder(func(_ context.Context, _ responder.Request) (responder.Result, error) {
				if tc.bumpRevision {
					task.Revision++
				}
				daemon.setTask(task, attention)
				daemon.setRuns(task.ID, tc.runsDuringRespond, true)
				return responder.Result{}, errors.New("temporary provider failure")
			})
			deliver(t, svc, testApprover, "现在怎么处理")
			text := outboxText(t, st, outboxKey("hint", testIssue, "triage-failed", testMsgID))
			if hasPlainResume(text) != tc.wantPlainResume ||
				strings.Contains(text, "/resume --confirm") != tc.wantConfirm ||
				strings.Contains(text, "/cancel") != tc.wantCancel ||
				strings.Contains(text, "/retry-merge") {
				t.Fatalf("unexpected refreshed reconcile advice: %q", text)
			}
			if *reads != 2 || len(daemon.recorded()) != 0 {
				t.Fatalf("got %d detail reads, writes %v", *reads, daemon.recorded())
			}
		})
	}
}

func TestRecoveryRequestLocalFacts(t *testing.T) {
	for _, tc := range []struct {
		name, sender, text, tag string
		shape                   []func(*Message)
		want                    bool
	}{
		{"nil model", testApprover, "怎么处理", "triage-unavailable", nil, true},
		{"misplaced slash", testApprover, "/reply 继续", "slash-invalid", nil, true},
		{"misplaced slash without role", testOther, "/reply 继续", "slash-invalid", nil, false},
		{"disqualified slash", testApprover, "/resume", "slash-invalid", []func(*Message){attach}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := frontDeskHarness(t, stateReconcile, testAttention(kindReconcile, 11, 8))
			svc.Responder = nil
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
// disabled there, so no unavailable alternate route may appear, and
// failures keep only the redacted single-line cause.
func TestQueuedRecoveryOffersNoCancel(t *testing.T) {
	for _, state := range []string{stateQueued, stateWaitingDeps} {
		for _, tc := range []struct {
			name, text, tag string
			model           *stubResponder
		}{
			{name: "nil responder", text: "现在什么情况", tag: "triage-unavailable"},
			{name: "triage failure", text: "现在什么情况", tag: "triage-failed"},
			{name: "misplaced slash", text: "/reply 继续", tag: "slash-invalid"},
		} {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				svc, st, daemon := frontDeskHarness(t, state, nil)
				if tc.tag == "triage-failed" {
					svc.Responder = stubErr(errors.New("provider unavailable\nGITHUB_TOKEN=ghp_SECRETVALUE123"))
				} else {
					svc.Responder = nil
				}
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
			svc, st, daemon := frontDeskHarness(t, stateRunning, nil)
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

func TestRecoveryFreshnessDoesNotAddReadsOnSuccess(t *testing.T) {
	for _, intent := range []string{responder.IntentChat, responder.IntentSteer} {
		t.Run(intent, func(t *testing.T) {
			svc, st, daemon := frontDeskHarness(t, stateRunning, nil)
			reads := countRecoveryTaskReads(svc, daemon)
			svc.Responder = stubIntent(intent, "正常答复")
			deliver(t, svc, testOther, "请检查标题")
			if *reads != 1 {
				t.Fatalf("successful %s used %d task detail reads", intent, *reads)
			}
			if intent == responder.IntentChat {
				if got := outboxText(t, st, outboxKey("hint", testIssue, "ask", testMsgID)); got != "正常答复" {
					t.Fatalf("ordinary reply = %q", got)
				}
				if len(daemon.recorded()) != 0 {
					t.Fatal("ordinary reply made a mutation")
				}
				return
			}
			key := store.ActionKey(testBot, testMsgID)
			raw, err := st.LoadAction(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			var plan actionPlan
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			if string(plan.JournalVersion) != actionJournalVersion || daemon.countMutations("/steer") != 1 {
				t.Fatalf("dispatch failed to persist a current journal plan and post once: %s", raw)
			}
		})
	}
}
