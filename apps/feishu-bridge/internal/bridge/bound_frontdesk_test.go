package bridge

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/responder"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// frontDeskHarness wires the offline front-desk fixture: a bound thread for
// testIssue linked to task t1, an in-memory (RoundTripper-only) daemon and
// the given task state/attention. No httptest server is ever created.
func frontDeskHarness(t *testing.T, state string, attention *daemonclient.Attention) (*Service, *store.Store, *mockDaemon) {
	t.Helper()
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	t.Cleanup(daemon.close)
	svc.Owners[testRepo] = daemon.roundTripperClient()
	seedTaskBinding(t, st)
	task := testTask(state)
	daemon.setTask(task, attention)
	return svc, st, daemon
}

// deliver submits one inbound message for the harness's fixed message id.
func deliver(t *testing.T, svc *Service, sender, text string, shape ...func(*Message)) {
	t.Helper()
	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: sender, Text: text, CreatedAt: testMsgAt,
	}
	for _, f := range shape {
		f(&msg)
	}
	if handled, err := svc.HandleMessage(context.Background(), msg); err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
}

// mentionOthers / attach mark the disqualifier DTO fields.
func mentionOthers(m *Message) { m.MentionsOthers = true }

func attach(m *Message) { m.HasAttachments = true }

// TestInformationalIntentsAcrossStates pins the read-only contract for
// chat / clarify / question outcomes in every writable phase: the model
// answer is queued verbatim under the ask key and NOTHING is ever mutated.
func TestInformationalIntentsAcrossStates(t *testing.T) {
	phases := []struct {
		state     string
		attention *daemonclient.Attention
	}{
		{"running", nil},
		{"needs_input", testAttention("needs_input", 7, 3)},
		{"ready_to_merge", testAttention("ready_to_merge", 9, 5)},
		{"queued", nil},
		{"reconcile", testAttention("reconcile_required", 11, 8)},
	}
	intents := []struct {
		intent string
		reply  string
	}{
		{responder.IntentChat, "你好，这里是小助手。"},
		{responder.IntentClarify, "你想调整哪一部分？"},
		{responder.IntentReply, "任务正在运行，已完成约一半。"},
	}
	for _, phase := range phases {
		for _, it := range intents {
			t.Run(phase.state+"/"+it.intent, func(t *testing.T) {
				svc, st, daemon := frontDeskHarness(t, phase.state, phase.attention)
				model := stubIntent(it.intent, it.reply)
				svc.Responder = model

				deliver(t, svc, testOther, "随便问点什么")
				if got := daemon.countMutations("/t1/"); got != 0 {
					t.Fatalf("informational intent mutated the task: %+v", daemon.recorded())
				}
				if model.callCount() != 1 {
					t.Fatalf("model calls = %d, want 1", model.callCount())
				}
				text := outboxText(t, st, "hint:"+testIssue+":ask:"+testMsgID)
				if !strings.Contains(text, it.reply) {
					t.Fatalf("ask reply %q missing model text %q", text, it.reply)
				}
			})
		}
	}
}

// TestNaturalAnswerAndSteerAccepted: natural answer / steering classified by
// the responder dispatch with the exact user text (never model-derived) and
// acknowledge under the single action-outcome key.
func TestNaturalAnswerAndSteerAccepted(t *testing.T) {
	t.Run("steer in running", func(t *testing.T) {
		svc, st, daemon := frontDeskHarness(t, "running", nil)
		svc.Responder = stubIntent(responder.IntentSteer, "")

		deliver(t, svc, testOther, "把标题改短")
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.Contains(calls[0].Path, "/steer") {
			t.Fatalf("steer not dispatched: %+v", calls)
		}
		if !strings.Contains(calls[0].Body, `"text":"把标题改短"`) {
			t.Fatalf("steer body must carry the exact user text: %s", calls[0].Body)
		}
		if got := outboxText(t, st, testActKey); got != "已收到，修改意见已转达给 Lead。" {
			t.Fatalf("steer ack = %q", got)
		}
	})
	t.Run("answer in needs_input carries attention CAS", func(t *testing.T) {
		svc, st, daemon := frontDeskHarness(t, "needs_input", testAttention("needs_input", 7, 3))
		svc.Responder = stubIntent(responder.IntentAnswer, "")

		deliver(t, svc, testOther, "蓝色")
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.Contains(calls[0].Path, "/reply") {
			t.Fatalf("answer not dispatched: %+v", calls)
		}
		for _, sub := range []string{`"text":"蓝色"`, `"attention_id":7`, `"revision":3`} {
			if !strings.Contains(calls[0].Body, sub) {
				t.Fatalf("answer body %s missing %s", calls[0].Body, sub)
			}
		}
		if got := outboxText(t, st, testActKey); got != "已收到，任务已按你的回复继续推进。" {
			t.Fatalf("answer ack = %q", got)
		}
	})
}

