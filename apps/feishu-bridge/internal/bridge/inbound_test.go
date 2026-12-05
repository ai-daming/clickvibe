package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
)

func testTask(state string) daemonclient.Task {
	return daemonclient.Task{
		ID: "t1", IssueKey: testIssue, Repo: testRepo, Title: "优化首页加载",
		State: state, IssueNumber: 7, Revision: 2, ReviewRounds: 1,
		PRURL: "https://github.com/1b-coach/mr-1b/pull/12",
	}
}

// testAttention mirrors a daemon open attention with a nonzero CreatedAt:
// standalone approvals must not be older than this timestamp.
func testAttention(kind string, id, revision int64) *daemonclient.Attention {
	return &daemonclient.Attention{
		ID: id, TaskID: "t1", Kind: kind, Revision: revision,
		PromptText: "想要蓝色还是绿色的按钮？", Status: "open",
		CreatedAt: time.Date(2025, 6, 1, 11, 0, 0, 0, time.UTC),
	}
}

// closedAttention mirrors testAttention but resolved: validAttention must
// reject it so a stale prompt is consumed instead of an approval executed.
func closedAttention(kind string, id, revision int64) *daemonclient.Attention {
	a := testAttention(kind, id, revision)
	a.Status = "resolved"
	return a
}

// testMsgAt is the default inbound message creation time: after the test
// attention's CreatedAt, so fresh approvals pass the trusted-source check.
var testMsgAt = time.Date(2025, 6, 1, 12, 30, 0, 0, time.UTC)

// staleMsgAt predates the attention's CreatedAt: consumed with a prompt,
// never approved.
var staleMsgAt = time.Date(2025, 6, 1, 10, 0, 0, 0, time.UTC)

// inboundCase describes one message routed inside a bound thread.
type inboundCase struct {
	name           string
	taskState      string
	pendingEffect  string
	attention      *daemonclient.Attention
	sender         string
	text           string
	unsupported    bool
	emptyTaskID    bool
	failStatus     int       // injected mutation failure
	mentionsOthers bool      // @bot plus other people
	hasAttachments bool      // file/image resources
	dropTimestamp  bool      // leave CreatedAt zero on the message
	msgAt          time.Time // overridden message creation time

	wantMutations int      // daemon writes expected afterwards
	wantPath      string   // mutation path substring
	wantBodySub   []string // substrings expected in the JSON body
	wantHintKey   string   // outbox hint/react/notify key prefix
	wantHintText  string   // exact text for guidance hints
	wantErr       bool     // transient error must propagate
}

type taskHandlerTransport struct{ handler http.HandlerFunc }

func (tr taskHandlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response := httptest.NewRecorder()
	tr.handler.ServeHTTP(response, req)
	return response.Result(), nil
}

func newDaemonTaskMock() (*mockDaemon, *daemonclient.Client) {
	daemon := &mockDaemon{
		tasks:      make(map[string]daemonclient.Task),
		attention:  make(map[string]*daemonclient.Attention),
		failStatus: make(map[string]int),
	}
	client := daemonclient.New(testNode, "http://daemon.test", "test-token",
		&http.Client{Transport: taskHandlerTransport{daemon.handleTask}})
	return daemon, client
}

func runInboundCase(t *testing.T, tc inboundCase) {
	t.Helper()
	svc, st := newTestService(t, testRoute("compact"))
	daemon, client := newDaemonTaskMock()
	// Owners contract: lower-case repo -> client (not node id).
	svc.Owners[testRepo] = client

	binding := seedBinding(t, st, testIssue, testRequester, "running")
	if !tc.emptyTaskID {
		if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
			t.Fatalf("link task: %v", err)
		}
	}
	task := testTask(tc.taskState)
	task.PendingEffect = tc.pendingEffect
	daemon.setTask(task, tc.attention)
	if tc.failStatus != 0 {
		daemon.setFailure("/t1/", tc.failStatus)
	}
	_ = binding

	msgAt := tc.msgAt
	if msgAt.IsZero() && !tc.dropTimestamp {
		msgAt = testMsgAt
	}
	msg := Message{
		Bot: testBot, ChatID: testChat,
		RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: tc.sender, Text: tc.text,
		Unsupported: tc.unsupported,
		// Root-integration exact DTO fields.
		MentionsOthers: tc.mentionsOthers,
		HasAttachments: tc.hasAttachments,
		CreatedAt:      msgAt,
	}
	handled, err := svc.HandleMessage(context.Background(), msg)
	if tc.wantErr {
		if err == nil {
			t.Fatalf("expected transient error to propagate")
		}
		return
	}
	if err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}
	if !handled {
		t.Fatalf("bound message reported unhandled")
	}
	if got := daemon.countMutations("/t1/"); got != tc.wantMutations {
		t.Fatalf("mutations = %d, want %d (recorded: %+v)", got, tc.wantMutations, daemon.recorded())
	}
	if tc.wantPath != "" {
		calls := daemon.recorded()
		if len(calls) == 0 || !strings.Contains(calls[0].Path, tc.wantPath) {
			t.Fatalf("mutation path %q not found in %+v", tc.wantPath, calls)
		}
		if len(calls) > 0 && calls[0].Key == "" {
			t.Fatalf("mutation missing idempotency key: %+v", calls[0])
		}
		for _, sub := range tc.wantBodySub {
			if !strings.Contains(calls[0].Body, sub) {
				t.Fatalf("mutation body %q missing %q", calls[0].Body, sub)
			}
		}
	}
	if tc.wantHintKey != "" {
		item, ok := notificationItem(t, st, tc.wantHintKey)
		if !ok {
			t.Fatalf("expected outbox key prefix %q, got %v", tc.wantHintKey, pendingKeys(t, st))
		}
		if tc.wantHintText != "" {
			if got := decodePayload(t, item).Text; got != tc.wantHintText {
				t.Fatalf("hint text = %q, want %q", got, tc.wantHintText)
			}
		}
	}
}

