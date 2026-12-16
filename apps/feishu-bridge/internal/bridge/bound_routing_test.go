package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// boundRoutingHarness wires the offline bound-thread fixture: a bound thread for
// testIssue linked to task t1, an in-memory (RoundTripper-only) daemon and
// the given task state/attention. No httptest server is ever created.
func boundRoutingHarness(t *testing.T, state string, attention *daemonclient.Attention) (*Service, *store.Store, *mockDaemon) {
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

// TestAcceptedAnswerAckAppendsQueueSnapshot: when the accepted answer sends
// the task back to the queue, the acknowledgement is enriched with the live
// (bounded) queue snapshot.
func TestAcceptedAnswerAckAppendsQueueSnapshot(t *testing.T) {
	svc, st, daemon := boundRoutingHarness(t, "needs_input", testAttention("needs_input", 7, 3))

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
	svc, st, daemon := boundRoutingHarness(t, "needs_input", testAttention("needs_input", 7, 3))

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

// TestKnownSlashDispatch checks the endpoint and acknowledgement.
func TestKnownSlashDispatch(t *testing.T) {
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
			svc, st, daemon := boundRoutingHarness(t, tc.state, tc.attention)

			deliver(t, svc, tc.sender, tc.text)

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
			svc, st, daemon := boundRoutingHarness(t, tc.state, tc.attention)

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

func TestNaturalQuestionAndDisqualifiedPrivilegedNeverMutate(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		attention *daemonclient.Attention
		sender    string
		text      string
		shape     []func(*Message)
	}{
		{
			name: "explicit approval command with mention disqualifier", state: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "/approve", shape: []func(*Message){mentionOthers},
		},
		{
			name: "explicit approval command with attachment disqualifier", state: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "/approve", shape: []func(*Message){attach},
		},
		{
			name: "natural cancel in question form", state: "queued",
			sender: testRequester, text: "先取消掉吧？",
		},
		{
			name: "natural cancel with attachment disqualifier", state: "queued",
			sender: testRequester, text: "取消这个任务", shape: []func(*Message){attach},
		},
		{
			name: "disqualified reconcile slash receives guidance", state: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume", shape: []func(*Message){mentionOthers},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, tc.state, tc.attention)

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

func TestReconcileCancelGatekeeping(t *testing.T) {
	t.Run("slash cancel allowed with open attention and no pending effect", func(t *testing.T) {
		svc, _, daemon := boundRoutingHarness(t, "reconcile", testAttention("reconcile_required", 11, 8))
		daemon.setTask(testTask("reconcile"), testAttention("reconcile_required", 11, 8))

		deliver(t, svc, testApprover, "/cancel")
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/cancel") {
			t.Fatalf("reconcile cancel not dispatched: %+v", calls)
		}
	})
	t.Run("slash cancel is sent for daemon validation during a pending merge", func(t *testing.T) {
		svc, _, daemon := boundRoutingHarness(t, "reconcile", testAttention("reconcile_required", 11, 8))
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
}

// TestQueuedCancelDisabledForFeishu: queued/waiting_deps Feishu
// cancellation is disabled at the entry point. Every /cancel form — any
// sender, payload, casing or mention disqualifier — consumes with the same
// scoped read-only guidance: no durable plan, no write and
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
				svc, st, daemon := boundRoutingHarness(t, state, nil)
				if tc.effect != "" {
					task := testTask(state)
					task.PendingEffect = tc.effect
					daemon.setTask(task, nil)
				}

				deliver(t, svc, tc.sender, tc.text, tc.shape...)
				if got := daemon.countMutations("/t1/"); got != 0 {
					t.Fatalf("queued cancel dispatched a write: %+v", daemon.recorded())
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

func trackBoundPiInvocations(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "pi-called")
	script := "#!/bin/sh\nprintf called > '" + marker + "'\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(dir, "pi"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	return marker
}

func TestNeedsInputNaturalAndExplicitUseSameReply(t *testing.T) {
	marker := trackBoundPiInvocations(t)
	const question = "蓝色\n可以吗？"
	for _, tc := range []struct{ name, text, payload, result string }{
		{"natural question", "  " + question + "  ", "  " + question + "  ", stateRunning},
		{"explicit reply", "  /RePlY  " + question + "  ", question, stateRunning},
		{"explicit reply with slash payload", " /reply /unknown argument ", "/unknown argument", stateRunning},
		{"natural answer", "蓝色", "蓝色", stateReviewing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateNeedsInput, testAttention(kindNeedsInput, 7, 3))
			daemon.setMutationResult(map[string]any{"id": "t1", "issue_key": testIssue, "repo": testRepo, "state": tc.result})
			reads := onlyScopedTaskReads(t, svc, daemon)
			deliver(t, svc, testOther, tc.text)
			calls := daemon.recorded()
			key := store.ActionKey(testBot, testMsgID)
			if len(calls) != 1 || calls[0].Path != "/api/v1/tasks/t1/reply" || calls[0].Key != key || *reads != 1 {
				t.Fatalf("reads=%d, calls=%+v", *reads, calls)
			}
			var got daemonclient.Command
			want := daemonclient.Command{Text: tc.payload, AttentionID: 7, Revision: 3}
			if err := json.Unmarshal([]byte(calls[0].Body), &got); err != nil || got != want {
				t.Fatalf("reply command=%+v, want %+v (decode error %v)", got, want, err)
			}
			raw, err := st.LoadAction(t.Context(), key)
			var plan actionPlan
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &plan); err != nil || plan.Kind != actReply || plan.ReplyKind != replyAnswer || plan.Command != want {
				t.Fatalf("saved plan=%+v, decode error=%v", plan, err)
			}
			if got := outboxText(t, st, testActKey); got != "已收到，任务已按你的回复继续推进。" {
				t.Fatalf("unexpected acknowledgement %q", got)
			}
		})
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("fake Pi marker must be absent, stat error=%v", err)
	}
}

func onlyScopedTaskReads(t *testing.T, svc *Service, daemon *mockDaemon) *int {
	t.Helper()
	reads := 0
	svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				if r.URL.Path != "/api/v1/tasks/t1" || r.URL.RawQuery != "" {
					t.Errorf("unexpected daemon read %s", r.URL)
				}
				reads++
			}
			return daemon.transport(nil)(r)
		}),
	})
	return &reads
}