// TestAcceptedAnswerAckAppendsQueueSnapshot: when the accepted answer sends
// the task back to the queue, the acknowledgement is enriched with the live
// (bounded) queue snapshot.
func TestAcceptedAnswerAckAppendsQueueSnapshot(t *testing.T) {
	svc, st, daemon := frontDeskHarness(t, "needs_input", testAttention("needs_input", 7, 3))
	svc.Responder = stubIntent(responder.IntentAnswer, "")
	daemon.setMutationResult(map[string]any{
		"id": "t1", "issue_key": testIssue, "repo": testRepo,
		"issue_number": 7, "state": "queued", "revision": 3,
	})
	used, capacity := 2, 2
	draining := false
	// status 0 = healthy probe (any non-zero injects a failure).
	daemon.setNodeInfo(&daemonclient.NodeInfo{
		NodeID: testNode, Healthy: true,
		Slots:    &daemonclient.NodeSlots{Used: &used, Capacity: &capacity},
		Draining: &draining,
	}, 0)
	queuedCopy := testTask("queued")
	queuedCopy.Revision = 3
	active := daemonclient.Task{ID: "t2", IssueKey: "owner/project#8", Repo: "owner/project", IssueNumber: 8, State: stateRunning}
	daemon.setSnapshot([]daemonclient.Task{queuedCopy, active}, "")

	deliver(t, svc, testOther, "蓝色")
	text := outboxText(t, st, testActKey)
	if !strings.Contains(text, "已收到你的答复，任务已重新排队，继续处理。") {
		t.Fatalf("base ack missing: %q", text)
	}
	if !strings.Contains(text, "节点当前排队任务共 1 个") || !strings.Contains(text, "节点并发槽位 2/2 已占用") || !strings.Contains(text, active.IssueKey) {
		t.Fatalf("queue snapshot missing from ack: %q", text)
	}
}

// TestMissingQueueSnapshotKeepsBaseAck: a failed snapshot probe and an
// unavailable node-info probe degrade silently — the base acknowledgement
// survives unchanged.
func TestMissingQueueSnapshotKeepsBaseAck(t *testing.T) {
	svc, st, daemon := frontDeskHarness(t, "needs_input", testAttention("needs_input", 7, 3))
	svc.Responder = stubIntent(responder.IntentAnswer, "")
	daemon.setMutationResult(map[string]any{
		"id": "t1", "issue_key": testIssue, "repo": testRepo,
		"issue_number": 7, "state": "queued", "revision": 3,
	})
	daemon.setSnapshotFailure(http.StatusServiceUnavailable)
	// GET /api/v1/node/info stays 404 (probe degrades).

	deliver(t, svc, testOther, "蓝色")
	if got := outboxText(t, st, testActKey); got != "已收到你的答复，任务已重新排队，继续处理。" {
		t.Fatalf("ack must survive a missing queue snapshot unchanged, got %q", got)
	}
}