func TestHandleMessageUnbound(t *testing.T) {
	svc, _ := newTestService(t, testRoute("compact"))
	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_x", MessageID: "m",
		SenderOpenID: testOther, Text: "你好",
	})
	if handled || err != nil {
		t.Fatalf("unbound message: handled=%v err=%v, want false,nil", handled, err)
	}
}

func TestHandleMessageScopedReplyRouting(t *testing.T) {
	cases := []inboundCase{
		{
			name: "running text steers", taskState: "running", sender: testOther,
			text: "把按钮改成蓝色", wantMutations: 1, wantPath: "/steer",
			wantBodySub: []string{`"text":"把按钮改成蓝色"`},
			wantHintKey: "react:", // design §7: emoji confirmation
		},
		{
			name: "steering still steers when mentioning others", taskState: "running",
			sender: testOther, mentionsOthers: true, text: "@张三 把按钮改成蓝色",
			wantMutations: 1, wantPath: "/steer",
		},
		{
			name: "running cancel is not steering", taskState: "running", sender: testApprover,
			text: "/cancel", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "needs_input answer replies with attention CAS", taskState: "needs_input",
			attention: testAttention("needs_input", 7, 3), sender: testOther,
			text: "蓝色", wantMutations: 1, wantPath: "/reply",
			wantBodySub: []string{`"text":"蓝色"`, `"attention_id":7`, `"revision":3`},
		},
		{
			name: "needs_input answer with stale attention timestamp still replies", taskState: "needs_input",
			attention: testAttention("needs_input", 7, 3), sender: testOther,
			msgAt: staleMsgAt, text: "蓝色", wantMutations: 1, wantPath: "/reply",
		},
		{
			name: "needs_input cancel is not honored", taskState: "needs_input",
			attention: testAttention("needs_input", 7, 3), sender: testRequester,
			text: "/cancel", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name:      "needs_input without attention gives stale prompt, no fallback steer",
			taskState: "needs_input", attention: nil, sender: testOther,
			text: "蓝色", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "ready_to_merge approval by approver", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "批准", wantMutations: 1, wantPath: "/actions/approve_merge",
			wantBodySub: []string{`"attention_id":9`, `"revision":5`},
		},
		{
			name: "ready_to_merge approval normalization", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "  合并！ ", wantMutations: 1, wantPath: "/actions/approve_merge",
		},
		{
			name: "approval with older timestamp prompts, never approves", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			msgAt: staleMsgAt, text: "批准", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "approval with missing timestamp prompts, never approves", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "批准", wantMutations: 0, wantHintKey: "hint:", dropTimestamp: true,
		},
		{
			name: "approval mentioning others is rework", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			mentionsOthers: true, text: "批准", wantMutations: 1, wantPath: "/reply",
			wantHintKey: "hint:", // 已安排返工 acknowledgment
		},
		{
			name: "approval with attachments is rework", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			hasAttachments: true, text: "批准", wantMutations: 1, wantPath: "/reply",
			wantHintKey: "hint:",
		},
		{
			name: "ready_to_merge approval denied for non-approver", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testOther,
			text: "lgtm", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "ready_to_merge mixed request is rework feedback", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "合并之前把按钮改蓝", wantMutations: 1, wantPath: "/reply",
			wantBodySub: []string{`"text":"合并之前把按钮改蓝"`},
			wantHintKey: "hint:", // 已安排返工 acknowledgment
		},
		{
			name:      "ready_to_merge without attention gives stale prompt, no fallback steer",
			taskState: "ready_to_merge", attention: nil, sender: testApprover,
			text: "把按钮改蓝", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			// Entry point must never dereference a nil Attention for a valid
			// short approver message: consume with a stale prompt instead.
			name:      "approval word without attention prompts, never approves",
			taskState: "ready_to_merge", attention: nil, sender: testApprover,
			text: "批准", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			// A resolved (closed) attention is not approvable either.
			name: "approval word with closed attention prompts, never approves", taskState: "ready_to_merge",
			attention: closedAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "批准", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile issue closure resume by approver", taskState: "reconcile", pendingEffect: "close_issue:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume", wantMutations: 1, wantPath: "/actions/resume", wantHintKey: "hint:" + testIssue + ":resume-accepted:",
			wantBodySub: []string{`"attention_id":11`, `"revision":8`},
		},
		{
			name: "reconcile confirm authorizes push recovery", taskState: "reconcile", pendingEffect: "push:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume --confirm", wantMutations: 1, wantPath: "/actions/resume",
			wantBodySub: []string{`"text":"/resume --confirm"`, `"attention_id":11`, `"revision":8`},
			wantHintKey: "hint:" + testIssue + ":resume-accepted:",
		},
		{
			name: "reconcile confirm with stale timestamp prompts, never authorizes", taskState: "reconcile", pendingEffect: "push:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			msgAt: staleMsgAt, text: "/resume --confirm", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile confirm with missing timestamp prompts, never authorizes", taskState: "reconcile", pendingEffect: "push:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume --confirm", dropTimestamp: true, wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile uppercase confirm is not a command", taskState: "reconcile", pendingEffect: "push:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/RESUME --CONFIRM", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile punctuated confirm is not a command", taskState: "reconcile", pendingEffect: "push:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume --confirm.", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile resolve-unmerged on merge authorizes recovery", taskState: "reconcile", pendingEffect: "merge:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resolve-unmerged", wantMutations: 1, wantPath: "/actions/resolve_unmerged", wantHintKey: "hint:" + testIssue + ":resume-accepted:",
		},
		{
			name: "reconcile verify_merge resume by approver", taskState: "reconcile", pendingEffect: "verify_merge:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume", wantMutations: 1, wantPath: "/actions/resume", wantHintKey: "hint:" + testIssue + ":resume-accepted:",
			wantBodySub: []string{"\"attention_id\":11", "\"revision\":8"},
		},
		{
			name: "reconcile malformed journal denies resume", taskState: "reconcile", pendingEffect: "push: ",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume", wantHintKey: "hint:",
		},
		{
			name: "reconcile cancel by approver", taskState: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/cancel", wantMutations: 1, wantPath: "/actions/cancel",
		},
		{
			name:      "reconcile slash command mentioning others is not authoritative",
			taskState: "reconcile", attention: testAttention("reconcile_required", 11, 8),
			sender: testApprover, mentionsOthers: true, text: "/resume",
			wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile commands denied for non-approver", taskState: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testOther,
			text: "/resume", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile free text gets guidance", taskState: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "现在怎么样了", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "queued cancel by requester sends bare command", taskState: "queued",
			sender: testRequester, text: "/cancel",
			wantMutations: 1, wantPath: "/actions/cancel",
			wantBodySub: []string{"{}"}, // no attention id / revision for queued
		},
		{
			name: "queued cancel mentioning others is not authoritative", taskState: "queued",
			sender: testRequester, mentionsOthers: true, text: "/cancel",
			wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "queued cancel denied for others", taskState: "queued",
			sender: testOther, text: "/cancel", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "queued plain text gets guidance", taskState: "waiting_deps",
			sender: testOther, text: "什么时候开始", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "terminal state never mutates", taskState: "merged",
			sender: testApprover, text: "批准", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "unsupported message gets prompt only", taskState: "running",
			sender: testOther, unsupported: true, wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "promoted binding without task acknowledges", taskState: "running",
			sender: testOther, emptyTaskID: true, text: "进展如何",
			wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "conflict acknowledges without rebase", taskState: "running",
			sender: testOther, text: "改一下文案", failStatus: 409,
			wantMutations: 1, wantHintKey: "hint:",
		},
		{
			name: "transient mutation failure propagates", taskState: "running",
			sender: testOther, text: "改一下文案", failStatus: 503, wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runInboundCase(t, tc) })
	}
}