func TestNeedsInputRejectsUnrecognizedLeadingSlash(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"unknown command", "  /unknown argument  "},
		{"bare slash", "\t / \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateNeedsInput, testAttention(kindNeedsInput, 7, 3))
			reads := onlyScopedTaskReads(t, svc, daemon)
			if IsDeterministicSlash(tc.text) {
				t.Fatalf("unrecognized slash entered the inbox priority path: %q", tc.text)
			}
			deliver(t, svc, testOther, tc.text)
			if *reads != 1 || len(daemon.recorded()) != 0 {
				t.Fatalf("reads=%d, writes=%+v", *reads, daemon.recorded())
			}
			if _, err := st.LoadAction(t.Context(), store.ActionKey(testBot, testMsgID)); !isNotFound(err) {
				t.Fatalf("unrecognized slash must have no plan: %v", err)
			}
			hint := outboxText(t, st, outboxKey("hint", testIssue, "slash-invalid", testMsgID))
			if !strings.HasPrefix(hint, slashRejection) || !slices.Equal(guidanceCommandPattern.FindAllString(hint, -1), []string{"/reply"}) {
				t.Fatalf("unexpected invalid-command guidance %q", hint)
			}
		})
	}
}

func TestNeedsInputStaleAttentionDoesNotPlanReply(t *testing.T) {
	wrongTask := testAttention(kindNeedsInput, 7, 3)
	wrongTask.TaskID = "another-task"
	for _, tc := range []struct {
		name      string
		attention *daemonclient.Attention
	}{
		{"missing", nil},
		{"closed", closedAttention(kindNeedsInput, 7, 3)},
		{"invalid ID", testAttention(kindNeedsInput, 0, 3)},
		{"invalid revision", testAttention(kindNeedsInput, 7, 0)},
		{"wrong task", wrongTask},
		{"wrong kind", testAttention(kindReadyToMerge, 7, 3)},
	} {
		for _, text := range []string{"蓝色可以吗？", "/reply 蓝色可以吗？"} {
			t.Run(tc.name+"/"+text, func(t *testing.T) {
				svc, st, daemon := boundRoutingHarness(t, stateNeedsInput, tc.attention)
				reads := onlyScopedTaskReads(t, svc, daemon)
				deliver(t, svc, testOther, text)
				if *reads != 1 || len(daemon.recorded()) != 0 {
					t.Fatalf("reads=%d, writes=%+v", *reads, daemon.recorded())
				}
				if _, err := st.LoadAction(t.Context(), store.ActionKey(testBot, testMsgID)); !isNotFound(err) {
					t.Fatalf("stale reply must have no plan: %v", err)
				}
				hint := outboxText(t, st, outboxKey("hint", testIssue, "stale-attention", testMsgID))
				if !strings.Contains(hint, "已过期") || strings.Contains(hint, "/") {
					t.Fatalf("unexpected stale hint %q", hint)
				}
			})
		}
	}
}