// TestKnownSlashBypassesModel: recognized slash attempts dispatch
// deterministically; an error-injected model proves they never triage.
func TestKnownSlashBypassesModel(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		attention *daemonclient.Attention
		sender    string
		text      string
		path      string
		ack       string
	}{
		{
			name: "/steer", state: "running", sender: testOther,
			text: "/steer 把标题改短", path: "/steer", ack: "已收到，修改意见已转达给 Lead。",
		},
		{
			name: "/reply", state: "needs_input", attention: testAttention("needs_input", 7, 3),
			sender: testOther, text: "/reply 蓝色", path: "/reply", ack: "已收到，任务已按你的回复继续推进。",
		},
		{
			name: "/resume", state: "reconcile", attention: testAttention("reconcile_required", 11, 8),
			sender: testApprover, text: "/resume", path: "/actions/resume", ack: "已接受恢复指令，任务将核对当前状态后处理。",
		},
		// ("/cancel" in queued phases is a deterministic REFUSAL now, not a
		// dispatch: covered by TestQueuedCancelDisabledForFeishu.)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := frontDeskHarness(t, tc.state, tc.attention)
			model := stubErr(errors.New("model must never be called for known slash commands"))
			svc.Responder = model

			deliver(t, svc, tc.sender, tc.text)
			if model.callCount() != 0 {
				t.Fatalf("known slash command reached the model (%d calls)", model.callCount())
			}
			calls := daemon.recorded()
			if len(calls) != 1 || !strings.Contains(calls[0].Path, tc.path) {
				t.Fatalf("expected one POST %s, got %+v", tc.path, calls)
			}
			if got := outboxText(t, st, testActKey); got != tc.ack {
				t.Fatalf("ack = %q, want %q", got, tc.ack)
			}
		})
	}
}

// TestPunctuatedQuestionCommandsNeverMutate: a trailing question mark makes
// "/cancel?" and "/resume?" non-authoritative — they may never dispatch the
// privileged action.
func TestPunctuatedQuestionCommandsNeverMutate(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		attention *daemonclient.Attention
		sender    string
		text      string
	}{
		{"running /cancel?", "running", nil, testApprover, "/cancel?"},
		{"needs_input /cancel?", "needs_input", testAttention("needs_input", 7, 3), testRequester, "/cancel?"},
		{"reconcile /resume?", "reconcile", testAttention("reconcile_required", 11, 8), testApprover, "/resume?"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := frontDeskHarness(t, tc.state, tc.attention)

			deliver(t, svc, tc.sender, tc.text)
			if got := daemon.countMutations("/t1/"); got != 0 {
				t.Fatalf("punctuated question mutated the task: %+v", daemon.recorded())
			}
			if countKeys(t, st, "hint:") == 0 {
				t.Fatalf("expected a safe hint for the punctuated question")
			}
		})
	}
}

// TestNaturalQuestionAndDisqualifiedPrivilegedNeverMutate: model-classified
// approve/cancel never fire on question-shaped messages or on mention /
// attachment disqualifiers. Disqualified reconcile slash commands receive
// deterministic guidance.
func TestNaturalQuestionAndDisqualifiedPrivilegedNeverMutate(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		attention *daemonclient.Attention
		sender    string
		text      string
		shape     []func(*Message)
		model     *stubResponder
	}{
		{
			name: "natural approve in question form", state: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "可以合并吗？", model: stubIntent(responder.IntentApproveMerge, ""),
		},
		{
			name: "natural approve with mention disqualifier", state: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "批准", shape: []func(*Message){mentionOthers},
			model: stubIntent(responder.IntentApproveMerge, ""),
		},
		{
			name: "natural approve with attachment disqualifier", state: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "批准", shape: []func(*Message){attach},
			model: stubIntent(responder.IntentApproveMerge, ""),
		},
		{
			name: "natural cancel in question form", state: "queued",
			sender: testRequester, text: "先取消掉吧？",
			model: stubIntent(responder.IntentCancel, ""),
		},
		{
			name: "natural cancel with attachment disqualifier", state: "queued",
			sender: testRequester, text: "取消这个任务", shape: []func(*Message){attach},
			model: stubIntent(responder.IntentCancel, ""),
		},
		{
			name: "disqualified reconcile slash receives guidance", state: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume", shape: []func(*Message){mentionOthers},
			model: stubIntent(responder.IntentChat, "请单独发送指令。"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := frontDeskHarness(t, tc.state, tc.attention)
			svc.Responder = tc.model

			deliver(t, svc, tc.sender, tc.text, tc.shape...)
			if got := daemon.countMutations("/t1/"); got != 0 {
				t.Fatalf("disqualified/question message mutated the task: %+v", daemon.recorded())
			}
			if countKeys(t, st, "hint:") == 0 {
				t.Fatalf("expected a consumed-with-guidance hint")
			}
		})
	}
}