func TestReconcileRetryMergeActions(t *testing.T) {
	// All three accepted spellings dispatch the canonical resolve_unmerged
	// action, and the actual carried command text is asserted verbatim: the
	// case-insensitive canonical /retry-merge is normalized to the advertised
	// alias the daemon validates; /resolve_unmerged passes through as typed.
	for _, command := range []struct{ text, wantBody string }{
		{" /Retry-Merge ", `"text":"/resolve-unmerged"`},
		{"/resolve-unmerged", `"text":"/resolve-unmerged"`},
		{"/resolve_unmerged", `"text":"/resolve_unmerged"`},
	} {
		t.Run(command.text, func(t *testing.T) {
			runInboundCase(t, inboundCase{
				taskState: stateReconcile, pendingEffect: "merge:abc123",
				attention: testAttention(kindReconcile, 11, 8),
				sender:    testApprover, text: command.text,
				wantMutations: 1, wantPath: "/actions/resolve_unmerged",
				wantBodySub: []string{`"attention_id":11`, `"revision":8`, command.wantBody},
				wantHintKey: "hint:" + testIssue + ":resume-accepted:",
			})
		})
	}
	for _, tc := range []inboundCase{
		{name: "non-approver", sender: testRequester, wantHintKey: "not-approver"},
		{name: "mentions others", sender: testApprover, mentionsOthers: true, wantHintKey: "reconcile-hint"},
		{name: "has attachments", sender: testApprover, hasAttachments: true, wantHintKey: "reconcile-hint"},
		{name: "daemon rejects stale revision", sender: testApprover, failStatus: http.StatusConflict,
			wantMutations: 1, wantPath: "/actions/resolve_unmerged", wantHintKey: "stale"},
		{name: "closed attention", sender: testApprover, wantHintKey: "stale-attention"},
		{name: "stale timestamp prompts, never authorizes", sender: testApprover,
			msgAt: staleMsgAt, wantMutations: 0, wantHintKey: "stale-confirm"},
		{name: "missing timestamp prompts, never authorizes", sender: testApprover,
			dropTimestamp: true, wantMutations: 0, wantHintKey: "stale-confirm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "closed attention" {
				tc.attention = closedAttention(kindReconcile, 11, 8)
			} else {
				tc.attention = testAttention(kindReconcile, 11, 8)
			}
			tc.taskState, tc.pendingEffect, tc.text = stateReconcile, "merge:abc123", "/retry-merge"
			tc.wantHintKey = "hint:" + testIssue + ":" + tc.wantHintKey + ":"
			runInboundCase(t, tc)
		})
	}
}