func TestBoundNaturalPhaseGuidanceUsesScopedTaskDetail(t *testing.T) {
	marker := trackBoundPiInvocations(t)
	for _, tc := range []struct {
		name, state, sender, text string
		phrase, effect            string
		commands                  []string
		shape                     func(*Message)
		runs                      string
	}{
		{name: "queued cancel-like", state: stateQueued, sender: testRequester, text: "取消它", phrase: "正在排队"},
		{name: "dependency wait", state: stateWaitingDeps, sender: testApprover, text: "何时开始？", phrase: "等待依赖"},
		{name: "reconcile merge", state: stateReconcile, sender: testApprover, text: "请按未合并收尾", phrase: "等待核对", effect: "merge:pr/12", commands: []string{"/resume", "/retry-merge", "/cancel"}},
		{name: "reconcile delivery", state: stateReconcile, sender: testApprover, text: "请继续刚才的操作", phrase: "等待核对", effect: "push:abc123", commands: []string{"/resume", "/resume --confirm", "/cancel"}},
		{name: "reconcile active run", state: stateReconcile, sender: testApprover, text: "恢复执行", phrase: "等待核对", effect: "merge:pr/12", runs: "running"},
		{name: "reconcile unauthorized", state: stateReconcile, sender: testOther, text: "取消任务", phrase: "等待核对", effect: "merge:pr/12"},
		{name: "reconcile mentions", state: stateReconcile, sender: testApprover, text: "取消任务", phrase: "等待核对", effect: "merge:pr/12", shape: mentionOthers},
		{name: "reconcile verify merge", state: stateReconcile, sender: testApprover, text: "下一步是什么？", phrase: mergeVerificationHint, effect: "verify_merge:abc123", commands: []string{"/resume", "/cancel"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := testTask(tc.state)
			task.PendingEffect = tc.effect
			var attention *daemonclient.Attention
			if kind := attentionKindFor(tc.state); kind != "" {
				attention = testAttention(kind, 7, task.Revision)
			}
			svc, st, daemon := boundRoutingHarness(t, tc.state, attention)
			daemon.setTask(task, attention)
			if tc.runs != "" {
				daemon.setRuns(task.ID, []daemonclient.TaskRun{{Status: tc.runs}}, true)
			}
			reads := onlyScopedTaskReads(t, svc, daemon)
			if tc.shape != nil {
				deliver(t, svc, tc.sender, tc.text, tc.shape)
			} else {
				deliver(t, svc, tc.sender, tc.text)
			}
			if *reads != 1 || len(daemon.recorded()) != 0 {
				t.Fatalf("reads=%d, writes=%+v", *reads, daemon.recorded())
			}
			if _, err := st.LoadAction(t.Context(), store.ActionKey(testBot, testMsgID)); !isNotFound(err) {
				t.Fatalf("guidance must have no action plan: %v", err)
			}
			hint := outboxText(t, st, outboxKey("hint", testIssue, "phase-guidance", testMsgID))
			if commands := guidanceCommandPattern.FindAllString(hint, -1); !strings.Contains(hint, tc.phrase) || !slices.Equal(commands, tc.commands) {
				t.Fatalf("guidance %q advertises %q, want %q", hint, commands, tc.commands)
			}
		})
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("fake Pi marker must be absent, stat error=%v", err)
	}
}

func TestSteerAcknowledgementDoesNotReadQueue(t *testing.T) {
	svc, st, daemon := boundRoutingHarness(t, stateRunning, nil)
	// Even if the mutation response observes a concurrent requeue, steering
	// only acknowledges that the message was forwarded.
	daemon.setMutationResult(map[string]any{
		"id": "t1", "issue_key": testIssue, "repo": testRepo, "state": stateQueued,
	})
	reads := onlyScopedTaskReads(t, svc, daemon)
	deliver(t, svc, testOther, "/steer 缩短标题")
	if *reads != 1 || daemon.countMutations("/t1/steer") != 1 {
		t.Fatalf("reads=%d, writes=%+v", *reads, daemon.recorded())
	}
	if got := outboxText(t, st, testActKey); got != "已收到，修改意见已转达给 Lead。" {
		t.Fatalf("unexpected acknowledgement %q", got)
	}
}