// TestUnauthorizedNaturalApproveAndResume: model-classified privileged
// intents are re-checked in Go against the approver list before any write.
func TestUnauthorizedNaturalApproveAndResume(t *testing.T) {
	t.Run("natural approve by non-approver", func(t *testing.T) {
		svc, st, daemon := frontDeskHarness(t, "ready_to_merge", testAttention("ready_to_merge", 9, 5))
		svc.Responder = stubIntent(responder.IntentApproveMerge, "")

		deliver(t, svc, testOther, "我觉得可以合并了")
		if got := daemon.countMutations("/t1/"); got != 0 {
			t.Fatalf("unauthorized natural approval mutated the task: %+v", daemon.recorded())
		}
		if got := countKeys(t, st, "hint:"); got == 0 {
			t.Fatalf("expected the approver-required hint")
		}
	})
	t.Run("natural resume by non-approver", func(t *testing.T) {
		svc, st, daemon := frontDeskHarness(t, "reconcile", testAttention("reconcile_required", 11, 8))
		svc.Responder = stubIntent(responder.IntentResume, "")

		deliver(t, svc, testOther, "让它继续跑吧")
		if got := daemon.countMutations("/t1/"); got != 0 {
			t.Fatalf("unauthorized natural resume mutated the task: %+v", daemon.recorded())
		}
		if got := countKeys(t, st, "hint:"); got == 0 {
			t.Fatalf("expected the approver-required hint")
		}
	})
}

func TestNaturalReconcileKeepsModelRecoveryCommandsInert(t *testing.T) {
	svc, st, daemon := frontDeskHarness(t, stateReconcile, testAttention(kindReconcile, 11, 8))
	svc.Responder = stubIntent(responder.IntentReply, "请回复 /retry-merge 或 /resume --confirm。")
	deliver(t, svc, testOther, "现在需要做什么？")
	got := outboxText(t, st, outboxKey("hint", testIssue, "ask", testMsgID))
	if !strings.Contains(got, "请回复") || strings.Contains(got, "/retry-merge") || strings.Contains(got, "/resume --confirm") {
		t.Fatalf("model reply advertised an explicit recovery command: %q", got)
	}
	if len(daemon.recorded()) != 0 {
		t.Fatalf("model reply mutated the task: %+v", daemon.recorded())
	}
}

func TestNaturalReconcileUsesOnlyOrdinaryActions(t *testing.T) {
	t.Run("resume never forwards model or user text as command authorization", func(t *testing.T) {
		attention := testAttention(kindReconcile, 11, 8)
		svc, _, daemon := frontDeskHarness(t, stateReconcile, attention)
		task := testTask(stateReconcile)
		task.PendingEffect = "push:refs/heads/preview"
		daemon.setTask(task, attention)
		svc.Responder = stubIntent(responder.IntentResume, "/resume --confirm")

		deliver(t, svc, testApprover, "请回查上一次的执行结果")
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.HasSuffix(calls[0].Path, "/actions/resume") ||
			!strings.Contains(calls[0].Body, `"attention_id":11`) ||
			!strings.Contains(calls[0].Body, `"revision":8`) || strings.Contains(calls[0].Body, `"text"`) {
			t.Fatalf("expected an ordinary resume with attention CAS: %+v", calls)
		}
	})
	t.Run("a model cannot authorize merge recovery", func(t *testing.T) {
		attention := testAttention(kindReconcile, 11, 8)
		svc, st, daemon := frontDeskHarness(t, stateReconcile, attention)
		task := testTask(stateReconcile)
		task.PendingEffect = "merge:pr/12"
		daemon.setTask(task, attention)
		svc.Responder = recoveryResponder(func(_ context.Context, req responder.Request) (responder.Result, error) {
			for _, action := range req.AllowedActions {
				if action == responder.IntentResolveUnmerged {
					t.Fatalf("model was offered explicit recovery: %+v", req.AllowedActions)
				}
			}
			return responder.Result{Intent: responder.IntentResolveUnmerged}, nil
		})

		deliver(t, svc, testApprover, "请收尾上一次的合并")
		if calls := daemon.recorded(); len(calls) != 0 {
			t.Fatalf("model attempted explicit recovery: %+v", calls)
		}
		if _, err := st.LoadAction(t.Context(), store.ActionKey(testBot, testMsgID)); !isNotFound(err) {
			t.Fatalf("model persisted a recovery plan, err=%v", err)
		}
	})
}