func TestReconcileRetryMergeExactTextOnly(t *testing.T) {
	// Only the exact /retry-merge spelling (case-insensitive, outer
	// whitespace tolerated) authorizes merge recovery: questions, quotation
	// marks, inline code and sentences are never the command. trimEdges must
	// not normalize them into one; each gets zero POSTs plus the useful
	// merge-phase guidance.
	for _, reply := range []string{"/retry-merge?", "「/retry-merge」", "`/retry-merge`", "先 /retry-merge 一下"} {
		t.Run(reply, func(t *testing.T) {
			runInboundCase(t, inboundCase{
				taskState: stateReconcile, pendingEffect: "merge:abc123",
				attention: testAttention(kindReconcile, 11, 8),
				sender:    testApprover, text: reply,
				wantMutations: 0,
				wantHintKey:   "hint:" + testIssue + ":reconcile-hint:",
				wantHintText:  "任务正在人工核对中。" + mergeReconcileGuidance,
			})
		})
	}
}

func TestReconcileDeliveryResumeRequiresCurrentAttention(t *testing.T) {
	// F2: plain /resume on the journaled delivery writes reuses the explicit
	// recovery freshness gate — a nonzero trusted message CreatedAt at or
	// after the open attention's CreatedAt (equality is fresh); strictly
	// earlier or either-side-missing timestamps prompt with zero POSTs.
	// Stale prompts must carry the exact production stale-confirm text.
	const staleConfirmHint = "这条恢复授权可能不是针对当前核对请求的（时间戳较旧或缺失）。为防止误授权，本次未执行；请重新发送命令。"
	attentionAt := testAttention(kindReconcile, 11, 8).CreatedAt
	for _, effect := range []string{"push:abc123", "create_pr:abc123", "update_pr_body:abc123"} {
		t.Run(effect, func(t *testing.T) {
			for _, tc := range []struct {
				name          string
				msgAt         time.Time
				dropTimestamp bool
				zeroAttention bool
				mutations     int
				hintTag       string
			}{
				{name: "fresh dispatches", mutations: 1, hintTag: "resume-accepted"},
				{name: "equality is fresh", msgAt: attentionAt, mutations: 1, hintTag: "resume-accepted"},
				{name: "stale message prompts", msgAt: staleMsgAt, hintTag: "stale-confirm"},
				{name: "missing message timestamp prompts", dropTimestamp: true, hintTag: "stale-confirm"},
				{name: "missing attention timestamp prompts", zeroAttention: true, hintTag: "stale-confirm"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					attention := testAttention(kindReconcile, 11, 8)
					if tc.zeroAttention {
						attention.CreatedAt = time.Time{}
					}
					ic := inboundCase{
						taskState: stateReconcile, pendingEffect: effect,
						attention: attention, sender: testApprover, text: "/resume",
						msgAt: tc.msgAt, dropTimestamp: tc.dropTimestamp,
						wantMutations: tc.mutations,
						wantHintKey:   "hint:" + testIssue + ":" + tc.hintTag + ":",
					}
					if tc.mutations == 1 {
						ic.wantPath = "/actions/resume"
						ic.wantBodySub = []string{`"text":"/resume"`, `"attention_id":11`, `"revision":8`}
					}
					if tc.hintTag == "stale-confirm" {
						ic.wantHintText = staleConfirmHint
					}
					runInboundCase(t, ic)
				})
			}
		})
	}
	// Retained behavior: non-delivery resumes and /cancel stay ungated for
	// stale messages (close_issue recovery completes a write, it is not
	// read-only, but its plain /resume is still not freshness-gated).
	for _, tc := range []inboundCase{
		{name: "read-only merge resume stays ungated", pendingEffect: "merge:abc123"},
		{name: "verify_merge resume stays ungated", pendingEffect: "verify_merge:abc123"},
		{name: "close_issue resume stays ungated", pendingEffect: "close_issue:abc123"},
		{name: "resume without effect stays ungated", pendingEffect: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.taskState, tc.attention, tc.sender, tc.text = stateReconcile, testAttention(kindReconcile, 11, 8), testApprover, "/resume"
			tc.msgAt = staleMsgAt
			tc.wantMutations, tc.wantPath, tc.wantHintKey = 1, "/actions/resume", "hint:"+testIssue+":resume-accepted:"
			runInboundCase(t, tc)
		})
	}
	t.Run("cancel on delivery stays ungated", func(t *testing.T) {
		runInboundCase(t, inboundCase{
			taskState: stateReconcile, pendingEffect: "push:abc123",
			attention: testAttention(kindReconcile, 11, 8),
			sender:    testApprover, text: "/cancel", msgAt: staleMsgAt,
			wantMutations: 1, wantPath: "/actions/cancel",
		})
	})
}