// TestAcceptedReplyAckSuppressedWhenCardOwnsStatus is the issue #417 ack
// suppression: with an execution card present in a compact route, an
// accepted needs_input answer that requeues the task records its durable
// outcome WITHOUT the duplicate success text and without the scheduling-only
// queue reads, while replaying the same message stays a no-op. A binding
// without a card keeps the plain acknowledgement.
func TestAcceptedReplyAckSuppressedWhenCardOwnsStatus(t *testing.T) {
	t.Run("card owns the status", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, "needs_input", testAttention("needs_input", 7, 3))
		daemon.setMutationResult(map[string]any{
			"id": "t1", "issue_key": testIssue, "repo": testRepo,
			"issue_number": 7, "state": "queued", "revision": 4,
		})
		daemon.setNodeInfo(&daemonclient.NodeInfo{NodeID: testNode, Healthy: true}, 0)
		anchor := executionCardKey(testIssue)
		card := store.IntakeCard{Anchor: anchor, Phase: stateNeedsInput, Finished: true, WaitingForInput: true, CardOnly: true}
		payload, err := json.Marshal(store.OutboundPayload{ExecutionTaskID: "t1", IntakeCard: &card})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.EnqueueOutbox(t.Context(), store.Outbox{
			Key: anchor, IssueKey: testIssue, Bot: testBot, ChatID: testChat,
			RootMessageID: "omroot_7", ThreadID: "ot_thread_7", Payload: payload,
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.CompleteOutbox(t.Context(), anchor, "om_card"); err != nil {
			t.Fatal(err)
		}

		deliver(t, svc, testOther, "蓝色")

		if _, err := st.OutboxItem(t.Context(), testActKey); !isNotFound(err) {
			t.Fatalf("duplicate success text must be suppressed when the card owns the ack: %v", err)
		}
		recorded, err := st.ActionOutcomeRecorded(t.Context(), store.ActionKey(testBot, testMsgID))
		if err != nil || !recorded {
			t.Fatalf("durable outcome missing: %v %v", recorded, err)
		}
		calls := daemon.recorded()
		if len(calls) != 1 || !strings.Contains(calls[0].Path, "/reply") {
			t.Fatalf("queue reads or extra daemon writes on the suppressed path: %+v", calls)
		}

		// The redelivered message replays the recorded plan: no second write.
		deliver(t, svc, testOther, "蓝色")
		calls = daemon.recorded()
		if len(calls) != 1 {
			t.Fatalf("replay re-dispatched the accepted action: %+v", calls)
		}
	})

	t.Run("cardless binding keeps the plain ack", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, "needs_input", testAttention("needs_input", 7, 3))
		daemon.setMutationResult(map[string]any{
			"id": "t1", "issue_key": testIssue, "repo": testRepo,
			"issue_number": 7, "state": "queued", "revision": 4,
		})
		// A failed snapshot probe degrades silently, exactly as the plain
		// cardless acknowledgement path always has.
		daemon.setSnapshotFailure(http.StatusServiceUnavailable)
		deliver(t, svc, testOther, "蓝色")
		if got := outboxText(t, st, testActKey); got != "已收到你的答复，任务已重新排队，继续处理。" {
			t.Fatalf("cardless ack changed: %q", got)
		}
	})
}