// TestNaturalApprovalCarriesAttentionCAS: the accepted natural approval posts
// the open attention's id and revision (CAS) and acknowledges under the
// outcome key.
func TestNaturalApprovalCarriesAttentionCAS(t *testing.T) {
	svc, st, daemon := frontDeskHarness(t, "ready_to_merge", testAttention("ready_to_merge", 9, 5))
	svc.Responder = stubIntent(responder.IntentApproveMerge, "")

	deliver(t, svc, testApprover, "可以合并，谢谢")
	calls := daemon.recorded()
	if len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/approve_merge") {
		t.Fatalf("approval not dispatched: %+v", calls)
	}
	for _, sub := range []string{`"attention_id":9`, `"revision":5`} {
		if !strings.Contains(calls[0].Body, sub) {
			t.Fatalf("approval body %s missing %s", calls[0].Body, sub)
		}
	}
	if got := outboxText(t, st, testActKey); got != "已接受合并确认，任务进入合并流程。" {
		t.Fatalf("approval ack = %q", got)
	}
}

// TestReconcileCancelGatekeeping: reconcile cancel keeps its daemon
// allowance (open attention, approvers only). The daemon checks unresolved
// active runs, and both dispatch paths carry the attention CAS.
func TestReconcileCancelGatekeeping(t *testing.T) {
	t.Run("slash cancel allowed with open attention and no pending effect", func(t *testing.T) {
		svc, _, daemon := frontDeskHarness(t, "reconcile", testAttention("reconcile_required", 11, 8))
		daemon.setTask(testTask("reconcile"), testAttention("reconcile_required", 11, 8))

		deliver(t, svc, testApprover, "/cancel")
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/cancel") {
			t.Fatalf("reconcile cancel not dispatched: %+v", calls)
		}
	})
	t.Run("slash cancel is sent for daemon validation during a pending merge", func(t *testing.T) {
		svc, _, daemon := frontDeskHarness(t, "reconcile", testAttention("reconcile_required", 11, 8))
		task := testTask("reconcile")
		task.PendingEffect = "merge:pr-12"
		daemon.setTask(task, testAttention("reconcile_required", 11, 8))
		daemon.setRuns(task.ID, []daemonclient.TaskRun{}, true)

		deliver(t, svc, testApprover, "/cancel")
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/cancel") ||
			!strings.Contains(calls[0].Body, `"attention_id":11`) ||
			!strings.Contains(calls[0].Body, `"revision":8`) {
			t.Fatalf("expected a reconcile cancel with CAS: %+v", calls)
		}
	})
	t.Run("natural cancel carries attention CAS", func(t *testing.T) {
		svc, st, daemon := frontDeskHarness(t, "reconcile", testAttention("reconcile_required", 11, 8))
		svc.Responder = stubIntent(responder.IntentCancel, "")

		deliver(t, svc, testApprover, "取消这个任务")
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/cancel") {
			t.Fatalf("natural cancel not dispatched: %+v", calls)
		}
		for _, sub := range []string{`"attention_id":11`, `"revision":8`} {
			if !strings.Contains(calls[0].Body, sub) {
				t.Fatalf("cancel body %s missing %s", calls[0].Body, sub)
			}
		}
		if got := outboxText(t, st, testActKey); got != "已接受取消指令，任务已取消。" {
			t.Fatalf("cancel ack = %q", got)
		}
	})
}