func TestReconcileReplyHintsMatchPendingEffect(t *testing.T) {
	for _, tc := range []struct {
		name, pendingEffect string
		wantResume          bool
		wantRetry           bool
		wantGuidance        string
	}{
		{"no pending effect", "", true, false, defaultReconcileGuidance},
		{"unknown effect", "future:abc123", false, false, invalidReconcileGuidance},
		{"missing identity", "create_pr:", false, false, invalidReconcileGuidance},
		{"push", "push:abc123", true, false, defaultReconcileGuidance},
		{"create PR", "create_pr:abc123", true, false, defaultReconcileGuidance},
		{"update PR body", "update_pr_body:abc123", true, false, defaultReconcileGuidance},
		// Merge recovery advertises only the canonical /retry-merge; the
		// historical aliases stay accepted without being shown.
		{"merge", "merge:abc123", true, true, mergeReconcileGuidance},
		// Known-merged inspection phases: resume and cancel only, never the
		// merge-replaying recovery commands or the delivery confirmation.
		{"verify merge", "verify_merge:abc123", true, false, verifyMergeReconcileGuidance},
		{"close issue", "close_issue:abc123", true, false, closeIssueReconcileGuidance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testRoute("compact")
			svc, st := newTestService(t, route)
			binding := seedBinding(t, st, testIssue, testRequester, stateReconcile)
			task := testTask(stateReconcile)
			task.PendingEffect = tc.pendingEffect
			detail := daemonclient.TaskDetail{Task: task, Attention: testAttention(kindReconcile, 11, 8)}
			// A command that the journaled operation does not admit is not an
			// action at all: non-approver senders then get the plain guidance.
			notApproverTag, notApproverPrefix := "not-approver", "核对操作仅限项目管理员。"
			if !tc.wantResume {
				notApproverTag, notApproverPrefix = "reconcile-hint", "任务正在人工核对中。"
			}
			for _, reply := range []struct{ tag, sender, text, prefix string }{
				{"reconcile-hint", testApprover, "现在怎么样了", "任务正在人工核对中。"},
				{notApproverTag, testOther, "/resume", notApproverPrefix},
			} {
				msg := Message{MessageID: reply.tag, SenderOpenID: reply.sender, Text: reply.text}
				if err := svc.handleReconcileReply(t.Context(), binding, route, msg, nil, detail); err != nil {
					t.Fatal(err)
				}
				item, ok := notificationItem(t, st, "hint:"+testIssue+":"+reply.tag+":")
				if !ok {
					t.Fatalf("missing %s hint: %v", reply.tag, pendingKeys(t, st))
				}
				got := decodePayload(t, item).Text
				if want := reply.prefix + tc.wantGuidance; got != want {
					t.Fatalf("%s hint text = %q, want %q", reply.tag, got, want)
				}
				assertReconcileCommands(t, got, tc.wantResume, tc.wantRetry)
			}
			if tc.wantRetry {
				return
			}
			for i, alias := range []string{"/retry-merge", "/resolve-unmerged", "/resolve_unmerged"} {
				msg := Message{MessageID: fmt.Sprintf("alias-%d", i), SenderOpenID: testApprover, Text: alias}
				if err := svc.handleReconcileReply(t.Context(), binding, route, msg, nil, detail); err != nil {
					t.Fatal(err)
				}
				item, ok := notificationItem(t, st, outboxKey("hint", testIssue, "reconcile-hint", msg.MessageID))
				if !ok {
					t.Fatalf("missing reconcile-hint for %s: %v", alias, pendingKeys(t, st))
				}
				got := decodePayload(t, item).Text
				if want := "任务正在人工核对中。" + tc.wantGuidance; got != want {
					t.Fatalf("%s hint text = %q, want %q", alias, got, want)
				}
				assertReconcileCommands(t, got, tc.wantResume, false)
			}
		})
	}
}