// TestCardOnlySuppressesRepliesNotOtherActions is the issue #417 narrowing:
// the daemon emits human_reply only for action "reply", so approve_merge,
// resume and resolve_unmerged keep their queued text as the only
// acknowledgement even when a card exists, waiting_deps replies keep the
// text fallback (the SSE reply gate covers queued/running only), and quiet
// routes keep everything. A successful needs_input reply with a card stays
// suppressed with its durable outcome.
func TestCardOnlySuppressesRepliesNotOtherActions(t *testing.T) {
	seedCard := func(t *testing.T, st *store.Store) {
		t.Helper()
		anchor := executionCardKey(testIssue)
		card := store.IntakeCard{Anchor: anchor, Phase: stateNeedsInput, Finished: true, WaitingForInput: true, CardOnly: true}
		payload, err := json.Marshal(store.OutboundPayload{ExecutionTaskID: "t1", IntakeCard: &card})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.EnqueueOutbox(t.Context(), store.Outbox{
			Key: anchor, IssueKey: testIssue, Bot: testBot, ChatID: testChat,
			RootMessageID: "omroot_7", ThreadID: "ot_thread_7", Payload: payload,
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.CompleteOutbox(t.Context(), anchor, "om_card"); err != nil {
			t.Fatal(err)
		}
	}
	queuedResult := func(t *testing.T, daemon *mockDaemon, state string) {
		t.Helper()
		daemon.setMutationResult(map[string]any{
			"id": "t1", "issue_key": testIssue, "repo": testRepo,
			"issue_number": 7, "state": state, "revision": 4,
		})
		daemon.setSnapshotFailure(http.StatusServiceUnavailable)
	}

	t.Run("approve_merge keeps its ack", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, "ready_to_merge", testAttention("ready_to_merge", 7, 3))
		seedCard(t, st)
		queuedResult(t, daemon, stateQueued)
		deliver(t, svc, testApprover, "/approve")
		if got := outboxText(t, st, testActKey); !strings.Contains(got, "已接受合并确认") {
			t.Fatalf("approve ack lost: %q", got)
		}
	})

	t.Run("resume keeps its ack", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, "reconcile", testAttention("reconcile_required", 11, 8))
		seedCard(t, st)
		queuedResult(t, daemon, stateQueued)
		daemon.setSnapshotFailure(http.StatusServiceUnavailable)
		deliver(t, svc, testApprover, "/resume")
		if got := outboxText(t, st, testActKey); !strings.Contains(got, "已接受恢复指令") {
			t.Fatalf("resume ack lost: %q", got)
		}
	})

	t.Run("resolve_unmerged keeps its ack", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, "reconcile", testAttention("reconcile_required", 11, 8))
		seedCard(t, st)
		// /resolve-unmerged is only valid against a journaled merge effect.
		pending := testTask("reconcile")
		pending.PendingEffect = "merge:jrn-1"
		daemon.setTask(pending, testAttention("reconcile_required", 11, 8))
		queuedResult(t, daemon, stateQueued)
		deliver(t, svc, testApprover, "/resolve-unmerged")
		if got := outboxText(t, st, testActKey); !strings.Contains(got, "已接受重试合并指令") {
			t.Fatalf("resolve ack lost: %q", got)
		}
	})

	t.Run("waiting_deps reply keeps its ack", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, "needs_input", testAttention("needs_input", 7, 3))
		seedCard(t, st)
		queuedResult(t, daemon, stateWaitingDeps)
		deliver(t, svc, testOther, "蓝色")
		if got := outboxText(t, st, testActKey); !strings.Contains(got, "已收到你的答复") {
			t.Fatalf("waiting_deps ack lost: %q", got)
		}
	})

	t.Run("quiet route keeps the reply ack", func(t *testing.T) {
		svc, st := newTestService(t, testRoute("quiet"))
		daemon := newMockDaemon()
		t.Cleanup(daemon.close)
		svc.Owners[testRepo] = daemon.roundTripperClient()
		seedTaskBinding(t, st)
		seedCard(t, st)
		task := testTask("needs_input")
		daemon.setTask(task, testAttention("needs_input", 7, 3))
		queuedResult(t, daemon, stateQueued)
		deliver(t, svc, testOther, "蓝色")
		if got := outboxText(t, st, testActKey); !strings.Contains(got, "已收到你的答复") {
			t.Fatalf("quiet ack lost: %q", got)
		}
	})

	t.Run("successful queued reply with card stays suppressed", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, "needs_input", testAttention("needs_input", 7, 3))
		seedCard(t, st)
		queuedResult(t, daemon, stateQueued)
		daemon.setNodeInfo(&daemonclient.NodeInfo{NodeID: testNode, Healthy: true}, 0)
		deliver(t, svc, testOther, "蓝色")
		if _, err := st.OutboxItem(t.Context(), testActKey); !isNotFound(err) {
			t.Fatalf("reply ack must stay suppressed: %v", err)
		}
		recorded, err := st.ActionOutcomeRecorded(t.Context(), store.ActionKey(testBot, testMsgID))
		if err != nil || !recorded {
			t.Fatalf("durable outcome missing: %v %v", recorded, err)
		}
	})
}