// TestQueuedCancelDisabledForFeishu: queued/waiting_deps Feishu
// cancellation is disabled at the entry point. Every /cancel form — any
// sender, payload, casing or mention disqualifier — consumes with the same
// scoped read-only guidance: no model call, no durable plan, no write and
// no command menu. The stable requester and approver run against the empty
// pending effect (harness default); one effect-bearing case pins that even
// a pending merge never opens a queued write path.
func TestQueuedCancelDisabledForFeishu(t *testing.T) {
	for _, state := range []string{stateQueued, stateWaitingDeps} {
		for _, tc := range []struct {
			name, sender, text, effect string
			shape                      []func(*Message)
		}{
			{name: "requester bare", sender: testRequester, text: "/cancel"},
			{name: "approver bare", sender: testApprover, text: "/cancel"},
			{name: "denied sender", sender: testOther, text: "/cancel"},
			{name: "with payload", sender: testRequester, text: "/cancel 明天再说"},
			{name: "uppercase", sender: testRequester, text: "/CANCEL"},
			{name: "mention disqualifier", sender: testRequester, text: "/cancel", shape: []func(*Message){mentionOthers}},
			{name: "approver with pending merge effect", sender: testApprover, text: "/cancel", effect: "merge:pr-12"},
		} {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				svc, st, daemon := frontDeskHarness(t, state, nil)
				if tc.effect != "" {
					task := testTask(state)
					task.PendingEffect = tc.effect
					daemon.setTask(task, nil)
				}
				model := stubErr(errors.New("model must never be called for /cancel"))
				svc.Responder = model

				deliver(t, svc, tc.sender, tc.text, tc.shape...)
				if got := daemon.countMutations("/t1/"); got != 0 {
					t.Fatalf("queued cancel dispatched a write: %+v", daemon.recorded())
				}
				if model.callCount() != 0 {
					t.Fatalf("queued /cancel reached the model (%d calls)", model.callCount())
				}
				text := outboxText(t, st, "hint:"+testIssue+":cancel-queued:"+testMsgID)
				if !strings.Contains(text, "暂不支持在话题内取消") || strings.Contains(text, "/cancel") {
					t.Fatalf("scoped guidance must not offer routes: %q", text)
				}
				key := store.ActionKey(testBot, testMsgID)
				if _, err := st.LoadAction(context.Background(), key); !isNotFound(err) {
					t.Fatalf("queued cancel must not persist an action plan, err=%v", err)
				}
			})
		}
	}
}

// TestQueuedNaturalCancelStaysReadOnly: bound natural Q&A keeps working in
// queued phases, and a model-misclassified cancel intent takes the normal
// phase-ineligible fallback (triage-invalid, refreshed task facts) — never a
// queue-only mutation and never stale queued advice. The classifier prompt
// itself must not advertise any queued action.
func TestQueuedNaturalCancelStaysReadOnly(t *testing.T) {
	for _, state := range []string{stateQueued, stateWaitingDeps} {
		t.Run(state, func(t *testing.T) {
			svc, st, daemon := frontDeskHarness(t, state, nil)
			model := stubIntent(responder.IntentCancel, "")
			svc.Responder = model

			deliver(t, svc, testRequester, "取消这个任务")
			if got := daemon.countMutations("/t1/"); got != 0 {
				t.Fatalf("misclassified natural cancel mutated the task: %+v", daemon.recorded())
			}
			if model.callCount() != 1 {
				t.Fatalf("model calls = %d, want 1", model.callCount())
			}
			if allowed := model.lastRequest().AllowedActions; len(allowed) != 0 {
				t.Fatalf("queued AllowedActions must be empty, got %v", allowed)
			}
			text := outboxText(t, st, "hint:"+testIssue+":triage-invalid:"+testMsgID)
			if !strings.Contains(text, "模型返回了不可用意图") ||
				strings.Contains(text, "/cancel") || strings.Contains(text, "取消") {
				t.Fatalf("phase-ineligible fallback must offer no routes: %q", text)
			}
		})
	}
}

// TestQueuedCancelInterleaveNeverServesQueuedAdvice: a cancel classified
// against a queued snapshot that has since moved to running hits the phase
// gate with stale facts; the recovery refresh drops the stale detail, so the
// user never receives queued-phase advice for a running task and nothing is
// written.
func TestQueuedCancelInterleaveNeverServesQueuedAdvice(t *testing.T) {
	svc, st, daemon := frontDeskHarness(t, stateQueued, nil)
	task := testTask(stateQueued)
	svc.Responder = recoveryResponder(func(_ context.Context, _ responder.Request) (responder.Result, error) {
		// The task goes queued → running while the classifier is out.
		task.State = stateRunning
		task.Revision++
		daemon.setTask(task, nil)
		return responder.Result{Intent: responder.IntentCancel}, nil
	})

	deliver(t, svc, testRequester, "取消这个任务")
	if got := daemon.countMutations("/t1/"); got != 0 {
		t.Fatalf("interleaved cancel mutated the task: %+v", daemon.recorded())
	}
	text := outboxText(t, st, "hint:"+testIssue+":triage-invalid:"+testMsgID)
	if strings.Contains(text, "排队") || strings.Contains(text, "/cancel") || strings.Contains(text, "取消") {
		t.Fatalf("stale queued advice must never be served: %q", text)
	}
	if !strings.Contains(text, "模型返回了不可用意图") {
		t.Fatalf("expected the phase-ineligible fallback notice: %q", text)
	}
}