// TestCloseIssueRecoveryOffersResumeAndCancel pins the F3 notification
// phase: a known-merged closure failure renders the merging-stage note, the
// phase reason, the daemon's bounded reason and only /resume and the valid
// /cancel — never /resolve-unmerged or the delivery confirmation.
func TestCloseIssueRecoveryOffersResumeAndCancel(t *testing.T) {
	const reason = "Issue closure failed: connection reset"
	svc, st := newTestService(t, testRoute("compact"))
	task := testTask(stateReconcile)
	task.PendingEffect, task.ReconcileReason = "close_issue:abc123", reason
	attention := testAttention(kindReconcile, 11, 8)
	binding := seedBinding(t, st, testIssue, testRequester, stateRunning)
	item := svc.attentionOutbox(binding, daemonclient.TaskDetail{Task: task, Attention: attention}, *attention)
	body := decodePayload(t, item).Text
	if !strings.Contains(body, "（合并交付阶段）") || !strings.Contains(body, "PR 已合并，正在核对源 Issue 是否关闭") ||
		!strings.Contains(body, reason) || !strings.Contains(body, "/resume") ||
		!strings.Contains(body, "/cancel") || strings.Contains(body, "/resolve-unmerged") ||
		strings.Contains(body, "/resume --confirm") {
		t.Fatalf("unexpected issue closure notification: %q", body)
	}
}

// TestVerifyMergeRecoveryOffersResumeAndCancel pins the F5 notification
// phase: a known-merged proof failure renders the merging-stage note, the
// proof-specific phase reason, the daemon's bounded reason and only /resume
// and the valid /cancel — never /resolve-unmerged or the delivery
// confirmation, which are reserved for genuinely unresolved operations.
func TestVerifyMergeRecoveryOffersResumeAndCancel(t *testing.T) {
	const reason = "merge proof: read the reported merged commit: fixture GitHub HTTP 503 fetching the exact merge commit"
	svc, st := newTestService(t, testRoute("compact"))
	task := testTask(stateReconcile)
	task.PendingEffect, task.ReconcileReason = "verify_merge:abc123", reason
	attention := testAttention(kindReconcile, 12, 9)
	binding := seedBinding(t, st, testIssue, testRequester, stateRunning)
	item := svc.attentionOutbox(binding, daemonclient.TaskDetail{Task: task, Attention: attention}, *attention)
	body := decodePayload(t, item).Text
	if !strings.Contains(body, "（合并交付阶段）") || !strings.Contains(body, mergeVerificationHint) ||
		!strings.Contains(body, reason) || !strings.Contains(body, "/resume") ||
		!strings.Contains(body, "/cancel") || strings.Contains(body, "/resolve-unmerged") ||
		strings.Contains(body, "/resume --confirm") {
		t.Fatalf("unexpected verify_merge notification: %q", body)
	}
}

// TestHandleMessageMissingTaskConsumedWithHint: a permanently missing task
// (404 on the detail read) is consumed with a clear hint, never retried.
func TestHandleMessageMissingTaskConsumedWithHint(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.client()

	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	// Deliberately do NOT register the task: GET /tasks/t1 returns 404.

	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: testOther, Text: "改一下",
		CreatedAt: testMsgAt,
	})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if daemon.countMutations("/t1/") != 0 {
		t.Fatalf("missing task must not be mutated: %+v", daemon.recorded())
	}
	if countKeys(t, st, "hint:") == 0 {
		t.Fatalf("expected a missing-task hint")
	}
}

// TestHandleMessageCrashReplayPreservesPlan is the critical safety property:
// after a crash between SaveAction and the Daemon call, a redelivered
// message must resend the EXACT saved endpoint and body with the same key —
// even though the task has since moved to a different state (a needs_input
// answer must not turn into a steer or an approval).
func TestHandleMessageCrashReplayPreservesPlan(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.client()

	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(testTask("needs_input"), testAttention("needs_input", 7, 3))
	daemon.setFailure("/t1/", http.StatusServiceUnavailable)

	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: testOther, Text: "蓝色", CreatedAt: testMsgAt,
	}
	if _, err := svc.HandleMessage(context.Background(), msg); err == nil {
		t.Fatalf("first delivery should fail with injected 503")
	}
	calls := daemon.recorded()
	if len(calls) != 1 || !strings.Contains(calls[0].Path, "/reply") {
		t.Fatalf("first delivery: %+v", calls)
	}
	first := calls[0]

	// The daemon moved on to ready_to_merge while the bridge was "down": the
	// replay must still hit /reply, never derive an approval from the new
	// state.
	daemon.setTask(testTask("ready_to_merge"), testAttention("ready_to_merge", 9, 5))
	daemon.setFailure("/t1/", 0)

	handled, err := svc.HandleMessage(context.Background(), msg)
	if err != nil || !handled {
		t.Fatalf("retry: handled=%v err=%v", handled, err)
	}
	calls = daemon.recorded()
	if len(calls) != 2 {
		t.Fatalf("retry should resend exactly once: %+v", calls)
	}
	replay := calls[1]
	if !strings.Contains(replay.Path, "/reply") {
		t.Fatalf("replay must reuse the saved endpoint, got %s", replay.Path)
	}
	if replay.Key != first.Key || replay.Body != first.Body {
		t.Fatalf("replay diverged: first=%+v replay=%+v", first, replay)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(replay.Body), &body); err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if body["text"] != "蓝色" || body["attention_id"] != float64(7) {
		t.Fatalf("replay body must keep the original command: %v", body)
	}
}