// TestTriageFailureConsumedWithRedactedSafeGuidance: a failing classifier
// consumes the message with a single-line, credential-redacted cause and
// only the commands lawful in the current phase — never a fallback write.
func TestTriageFailureConsumedWithRedactedSafeGuidance(t *testing.T) {
	svc, st, daemon := frontDeskHarness(t, "running", nil)
	svc.Responder = stubErr(errors.New("engine crashed\nGITHUB_TOKEN=ghp_SECRETVALUE123"))

	deliver(t, svc, testOther, "顺便把文档也更新一下")
	if got := daemon.countMutations("/t1/"); got != 0 {
		t.Fatalf("triage failure must never write: %+v", daemon.recorded())
	}
	text := outboxText(t, st, "hint:"+testIssue+":triage-failed:"+testMsgID)
	if !strings.Contains(text, "暂时无法处理这条消息") {
		t.Fatalf("expected conservative guidance, got %q", text)
	}
	if !strings.Contains(text, "/steer") {
		t.Fatalf("guidance must list the lawful running-phase command: %q", text)
	}
	if strings.Contains(text, "ghp_SECRETVALUE123") {
		t.Fatalf("credential leaked into guidance: %q", text)
	}
	if strings.ContainsAny(text, "\n\r") {
		t.Fatalf("guidance must be single-line: %q", text)
	}
}

// staleAt returns a message timestamp older than every test attention.
func staleAt(m *Message) { m.CreatedAt = staleMsgAt }

// TestNaturalApprovalFreshnessGuard: a model-classified approval from an
// older-than-attention timestamp is consumed with a prompt, never approved —
// the same trusted-source freshness gate as the deterministic path.
func TestNaturalApprovalFreshnessGuard(t *testing.T) {
	svc, st, daemon := frontDeskHarness(t, "ready_to_merge", testAttention("ready_to_merge", 9, 5))
	svc.Responder = stubIntent(responder.IntentApproveMerge, "")

	deliver(t, svc, testApprover, "批准吧", staleAt)
	if got := daemon.countMutations("/t1/"); got != 0 {
		t.Fatalf("stale natural approval mutated the task: %+v", daemon.recorded())
	}
	if countKeys(t, st, "hint:") == 0 {
		t.Fatalf("expected the re-send-confirmation prompt")
	}
}

// TestReconcileTriageFailureOnlyOffersSettledCommands: triage failures in
// reconcile keep the redacted cause and offer exactly the commands lawful
// under the current task facts. Every suggestion requires known-settled run
// history (missing, null, active or unknown statuses fail closed), and the
// explicit delivery /resume --confirm additionally requires the open
// attention revision to equal the task revision, while plain /resume and
// /cancel stay available either way and merge keeps advertising
// /retry-merge without any equality.
func TestReconcileTriageFailureOnlyOffersSettledCommands(t *testing.T) {
	for _, tc := range []struct {
		name            string
		pending         string
		runs            []daemonclient.TaskRun
		present         bool
		attentionRev    int64
		wantPlainResume bool
		wantConfirm     bool
		wantUnmerged    bool
		wantCancel      bool
	}{
		{name: "omitted run history fails closed", pending: "merge:pr/12"},
		{name: "null run history fails closed", present: true},
		{name: "active run fails closed", pending: "merge:pr/12",
			runs: []daemonclient.TaskRun{{Status: "running"}}, present: true},
		{name: "starting run fails closed",
			runs: []daemonclient.TaskRun{{Status: "starting"}}, present: true},
		{name: "unknown future status fails closed", pending: "merge:pr/12",
			runs: []daemonclient.TaskRun{{Status: "future-unknown-status"}}, present: true},
		{name: "empty explicit history settles", runs: []daemonclient.TaskRun{}, present: true,
			wantPlainResume: true, wantCancel: true},
		{name: "settled historical run", pending: "push:branch",
			runs: []daemonclient.TaskRun{{Status: "failed"}}, present: true,
			wantPlainResume: true, wantCancel: true},
		{name: "live binding advertises the delivery confirm", pending: "push:branch",
			runs: []daemonclient.TaskRun{}, present: true, attentionRev: 2,
			wantPlainResume: true, wantConfirm: true, wantCancel: true},
		{name: "stale binding keeps the delivery confirm hidden", pending: "push:branch",
			runs: []daemonclient.TaskRun{}, present: true, attentionRev: 9,
			wantPlainResume: true, wantCancel: true},
		{name: "merge fidelity ignores the binding", pending: "merge:pr/12",
			runs: []daemonclient.TaskRun{}, present: true, attentionRev: 9,
			wantPlainResume: true, wantUnmerged: true, wantCancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.attentionRev == 0 {
				tc.attentionRev = 8
			}
			attention := testAttention(kindReconcile, 11, tc.attentionRev)
			svc, st, daemon := frontDeskHarness(t, stateReconcile, attention)
			task := testTask(stateReconcile)
			task.PendingEffect = tc.pending
			daemon.setTask(task, attention)
			daemon.setRuns(task.ID, tc.runs, tc.present)
			svc.Responder = stubErr(errors.New("unavailable"))
			deliver(t, svc, testApprover, "现在怎么处理")
			hint := outboxText(t, st, "hint:"+testIssue+":triage-failed:"+testMsgID)
			if hasPlainResume(hint) != tc.wantPlainResume ||
				strings.Contains(hint, "/resume --confirm") != tc.wantConfirm ||
				strings.Contains(hint, "/retry-merge") != tc.wantUnmerged ||
				strings.Contains(hint, "/cancel") != tc.wantCancel {
				t.Fatalf("unexpected reconcile commands: %q", hint)
			}
			if got := daemon.recorded(); len(got) != 0 {
				t.Fatalf("triage failure made writes: %+v", got)
			}
		})
	}
}

// Exercise the production Responder, the mock Daemon HTTP API, and the SQLite outbox together.
func TestFrontDeskProductionResponderRejectsDisallowedRecovery(t *testing.T) {
	const script = `#!/bin/sh
cat >/dev/null
printf '%s' '{"intent":"resolve_unmerged","reply":"已按未合并收尾"}'
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pi"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name, sender, runStatus string
		replaceBinding          bool
		wantCommands            bool
	}{
		{name: "active run", sender: testApprover, runStatus: "running"},
		{name: "settled run", sender: testApprover, runStatus: "interrupted", wantCommands: true},
		{name: "unauthorized sender", sender: testOther, runStatus: "interrupted"},
		{name: "replaced binding", sender: testApprover, runStatus: "interrupted", replaceBinding: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attention := testAttention(kindReconcile, 11, 8)
			svc, st, daemon := frontDeskHarness(t, stateReconcile, attention)
			task := testTask(stateReconcile)
			task.PendingEffect = "merge:pr/12"
			daemon.setTask(task, attention)
			daemon.setRuns(task.ID, []daemonclient.TaskRun{{Status: tc.runStatus}}, true)
			svc.Responder = responder.New("fixture", nil)

			reads := 0
			transport := daemon.transport(nil)
			svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks/t1" {
						reads++
						if tc.replaceBinding && reads == 2 {
							// Simulate a replaced binding while the Daemon still returns the same task.
							err := st.Change(r.Context(), func(tx *store.Tx) error {
								_, err := tx.Exec("UPDATE thread_bindings SET task_id=? WHERE issue_key=?", "replacement-task", testIssue)
								return err
							})
							if err != nil {
								t.Errorf("replace binding: %v", err)
							}
						}
					}
					return transport(r)
				}),
			})

			deliver(t, svc, tc.sender, "请按未合并收尾")
			if calls := daemon.recorded(); reads != 2 || len(calls) != 0 {
				t.Fatalf("task detail reads = %d, want 2; POSTs = %+v", reads, calls)
			}
			if _, err := st.LoadAction(t.Context(), store.ActionKey(testBot, testMsgID)); !isNotFound(err) {
				t.Fatalf("rejected classification persisted an action plan: %v", err)
			}
			if countKeys(t, st, "hint:") != 1 {
				t.Fatalf("expected one recovery hint, got keys %v", pendingKeys(t, st))
			}
			text := outboxText(t, st, outboxKey("hint", testIssue, "triage-failed", testMsgID))
			want := "暂时无法处理这条消息（front desk: intent not permitted in this phase）。"
			if tc.wantCommands {
				want += "当前可用指令：/resume（核对是否已合并）、/retry-merge（确认未合并并重试合并）、/cancel 取消任务。"
			}
			if text != want {
				t.Fatalf("unexpected recovery notice: %q", text)
			}
		})
	}
}