// TestHandleMessageDeliveryResumeReplayKeepsOriginalAttention proves the
// persisted delivery recovery plan replays its exact endpoint, body and key:
// after the daemon supersedes the open attention, a redelivered message must
// still carry the ORIGINAL attention id/revision and never rebind to the
// newer attention (replaySavedPlan runs ahead of the task re-read). The
// newer attention's CreatedAt is strictly after the message's, so any
// freshness-gated reclassification would drop the message with zero POSTs —
// every recorded mutation therefore proves the saved plan was replayed.
func TestHandleMessageDeliveryResumeReplayKeepsOriginalAttention(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.client()

	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatalf("link task: %v", err)
	}
	task := testTask(stateReconcile)
	task.PendingEffect = "push:abc123"
	daemon.setTask(task, testAttention(kindReconcile, 11, 8))
	daemon.setFailure("/t1/", http.StatusServiceUnavailable)

	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: testApprover, Text: "/resume", CreatedAt: testMsgAt,
	}
	if _, err := svc.HandleMessage(context.Background(), msg); err == nil {
		t.Fatalf("first delivery should fail with injected 503")
	}
	calls := daemon.recorded()
	if len(calls) != 1 {
		t.Fatalf("first delivery must record exactly one mutation: %+v", calls)
	}
	first := calls[0]
	if first.Key == "" || !strings.Contains(first.Path, "/actions/resume") ||
		!strings.Contains(first.Body, `"text":"/resume"`) ||
		!strings.Contains(first.Body, `"attention_id":11`) ||
		!strings.Contains(first.Body, `"revision":8`) {
		t.Fatalf("first delivery must bind the original attention under a nonempty key: %+v", first)
	}

	// The daemon supersedes the attention (newer id/revision, CreatedAt
	// strictly after the message) while the bridge was "down": freshness
	// reclassification would reject the message, so the only acceptable
	// outcome is the replayed persisted plan.
	newer := testAttention(kindReconcile, 12, 9)
	newer.CreatedAt = testMsgAt.Add(time.Minute)
	daemon.setTask(task, newer)
	daemon.clearFailure("/t1/")

	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("replay: %v", err)
	}
	calls = daemon.recorded()
	if len(calls) != 2 {
		t.Fatalf("replay should resend exactly once: %+v", calls)
	}
	// mutation is comparable: full identity covers the exact endpoint, the
	// nonempty original key and the exact body — a body equal to the persisted
	// plan cannot carry the newer attention (12/9), so no rebind can hide.
	if replay := calls[1]; replay != first {
		t.Fatalf("replay must resend the exact persisted plan: first=%+v replay=%+v", first, replay)
	}
}

// TestHandleMessageReplayAfterStatusMovesToRunning: a saved steer plan is
// replayed with the same key even though the task meanwhile moved from
// queued to running (the replay happens before the current Task read).
func TestHandleMessageReplayAfterStatusMovesToRunning(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.client()

	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	// First delivery: task still queued, steer is accepted but the response
	// is a transient failure... use a state change instead: deliver once in
	// running, then re-deliver after moving to a terminal state.
	daemon.setTask(testTask("running"), nil)

	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: testOther, Text: "把标题改短", CreatedAt: testMsgAt,
	}
	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	first := daemon.recorded()[0]

	// Status moved to terminal between deliveries: the saved plan is still
	// replayed verbatim (the Daemon owns accept/reject).
	daemon.setTask(testTask("merged"), nil)
	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("re-delivery: %v", err)
	}
	calls := daemon.recorded()
	if len(calls) != 2 || calls[1].Key != first.Key || calls[1].Body != first.Body {
		t.Fatalf("re-delivery must replay the saved steer plan verbatim: %+v vs %+v", first, calls)
	}
	if !strings.Contains(calls[1].Path, "/steer") {
		t.Fatalf("re-delivery must stay on the saved endpoint: %s", calls[1].Path)
	}
}

// TestHandleMessageDuplicateDelivery: after success a redelivered message
// replays the same idempotency key (Daemon answers Idempotent-Replay) and
// queues nothing new.
func TestHandleMessageDuplicateDelivery(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.client()

	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(testTask("running"), nil)

	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: testOther, Text: "把标题改短", CreatedAt: testMsgAt,
	}
	for i := 0; i < 2; i++ {
		if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
	calls := daemon.recorded()
	if len(calls) != 2 {
		t.Fatalf("duplicate delivery should resend with same key: %+v", calls)
	}
	if calls[0].Key != calls[1].Key || calls[0].Body != calls[1].Body {
		t.Fatalf("duplicate delivery diverged: %+v vs %+v", calls[0], calls[1])
	}
	// Exactly one reaction confirmation despite the duplicate.
	if got := countKeys(t, st, "react:"); got != 1 {
		t.Fatalf("reaction keys = %d, want 1 (%v)", got, pendingKeys(t, st))
	}
}

// TestHandleMessageValidatesTaskAgainstBinding ensures a detail response that
// does not match the binding/route never receives mutations. Repo and issue
// key comparisons are case-insensitive, so a same-key different-case task
// still matches.
func TestHandleMessageValidatesTaskAgainstBinding(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.client()

	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	wrong := testTask("running")
	wrong.IssueKey = "1b-coach/mr-1b#8" // daemon says another issue
	daemon.setTask(wrong, nil)

	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: testOther, Text: "改一下", CreatedAt: testMsgAt,
	})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if daemon.countMutations("/t1/") != 0 {
		t.Fatalf("mismatched task must not be mutated: %+v", daemon.recorded())
	}
	if countKeys(t, st, "hint:") == 0 {
		t.Fatalf("expected a mismatch hint")
	}
}

// TestHandleMessageRepoCaseInsensitive: the daemon reporting the repo in a
// different case still matches the route, and Owners is keyed by the
// lower-case repo.
func TestHandleMessageRepoCaseInsensitive(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners["1B-COACH/MR-1B"] = daemon.client() // wrong-case key must fail...
	// ...and the canonical lower-case key must route.
	svc.Owners[testRepo] = daemon.client()

	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	differentCase := testTask("running")
	differentCase.Repo = "1B-Coach/MR-1B"
	daemon.setTask(differentCase, nil)

	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: testOther, Text: "改一下", CreatedAt: testMsgAt,
	})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if daemon.countMutations("/t1/") != 1 {
		t.Fatalf("case-insensitive repo match must allow steering: %+v", daemon.recorded())
	}
}

// TestHandleMessageMissingOwner covers a binding pointing at an unconfigured
// repo: consume silently, never mutate.
func TestHandleMessageMissingOwner(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	// Deliberately do NOT register the owner client.
	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(testTask("running"), nil)
	_ = daemon

	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: "om_msg_1", SenderOpenID: testOther, Text: "改一下", CreatedAt: testMsgAt,
	})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
}

// TestApprovalWordMatching pins the anti-false-approval rules.
func TestApprovalWordMatching(t *testing.T) {
	approved := []string{"批准", "合并", "通过", "同意合并", "可以合并", "OK", "ok", "lgtm",
		"LGTM", "approve", "/approve", "/merge", "merge", "  合并！ ", "ok。", "！merge", "approve?"}
	rejected := []string{"", "合并之前把按钮改蓝", "好的 合并", "ok 马上", "先别合并", "merge it",
		"批准了吗", "/cancel", " LGTM 吧"}
	for _, s := range approved {
		if !isApprovalWord(s) {
			t.Errorf("isApprovalWord(%q) = false, want true", s)
		}
	}
	for _, s := range rejected {
		if isApprovalWord(s) {
			t.Errorf("isApprovalWord(%q) = true, want false", s)
		}
	}
}

func TestReconcileReplyDispatchMatchesJournal(t *testing.T) {
	for _, tc := range []struct {
		name, effect, text, action string
	}{
		{"resume without effect", "", "/resume", "resume"},
		{"explicit without effect", "", "/resolve-unmerged", ""},
		{"explicit merge effect", "merge:abc123", "/resolve-unmerged", "resolve_unmerged"},
		{"explicit push effect is merge-only", "push:abc123", "/resolve-unmerged", ""},
		{"confirm push effect", "push:abc123", "/resume --confirm", "resume"},
		{"confirm text with an argument is not exact", "push:abc123", "/resume --confirm push:abc", ""},
		{"resume malformed effect", "push: ", "/resume", ""},
		{"confirm malformed effect", "push: ", "/resume --confirm", ""},
		{"explicit unknown effect", "future:abc123", "/resolve-unmerged", ""},
		{"cancel malformed effect", "push: ", "/cancel", "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testRoute("compact")
			svc, st := newTestService(t, route)
			binding := seedBinding(t, st, testIssue, testRequester, stateReconcile)
			binding.TaskID, binding.DaemonNodeID = "t1", testNode
			task := testTask(stateReconcile)
			task.PendingEffect = tc.effect
			detail := daemonclient.TaskDetail{Task: task, Attention: testAttention(kindReconcile, 11, 8)}
			var writes int
			client := daemonclient.New(testNode, "http://daemon.test", "test-token", &http.Client{
				Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
					writes++
					if tc.action == "" || r.Method != http.MethodPost || r.URL.Path != "/api/v1/tasks/t1/actions/"+tc.action {
						t.Fatalf("unexpected mutation: %s %s", r.Method, r.URL.Path)
					}
					var cmd daemonclient.Command
					if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil ||
						cmd.AttentionID != 11 || cmd.Revision != 8 {
						t.Fatalf("missing original attention CAS: %+v (%v)", cmd, err)
					}
					writeJSON(w, http.StatusOK, detail)
				}),
			})
			msg := Message{MessageID: "journal-reply", SenderOpenID: testApprover, Text: tc.text, CreatedAt: testMsgAt}
			if err := svc.handleReconcileReply(t.Context(), binding, route, msg, client, detail); err != nil {
				t.Fatal(err)
			}
			if (writes == 1) != (tc.action != "") {
				t.Fatalf("action %q produced %d writes", tc.action, writes)
			}
		})
	}
}
