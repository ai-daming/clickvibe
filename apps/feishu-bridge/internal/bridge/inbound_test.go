package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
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

// testMsgID is the fixed inbound message id of the table harness; every
// durable plan/outcome key below derives from it.
const testMsgID = "om_msg_1"

// testActKey is the SINGLE durable action-outcome key for testMsgID: the
// applied-action ack, the stale-race notice, the refused notice and the
// uncertain-outcome notice all land under it, first write wins.
var testActKey = actionOutcomeKey(testBot, testMsgID)

// seedTaskBinding seeds the bound thread for testIssue and links task t1.
func seedTaskBinding(t *testing.T, st *store.Store) {
	t.Helper()
	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatalf("link task: %v", err)
	}
}

// inboundCase describes one message routed inside a bound thread.
type inboundCase struct {
	name            string
	taskState       string
	attention       *daemonclient.Attention
	sender          string
	text            string
	unsupported     bool
	emptyTaskID     bool
	failStatus      int       // injected mutation failure
	failBody        string    // raw non-2xx body override (injected upstream advice)
	readFail        bool      // transport-level failure on GET reads
	mentionsOthers  bool      // @bot plus other people
	hasAttachments  bool      // file/image resources
	dropTimestamp   bool      // leave CreatedAt zero on the message
	msgAt           time.Time // overridden message creation time
	pendingEffect   string    // task.PendingEffect (reconcile gates)
	partialDelivery bool      // task carries a partial_delivery record (issue #478)
	parentID        string    // Feishu parent_id the message quotes
	// oldNoticeKind + oldNoticeID seed one delivered attention notice
	// receipt (message id oldNoticeMessageID) into the outbox before the
	// message is handled, so the superseded-notice fence has durable
	// evidence to resolve (issue #440). oldNoticeAsRoot seeds the receipt
	// under the topic ROOT message id instead, reproducing a legacy
	// attention-root topic.
	oldNoticeKind   string
	oldNoticeID     int64
	oldNoticeAsRoot bool

	wantMutations int      // daemon writes expected afterwards
	wantPath      string   // mutation path substring
	wantBodySub   []string // substrings expected in the JSON body
	wantHintKey   string   // outbox hint/ack key prefix
	wantHintText  string   // exact text for guidance hints
	wantErr       bool     // transient READ error must propagate
}

// oldNoticeMessageID is the fixed Feishu message id of the seeded
// historical attention notice receipt; parentID quotes it to reproduce a
// reply physically attached to a superseded notice.
const oldNoticeMessageID = "om_old_notice"

// currentNoticeMessageID seeds the receipt of the CURRENT attention's own
// notice: quoting it is a valid in-flight answer, never fenced.
const currentNoticeMessageID = "om_current_notice"

// seedAttentionNoticeReceipt records one delivered attention notice exactly
// as the real flow leaves it: a notify outbox row completed with the Feishu
// receipt. CompleteOutbox is the only writer, so the fence lookup sees the
// same durable evidence production has.
func seedAttentionNoticeReceipt(t *testing.T, st *store.Store, messageID, kind string, id int64) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{
		Text: "旧待办提示正文", AttentionCard: &store.AttentionCard{Phase: kind, Core: "旧的问题"},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := store.Outbox{
		Key: outboxKey("notify", testIssue, kind, strconv.FormatInt(id, 10)),
		Bot: testBot, ChatID: testChat, ThreadID: "ot_thread_7", IssueKey: testIssue,
		Payload: payload,
	}
	ctx := context.Background()
	if queued, err := st.EnqueueOutbox(ctx, item); err != nil || !queued {
		t.Fatalf("seed notice %s: queued=%v err=%v", item.Key, queued, err)
	}
	if err := st.CompleteOutbox(ctx, item.Key, messageID, "ot_thread_7"); err != nil {
		t.Fatalf("seed notice receipt %s: %v", messageID, err)
	}
}

func runInboundCase(t *testing.T, tc inboundCase) {
	t.Helper()
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	// In-memory RoundTripper only: the whole table runs without TCP
	// networking and never creates an httptest server.
	svc.Owners[testRepo] = daemon.roundTripperClient()
	if tc.readFail {
		// GET reads fail at the transport layer; POSTs keep reaching the
		// mock (never exercised by wantErr cases).
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPost {
				if r.Body != nil {
					_ = r.Body.Close()
				}
				return nil, context.DeadlineExceeded
			}
			rec := httptest.NewRecorder()
			daemon.mux.ServeHTTP(rec, r)
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return rec.Result(), nil
		})
		svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{Transport: rt})
	}

	if !tc.emptyTaskID {
		seedTaskBinding(t, st)
	} else {
		seedBinding(t, st, testIssue, testRequester, "running")
	}
	task := testTask(tc.taskState)
	task.PendingEffect = tc.pendingEffect
	if tc.partialDelivery {
		task.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 12}
	}
	daemon.setTask(task, tc.attention)
	if tc.oldNoticeID != 0 {
		noticeID := oldNoticeMessageID
		if tc.oldNoticeAsRoot {
			noticeID = "omroot_7" // the bound topic root of the harness
		}
		seedAttentionNoticeReceipt(t, st, noticeID, tc.oldNoticeKind, tc.oldNoticeID)
	}
	if tc.parentID == currentNoticeMessageID && tc.attention != nil {
		seedAttentionNoticeReceipt(t, st, currentNoticeMessageID, tc.attention.Kind, tc.attention.ID)
	}
	if tc.failBody != "" {
		daemon.setFailureBody("/t1/", tc.failStatus, tc.failBody)
	} else if tc.failStatus != 0 {
		daemon.setFailure("/t1/", tc.failStatus)
	}

	msgAt := tc.msgAt
	if msgAt.IsZero() && !tc.dropTimestamp {
		msgAt = testMsgAt
	}
	msg := Message{
		Bot: testBot, ChatID: testChat,
		RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: tc.sender, Text: tc.text,
		Unsupported: tc.unsupported,
		// Root-integration exact DTO fields.
		MentionsOthers: tc.mentionsOthers,
		HasAttachments: tc.hasAttachments,
		CreatedAt:      msgAt,
		ParentID:       tc.parentID,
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
	if tc.sender != "" && countKeys(t, st, "react:receipt:") != 1 {
		t.Fatalf("expected exactly one message receipt: %v", pendingKeys(t, st))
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
		// --- running / reviewing: explicit steering ---
		{
			name: "running explicit steering", taskState: "running", sender: testOther,
			text: "/steer 把按钮改成蓝色", wantMutations: 1, wantPath: "/steer",
			wantBodySub: []string{`"text":"把按钮改成蓝色"`},
			wantHintKey: testActKey, // ack under the single action-outcome key
		},
		{
			name: "explicit steering still steers when mentioning others", taskState: "running",
			sender: testOther, mentionsOthers: true,
			text: "/steer @张三 把按钮改成蓝色", wantMutations: 1, wantPath: "/steer",
			wantHintKey: testActKey,
		},
		{
			name: "running question goes to Lead", taskState: "running", sender: testOther,
			text: "现在做到哪一步了", wantMutations: 1, wantPath: "/reply",
			wantHintKey: testActKey,
		},
		{
			name: "running cancel is not steering", taskState: "running", sender: testApprover,
			text: "/cancel", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "running cancel with payload still safe hint", taskState: "running", sender: testApprover,
			text: "/cancel 明天再说", wantMutations: 0, wantHintKey: "hint:",
		},

		// --- needs_input: answers carry the attention CAS ---
		{
			name: "needs_input answer replies with attention CAS", taskState: "needs_input",
			attention: testAttention("needs_input", 7, 3), sender: testOther,
			text: "蓝色", wantMutations: 1, wantPath: "/reply",
			wantBodySub: []string{`"text":"蓝色"`, `"attention_id":7`, `"revision":3`},
			wantHintKey: testActKey,
		},
		{
			// Issue #440: a reply that provably predates the current attention
			// cannot be its answer — time alone fences it into the stale hint,
			// even unquoted. The daemon never sees it.
			name: "needs_input answer older than the attention is consumed as stale", taskState: "needs_input",
			attention: testAttention("needs_input", 7, 3), sender: testOther, msgAt: staleMsgAt,
			text: "蓝色", wantMutations: 0, wantHintKey: outboxKey("hint", testIssue, "stale-attention", testMsgID),
		},
		{
			// A zero timestamp cannot prove staleness: legacy in-flight
			// dialogue without a parsable CreateTime keeps replying.
			name: "needs_input answer without a timestamp still replies", taskState: "needs_input",
			attention: testAttention("needs_input", 7, 3), sender: testOther, dropTimestamp: true,
			text: "蓝色", wantMutations: 1, wantPath: "/reply",
		},
		{
			name: "needs_input cancel is not honored", taskState: "needs_input",
			attention: testAttention("needs_input", 7, 3), sender: testRequester,
			text: "/cancel", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "needs_input misplaced slash gets guidance", taskState: "needs_input",
			attention: testAttention("needs_input", 7, 3), sender: testOther,
			text: "/steer 改标题", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name:      "needs_input without attention gives stale prompt, no fallback steer",
			taskState: "needs_input", attention: nil, sender: testOther,
			text: "蓝色", wantMutations: 0, wantHintKey: "hint:",
		},

		// --- ready_to_merge: anti-false-approval matrix ---
		{
			name: "ready_to_merge approval by approver", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "/approve", wantMutations: 1, wantPath: "/actions/approve_merge",
			wantBodySub: []string{`"attention_id":9`, `"revision":5`},
			wantHintKey: testActKey,
		},
		{
			name: "ready_to_merge approval normalization", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "  /MERGE  ", wantMutations: 1, wantPath: "/actions/approve_merge",
			wantHintKey: testActKey,
		},
		{
			name: "approval with older timestamp prompts, never approves", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			msgAt: staleMsgAt, text: "/approve", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "approval with missing timestamp prompts, never approves", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "/approve", wantMutations: 0, wantHintKey: "hint:", dropTimestamp: true,
		},
		{
			name: "approval mentioning others is guidance", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			mentionsOthers: true,
			text:           "/approve", wantMutations: 0,
			wantHintKey: "hint:" + testIssue + ":phase-guidance:",
		},
		{
			name: "approval with attachments is guidance", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			hasAttachments: true,
			text:           "/approve", wantMutations: 0,
			wantHintKey: "hint:" + testIssue + ":phase-guidance:",
		},
		{
			name: "ready_to_merge approval denied for non-approver", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testOther,
			text: "/merge", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "ready_to_merge mixed request goes to Lead", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "合并之前把按钮改蓝", wantMutations: 1, wantPath: "/reply",
			wantHintKey: testActKey,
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
			text: "/approve", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			// A resolved (closed) attention is not approvable either.
			name: "approval word with closed attention prompts, never approves", taskState: "ready_to_merge",
			attention: closedAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "/approve", wantMutations: 0, wantHintKey: "hint:",
		},

		{
			name: "ready_to_merge casual OK remains discussion", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "OK", wantMutations: 1, wantPath: "/reply", wantHintKey: testActKey,
		},
		{
			name: "ready_to_merge bare approval text goes to Lead", taskState: "ready_to_merge",
			attention: testAttention("ready_to_merge", 9, 5), sender: testApprover,
			text: "批准", wantMutations: 1, wantPath: "/reply", wantHintKey: testActKey,
		},
		// --- reconcile: approver-only commands, pending-effect gates ---
		{
			name: "reconcile issue closure resume by approver", taskState: "reconcile", pendingEffect: "close_issue:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume", wantMutations: 1, wantPath: "/actions/resume",
			wantHintKey: testActKey,
			wantBodySub: []string{`"attention_id":11`, `"revision":8`},
		},
		{
			name: "reconcile resolve-unmerged is explicit only for merge", taskState: "reconcile", pendingEffect: "push:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resolve-unmerged", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile confirm authorizes push recovery", taskState: "reconcile", pendingEffect: "push:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume --confirm", wantMutations: 1, wantPath: "/actions/resume",
			wantBodySub: []string{`"text":"/resume --confirm"`, `"attention_id":11`, `"revision":8`},
			wantHintKey: testActKey,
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
			name: "reconcile resolve-unmerged on merge authorizes recovery", taskState: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			pendingEffect: "merge:pr-12", text: "/resolve-unmerged",
			wantMutations: 1, wantPath: "/actions/resolve_unmerged",
			wantHintKey: testActKey,
		},
		{
			name: "reconcile resolve-unmerged without pending merge is refused", taskState: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			pendingEffect: "", text: "/resolve-unmerged",
			wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile verify_merge resume by approver", taskState: "reconcile", pendingEffect: "verify_merge:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume", wantMutations: 1, wantPath: "/actions/resume",
			wantHintKey: testActKey,
			wantBodySub: []string{`"attention_id":11`, `"revision":8`},
		},
		{
			name: "reconcile verify_merge rejects hyphenated resolve-unmerged", taskState: "reconcile", pendingEffect: "verify_merge:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resolve-unmerged", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile verify_merge rejects underscored resolve_unmerged", taskState: "reconcile", pendingEffect: "verify_merge:abc123",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resolve_unmerged", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile explicit recovery requires a pending effect", taskState: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resolve-unmerged", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile malformed journal denies resume", taskState: "reconcile", pendingEffect: "push: ",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/resume", wantMutations: 0, wantHintKey: "hint:",
		},
		{
			name: "reconcile cancel by approver with open attention", taskState: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "/cancel", wantMutations: 1, wantPath: "/actions/cancel",
			wantHintKey: testActKey,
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
			name: "reconcile free text gets conservative guidance", taskState: "reconcile",
			attention: testAttention("reconcile_required", 11, 8), sender: testApprover,
			text: "现在怎么样了", wantMutations: 0, wantHintKey: "hint:",
		},

		// --- queued / waiting_deps: cancellation disabled ---
		{
			name: "queued /cancel is disabled with scoped guidance", taskState: "queued",
			sender: testRequester, text: "/cancel",
			wantMutations: 0, wantHintKey: "hint:" + testIssue + ":cancel-queued:",
		},
		{
			name: "queued /cancel with payload is disabled too", taskState: "waiting_deps",
			sender: testApprover, text: "/cancel 明天再说",
			wantMutations: 0, wantHintKey: "hint:" + testIssue + ":cancel-queued:",
		},
		{
			name: "queued natural cancel request receives phase guidance", taskState: "queued",
			sender: testApprover, text: "取消这个任务",
			wantMutations: 0, wantHintKey: "hint:" + testIssue + ":phase-guidance:",
		},
		{
			name: "queued plain text gets conservative guidance", taskState: "waiting_deps",
			sender: testOther, text: "什么时候开始", wantMutations: 0, wantHintKey: "hint:",
		},

		// --- consume-only paths and failure handling ---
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
			// The daemon's 409 body carries injected slash advice: the surfaced
			// cause must stay bounded/redacted with no actionable tokens, and
			// the stale race is consumed without any rebase or resend.
			name: "conflict acknowledges stale race without rebase", taskState: "running",
			sender: testOther,
			text:   "/steer 改一下文案", failStatus: 409,
			failBody:      `{"error":{"code":"conflict","message":"阶段已推进，请改用/cancel或 /resume 重试"}}`,
			wantMutations: 1, wantHintKey: testActKey,
			wantHintText: "这条指令没能生效（daemonclient: daemon status 409 (conflict): 阶段已推进，请改用／cancel或 ／resume 重试）。请查看话题内最新进展。",
		},
		{
			// A 5xx on the mutation POST is an UNCERTAIN outcome: consumed
			// with could-not-confirm guidance (no actionable advice leaked
			// from the upstream body), never propagated to automatic
			// inbox retry and never blindly repeated.
			name: "uncertain mutation outcome consumed with guidance", taskState: "running",
			sender: testOther,
			text:   "/steer 改一下文案", failStatus: 503,
			failBody:      `{"error":{"code":"unavailable","message":"下游未确认，请改用 /resume --confirm 重新授权"}}`,
			wantMutations: 1, wantHintKey: testActKey,
			wantHintText: "修改意见的执行结果未能确认（daemonclient: daemon status 503 (unavailable): 下游未确认，请改用 ／resume --confirm 重新授权）。请以话题内最新进展为准，暂勿重复发送。",
		},
		{
			// Read-side (GET) transport failures propagate for safe retry.
			name: "transient read failure propagates", taskState: "running",
			sender: testOther, text: "改一下文案", readFail: true, wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runInboundCase(t, tc) })
	}
}

// TestMergedPartialDeliveryRejectionNamesState pins the terminal-rejection
// wording (issue #478): a merged task with a partial-delivery record still
// accepts no free-form commands; the rejection names the state as
// 已合并，部分交付, says the round is over, that the source Issue keeps
// tracking the remaining work, and names /continue as the one action that
// starts the next round. An ordinary merged task keeps the generic hint.
func TestMergedPartialDeliveryRejectionNamesState(t *testing.T) {
	for _, tc := range []struct {
		name     string
		partial  bool
		wantHint string
	}{
		{
			name:     "ordinary merged",
			wantHint: "任务当前状态（已合并交付）不接受新的指令，请等待下一步进展通知。",
		},
		{
			name:     "partial delivery merged",
			partial:  true,
			wantHint: "任务当前状态（已合并，部分交付）不接受其他指令：本轮已结束，剩余验收事项仍由来源 Issue 跟踪；如需开始下一轮，请回复 /continue。",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runInboundCase(t, inboundCase{
				taskState: stateMerged, partialDelivery: tc.partial,
				sender: testApprover, text: "继续做剩下的部分",
				wantMutations: 0, wantHintKey: "hint:" + testIssue + ":state:",
				wantHintText: tc.wantHint,
			})
		})
	}
}

// TestPartialDeliveryStateHintsQuoteThePhase pins the two recovery hints
// that quote a task's phase (issue #478): for a task whose round ended in a
// partial delivery, the wait-cancel refusal and the uncertain-action notice
// both name the state as 已合并，部分交付 instead of the completed-delivery
// label, and the refusal keeps a single pair of parentheses.
func TestPartialDeliveryStateHintsQuoteThePhase(t *testing.T) {
	for _, tc := range []struct {
		name      string
		partial   bool
		wantLabel string
	}{
		{name: "ordinary merged", wantLabel: "已合并交付"},
		{name: "partial delivery merged", partial: true, wantLabel: "已合并，部分交付"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, st := newTestService(t, testRoute("compact"))
			binding := seedBinding(t, st, testIssue, testRequester, "")
			merged := testTask(stateMerged)
			if tc.partial {
				merged.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 12}
			}
			if err := st.UpdateBindingTask(ctx, testIssue, testNode, merged.ID); err != nil {
				t.Fatal(err)
			}
			// A bound task reads back on the binding the handlers receive.
			binding.TaskID = merged.ID
			client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{
				Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, http.StatusOK, daemonclient.TaskDetail{
						Task: merged, ExternalWaitEpisode: &daemonclient.ExternalWaitEpisode{},
					})
				}),
			})
			msg := Message{Bot: testBot, ChatID: testChat, MessageID: "om_recovery_1", SenderOpenID: testApprover}
			plan := &actionPlan{NodeID: testNode, TaskID: merged.ID, Kind: actResume,
				Key: store.ActionKey(testBot, msg.MessageID), SourceMessageID: msg.MessageID}

			refusal, err := svc.waitCancelTargetState(ctx, client, plan)
			if err != nil || refusal != "任务已不在自动等待（当前阶段："+tc.wantLabel+"），取消未执行；请以话题内最新进展为准。" {
				t.Fatalf("wait-cancel refusal = %q, %v", refusal, err)
			}

			// The uncertain action: a saved plan whose attempt marker stands.
			raw, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SaveAction(ctx, plan.Key, raw); err != nil {
				t.Fatal(err)
			}
			if acquired, err := st.BeginActionAttempt(ctx, plan.Key); err != nil || !acquired {
				t.Fatalf("begin action attempt: acquired=%v %v", acquired, err)
			}
			if err := svc.reconcileActionAttempt(ctx, binding, msg, client, plan, "结果未能确认"); err != nil {
				t.Fatal(err)
			}
			outcome, err := st.OutboxItem(ctx, actionOutcomeKey(testBot, msg.MessageID))
			if err != nil {
				t.Fatal(err)
			}
			if text := decodePayload(t, outcome).Text; !strings.Contains(text, "当前任务阶段为"+tc.wantLabel+"。") {
				t.Fatalf("uncertain-action notice = %q, want the phase %q quoted", text, tc.wantLabel)
			}
		})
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
				wantHintKey: testActKey,
			})
		})
	}
	for _, tc := range []inboundCase{
		{name: "non-approver", sender: testRequester, wantHintKey: "not-approver"},
		{name: "mentions others", sender: testApprover, mentionsOthers: true, wantHintKey: "slash-invalid"},
		{name: "has attachments", sender: testApprover, hasAttachments: true, wantHintKey: "slash-invalid"},
		{name: "daemon rejects stale revision", sender: testApprover, failStatus: http.StatusConflict,
			failBody:      `{"error":{"code":"conflict","message":"合并已被占用，请改用 /retry-merge 立即重试"}}`,
			wantMutations: 1, wantPath: "/actions/resolve_unmerged", wantHintKey: testActKey,
			wantHintText: "这条指令没能生效（daemonclient: daemon status 409 (conflict): 合并已被占用，请改用 ／retry-merge 立即重试）。请查看话题内最新进展。"},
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
			if tc.wantHintKey != testActKey {
				tc.wantHintKey = "hint:" + testIssue + ":" + tc.wantHintKey + ":"
			}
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
				wantHintKey:   "hint:" + testIssue + ":slash-invalid:",
				wantHintText:  slashRejection + "当前可用指令：/resume（核对是否已合并）、/retry-merge（确认未合并并重试合并）、/cancel 取消任务。",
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
	const staleConfirmHint = "这条恢复授权可能不是针对当前核对请求的（时间戳较旧或缺失）。为防止误授权，本次未执行。"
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
					if tc.mutations == 1 {
						ic.wantHintKey = testActKey
					} else {
						ic.wantHintText = staleConfirmHint + "当前可用指令：/resume（核对远端状态，可安全继续时推进交付）、/cancel 取消任务。"
						if tc.zeroAttention {
							ic.wantHintText = staleConfirmHint + "当前可用指令：/cancel 取消任务。"
						}
					}
					t.Run("slash", func(t *testing.T) { runInboundCase(t, ic) })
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
			tc.wantMutations, tc.wantPath, tc.wantHintKey = 1, "/actions/resume", testActKey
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

// TestReconcileReplyHintsMatchPendingEffect pins the guidance matrix for
// the reconcile phase: natural text receives guidance that
// advertises exactly the actions the shared effect policy permits for the
// journaled operation — /resume only for read-back recovery, the literal
// /resume --confirm only for delivery writes, /retry-merge only for a
// recorded merge, /cancel with settled run evidence — and a command the
// journal does not admit is not an action at all, so non-approver senders
// get deterministic guidance instead of a role hint only when the command
// is lawful.
func TestReconcileReplyHintsMatchPendingEffect(t *testing.T) {
	for _, tc := range []struct {
		name, pendingEffect string
		wantResume          bool
		wantConfirm         bool
		wantUnmerged        bool
	}{
		{"no pending effect", "", true, false, false},
		{"unknown effect", "future:abc123", false, false, false},
		{"missing identity", "create_pr:", false, false, false},
		{"push", "push:abc123", true, true, false},
		{"create PR", "create_pr:abc123", true, true, false},
		{"update PR body", "update_pr_body:abc123", true, true, false},
		{"merge", "merge:abc123", true, false, true},
		// Known-merged inspection phases: resume and cancel only, never the
		// merge-replaying resolve-unmerged or the delivery confirmation.
		{"verify merge", "verify_merge:abc123", true, false, false},
		{"close issue", "close_issue:abc123", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testRoute("compact")
			svc, st, daemon := boundRoutingHarness(t, stateReconcile, testAttention(kindReconcile, 11, 2))
			task := testTask(stateReconcile)
			task.PendingEffect = tc.pendingEffect
			daemon.setTask(task, testAttention(kindReconcile, 11, 2))
			daemon.setRuns(task.ID, []daemonclient.TaskRun{{Status: "finished"}}, true)
			detail := daemonclient.TaskDetail{Task: task, Attention: testAttention(kindReconcile, 11, 2),
				Runs: []daemonclient.TaskRun{{Status: "finished"}}}
			// A command that the journaled operation does not admit is not an
			// action at all: non-approver senders then get the plain guidance.
			notApproverTag := "not-approver"
			if _, _, ok := reconcile.Parse(tc.pendingEffect).Interpret("/resume"); !ok {
				notApproverTag = "slash-invalid"
			}
			for _, reply := range []struct{ tag, sender, text string }{
				{"phase-guidance", testApprover, "现在怎么样了"},
				{notApproverTag, testOther, "/resume"},
			} {
				msg := Message{MessageID: reply.tag, SenderOpenID: reply.sender, Text: reply.text}
				if err := svc.handleReconcileReply(t.Context(), harnessBinding(t, st), route, msg, daemon.roundTripperClient(), detail); err != nil {
					t.Fatal(err)
				}
				item, ok := notificationItem(t, st, "hint:"+testIssue+":"+reply.tag+":")
				if !ok {
					t.Fatalf("missing %s hint: %v", reply.tag, pendingKeys(t, st))
				}
				text := decodePayload(t, item).Text
				if reply.tag != "phase-guidance" {
					for _, command := range []string{"/resume", "/retry-merge", "/cancel"} {
						if strings.Contains(text, command) {
							t.Fatalf("non-approver received %s: %q", command, text)
						}
					}
					continue
				}
				for _, command := range []string{"/resume", "/resume --confirm", "/retry-merge", "/cancel"} {
					advertised := strings.Contains(text, command)
					if command == "/resume" {
						advertised = hasPlainResume(text)
					}
					want := false
					switch command {
					case "/resume":
						want = tc.wantResume
					case "/resume --confirm":
						want = tc.wantConfirm
					case "/retry-merge":
						want = tc.wantUnmerged
					case "/cancel":
						want = true // settled run evidence
					}
					if advertised != want {
						t.Fatalf("%s guidance advertises %s = %t, want %t: %q", reply.tag, command, advertised, want, text)
					}
				}
			}
			if got := daemon.countMutations("/t1/"); got != 0 {
				t.Fatalf("guidance must never mutate: %+v", daemon.recorded())
			}
		})
	}
}

// harnessBinding returns the harness binding (with its linked task) so
// reply-path guidance can validate the bound scope.
func harnessBinding(t *testing.T, st *store.Store) *store.Binding {
	t.Helper()
	binding, err := st.BindingByIssue(context.Background(), testIssue)
	if err != nil {
		t.Fatal(err)
	}
	return binding
}

// TestCloseIssueRecoveryOffersResumeAndCancel pins the F3 notification
// phase: a known-merged closure failure renders the merging-stage note, the
// phase reason, the daemon's bounded reason and only /resume and the valid
// /cancel — never /resolve-unmerged or the delivery confirmation.
func TestCloseIssueRecoveryOffersResumeAndCancel(t *testing.T) {
	const reason = "Issue closure failed: connection reset"
	attention := testAttention(kindReconcile, 11, 8)
	svc, st, _ := boundRoutingHarness(t, stateReconcile, attention)
	task := testTask(stateReconcile)
	task.PendingEffect, task.ReconcileReason = "close_issue:abc123", reason
	binding := harnessBinding(t, st)
	item := svc.attentionOutbox(binding, daemonclient.TaskDetail{Task: task, Attention: attention,
		Runs: []daemonclient.TaskRun{}}, *attention)
	body := decodePayload(t, item).Text
	if !strings.Contains(body, "（合并交付阶段）") || !strings.Contains(body, "PR 已合并，正在核对源 Issue 是否关闭") ||
		!strings.Contains(body, reason) || !strings.Contains(body, "/resume") ||
		!strings.Contains(body, "/cancel") || strings.Contains(body, "/resolve-unmerged") || strings.Contains(body, "/retry-merge") ||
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
	attention := testAttention(kindReconcile, 12, 9)
	svc, st, _ := boundRoutingHarness(t, stateReconcile, attention)
	task := testTask(stateReconcile)
	task.PendingEffect, task.ReconcileReason = "verify_merge:abc123", reason
	binding := harnessBinding(t, st)
	item := svc.attentionOutbox(binding, daemonclient.TaskDetail{Task: task, Attention: attention,
		Runs: []daemonclient.TaskRun{}}, *attention)
	body := decodePayload(t, item).Text
	if !strings.Contains(body, "（合并交付阶段）") || !strings.Contains(body, mergeVerificationHint) ||
		!strings.Contains(body, reason) || !strings.Contains(body, "/resume") ||
		!strings.Contains(body, "/cancel") || strings.Contains(body, "/resolve-unmerged") || strings.Contains(body, "/retry-merge") ||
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
	svc.Owners[testRepo] = daemon.roundTripperClient()

	seedTaskBinding(t, st)
	// Deliberately do NOT register the task: GET /tasks/t1 returns 404.

	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "改一下",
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
// a crash between SaveAction and the Daemon POST leaves a durable plan with
// no recorded outcome. Explicitly seeding such a plan (no in-process
// dispatch ever ran), the redelivered message must resend the EXACT saved
// endpoint and body with the same key BEFORE the current Task read — even
// though the task has since moved to a different state (a needs_input
// answer must not turn into a steer or an approval).
func TestHandleMessageCrashReplayPreservesPlan(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	var reads int
	svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				reads++
			}
			return daemon.transport(nil)(r)
		}),
	})

	seedTaskBinding(t, st)

	// Crash simulation: the reply plan was durably saved, the daemon POST
	// never happened and no outcome was recorded.
	key := store.ActionKey(testBot, testMsgID)
	plan := actionPlan{
		JournalVersion:  json.RawMessage(actionJournalVersion),
		NodeID:          testNode,
		TaskID:          "t1",
		Kind:            actReply,
		Key:             key,
		Command:         daemonclient.Command{Text: "蓝色", AttentionID: 7, Revision: 3},
		SourceMessageID: testMsgID,
		ReplyKind:       replyAnswer,
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if err := st.SaveAction(context.Background(), key, encoded); err != nil {
		t.Fatalf("seed plan: %v", err)
	}

	// The daemon moved on to ready_to_merge with a DIFFERENT open attention
	// while the bridge was "down": the replay must still hit /reply, never
	// derive an approval from the new state.
	daemon.setTask(testTask("ready_to_merge"), testAttention("ready_to_merge", 9, 5))

	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "蓝色", CreatedAt: testMsgAt,
	}
	handled, err := svc.HandleMessage(context.Background(), msg)
	if err != nil || !handled {
		t.Fatalf("replay: handled=%v err=%v", handled, err)
	}
	calls := daemon.recorded()
	if len(calls) != 1 || !strings.Contains(calls[0].Path, "/reply") {
		t.Fatalf("replay must resend the saved reply exactly once: %+v", calls)
	}
	if reads != 0 {
		t.Fatalf("unsent plan must dispatch before any GET, got %d reads", reads)
	}
	if calls[0].Key != key {
		t.Fatalf("replay key %q, want seeded %q", calls[0].Key, key)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(calls[0].Body), &body); err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if body["text"] != "蓝色" || body["attention_id"] != float64(7) || body["revision"] != float64(3) {
		t.Fatalf("replay body must keep the original command: %v", body)
	}
	if countKeys(t, st, testActKey) != 1 {
		t.Fatalf("expected the ack under the outcome key, got %v", pendingKeys(t, st))
	}

	// Post-outcome redelivery: the recorded outcome consumes the replay
	// without another POST.
	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if got := len(daemon.recorded()); got != 1 {
		t.Fatalf("post-outcome redelivery must not POST again, calls: %+v", daemon.recorded())
	}
}

// TestHandleMessageDeliveryResumeReplayKeepsOriginalAttention proves the
// persisted delivery recovery plan replays its exact endpoint, body and key:
// after the daemon supersedes the open attention, a redelivered message must
// still carry the ORIGINAL attention id/revision and never rebind to the
// newer attention (replaySavedPlan runs ahead of the task re-read). The
// newer attention's CreatedAt is strictly after the message's, so any
// freshness-gated reclassification would prompt with zero POSTs — the single
// recorded mutation therefore proves the seeded unsent plan was replayed
// under the attempt journal.
func TestHandleMessageDeliveryResumeReplayKeepsOriginalAttention(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.roundTripperClient()

	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatalf("link task: %v", err)
	}
	// Crash simulation: the delivery recovery plan was durably saved with
	// the attention that was open when the operator sent /resume, the daemon
	// POST never happened and no attempt marker or outcome exists.
	key := store.ActionKey(testBot, testMsgID)
	plan := actionPlan{
		JournalVersion:  json.RawMessage(actionJournalVersion),
		NodeID:          testNode,
		TaskID:          "t1",
		Kind:            actResume,
		Key:             key,
		Command:         daemonclient.Command{Text: "/resume", AttentionID: 11, Revision: 8},
		SourceMessageID: testMsgID,
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if err := st.SaveAction(context.Background(), key, encoded); err != nil {
		t.Fatalf("seed plan: %v", err)
	}

	task := testTask(stateReconcile)
	task.PendingEffect = "push:abc123"
	// The daemon superseded the attention (newer id/revision, CreatedAt
	// strictly after the message) while the bridge was "down": freshness
	// reclassification would reject the message, so the only acceptable
	// outcome is the replayed persisted plan.
	newer := testAttention(kindReconcile, 12, 9)
	newer.CreatedAt = testMsgAt.Add(time.Minute)
	daemon.setTask(task, newer)

	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testApprover, Text: "/resume", CreatedAt: testMsgAt,
	}
	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("replay: %v", err)
	}
	calls := daemon.recorded()
	if len(calls) != 1 {
		t.Fatalf("replay should send the saved plan exactly once: %+v", calls)
	}
	// Full identity covers the exact endpoint, the seeded original key and
	// the exact body — a body equal to the persisted plan cannot carry the
	// newer attention (12/9), so no rebind can hide.
	if replay := calls[0]; replay.Key != key || !strings.Contains(replay.Path, "/actions/resume") ||
		!strings.Contains(replay.Body, `"text":"/resume"`) ||
		!strings.Contains(replay.Body, `"attention_id":11`) ||
		!strings.Contains(replay.Body, `"revision":8`) {
		t.Fatalf("replay must resend the exact persisted plan: %+v", replay)
	}
	if countKeys(t, st, testActKey) != 1 {
		t.Fatalf("expected the ack under the outcome key, got %v", pendingKeys(t, st))
	}
}

// TestHandleMessagePostOutcomeRedeliveryConsumedWithoutPost: after a
// successful action the outcome is recorded under the single outcome key;
// a redelivered message is consumed from that record BEFORE the current
// Task read — no second POST and not even a detail read (the task is gone
// here: a read would queue a task-missing hint).
func TestHandleMessagePostOutcomeRedeliveryConsumedWithoutPost(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.roundTripperClient()

	seedTaskBinding(t, st)
	daemon.setTask(testTask("running"), nil)

	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "/steer 把标题改短", CreatedAt: testMsgAt,
	}

	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	if got := daemon.countMutations("/t1/"); got != 1 {
		t.Fatalf("first delivery mutations = %d, want 1: %+v", got, daemon.recorded())
	}
	if countKeys(t, st, testActKey) != 1 {
		t.Fatalf("expected one ack under %s, got %v", testActKey, pendingKeys(t, st))
	}

	// The task disappears before the redelivery: consumption purely from the
	// recorded outcome must not read the task (no task-missing hint) and
	// must not POST again.
	daemon.clearTask("t1")
	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if got := daemon.countMutations("/t1/"); got != 1 {
		t.Fatalf("post-outcome redelivery must not POST, calls: %+v", daemon.recorded())
	}
	if got := countKeys(t, st, "hint:"); got != 1 {
		t.Fatalf("redelivery must not queue any new hint, keys: %v", pendingKeys(t, st))
	}
}

// TestHandleMessageUncertainOutcomeConsumedWithoutSecondPost: a 503 or a
// transport timeout on the mutation POST is an uncertain outcome. The first
// delivery records the could-not-confirm notice under the outcome key and
// never propagates the error; a redelivery consumes from that record and
// issues no second POST.
func TestHandleMessageUncertainOutcomeConsumedWithoutSecondPost(t *testing.T) {
	cases := []struct {
		name      string
		causeSub  string // redacted cause expected inside the notice
		firstPOST bool   // whether the first POST is observed by the mock
		client    func(*mockDaemon) *daemonclient.Client
	}{
		{
			name:      "503",
			causeSub:  "injected failure",
			firstPOST: true,
			client: func(d *mockDaemon) *daemonclient.Client {
				d.setFailure("/t1/", http.StatusServiceUnavailable)
				return d.roundTripperClient()
			},
		},
		{
			name:      "timeout",
			causeSub:  "context deadline exceeded",
			firstPOST: false, // dropped in transport, never recorded
			client: func(d *mockDaemon) *daemonclient.Client {
				return d.postFailClient(context.DeadlineExceeded)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, st := newTestService(t, testRoute("compact"))
			daemon := newMockDaemon()
			defer daemon.close()
			svc.Owners[testRepo] = tc.client(daemon)

			seedTaskBinding(t, st)
			daemon.setTask(testTask("running"), nil)

			msg := Message{
				Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
				MessageID: testMsgID, SenderOpenID: testOther, Text: "/steer 改一下文案", CreatedAt: testMsgAt,
			}
			if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
				t.Fatalf("uncertain outcome must not propagate, got: %v", err)
			}
			if got := daemon.countMutations("/t1/"); got != boolToInt(tc.firstPOST) {
				t.Fatalf("first delivery POSTs = %d, want %d", got, boolToInt(tc.firstPOST))
			}
			text := outboxText(t, st, testActKey)
			if !strings.Contains(text, "执行结果未能确认") || !strings.Contains(text, tc.causeSub) {
				t.Fatalf("uncertain notice missing cause/guidance: %q", text)
			}
			if strings.ContainsAny(text, "\n\r") {
				t.Fatalf("uncertain notice must be single-line: %q", text)
			}

			// Redelivery consumes from the recorded outcome: no second POST.
			if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
				t.Fatalf("redelivery: %v", err)
			}
			if got := daemon.countMutations("/t1/"); got != boolToInt(tc.firstPOST) {
				t.Fatalf("redelivery must not POST again, calls: %+v", daemon.recorded())
			}
		})
	}
}

// TestHandleMessageMalformedSuccessConsumedWithoutSecondPost: a 200 with an
// undecodable success envelope is an uncertain outcome — consumed with
// redacted guidance (the raw body never leaks) and never re-POSTed on
// redelivery.
func TestHandleMessageMalformedSuccessConsumedWithoutSecondPost(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.roundTripperClient()

	seedTaskBinding(t, st)
	daemon.setTask(testTask("running"), nil)
	daemon.setFailureBody("/t1/", 0, "<<<RAW-LEAK-ATTEMPT>>>")

	msg := Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "/steer 改一下文案", CreatedAt: testMsgAt,
	}
	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("malformed envelope must not propagate, got: %v", err)
	}
	if got := daemon.countMutations("/t1/"); got != 1 {
		t.Fatalf("mutations = %d, want 1", got)
	}
	text := outboxText(t, st, testActKey)
	if !strings.Contains(text, "执行结果未能确认") {
		t.Fatalf("expected uncertain guidance, got %q", text)
	}
	if strings.Contains(text, "RAW-LEAK-ATTEMPT") || strings.ContainsAny(text, "\n\r") {
		t.Fatalf("raw body leaked into guidance: %q", text)
	}

	if _, err := svc.HandleMessage(context.Background(), msg); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if got := daemon.countMutations("/t1/"); got != 1 {
		t.Fatalf("redelivery must not POST again, calls: %+v", daemon.recorded())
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
	svc.Owners[testRepo] = daemon.roundTripperClient()

	seedTaskBinding(t, st)
	wrong := testTask("running")
	wrong.IssueKey = "1b-coach/mr-1b#8" // daemon says another issue
	daemon.setTask(wrong, nil)

	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "改一下", CreatedAt: testMsgAt,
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
	svc.Owners["1B-COACH/MR-1B"] = daemon.roundTripperClient() // wrong-case key must fail...
	// ...and the canonical lower-case key must route.
	svc.Owners[testRepo] = daemon.roundTripperClient()

	seedTaskBinding(t, st)
	differentCase := testTask("running")
	differentCase.Repo = "1B-Coach/MR-1B"
	daemon.setTask(differentCase, nil)

	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "/steer 改一下", CreatedAt: testMsgAt,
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
	seedTaskBinding(t, st)
	daemon.setTask(testTask("running"), nil)
	_ = daemon

	handled, err := svc.HandleMessage(context.Background(), Message{
		Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "改一下", CreatedAt: testMsgAt,
	})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
}

// TestApprovalWordMatching pins the anti-false-approval rules: question
// forms ("合并？", "approve?") are questions, never approval words.
func TestApprovalWordMatching(t *testing.T) {
	approved := []string{"/approve", "/merge", " /MERGE  "}
	rejected := []string{"批准", "合并", "通过", "同意合并", "可以合并", "OK", "ok", "lgtm",
		"LGTM", "approve", "merge", "  合并！ ", "ok。", "！merge",
		"", "/approve?", "/merge!", "合并之前把按钮改蓝", "好的 合并", "ok 马上", "先别合并", "merge it",
		"批准了吗", "/cancel", " LGTM 吧", "approve?", "合并？", "可以合并吗？"}
	for _, s := range approved {
		if !isMergeCommand(s) {
			t.Errorf("isMergeCommand(%q) = false, want true", s)
		}
	}
	for _, s := range rejected {
		if isMergeCommand(s) {
			t.Errorf("isMergeCommand(%q) = true, want false", s)
		}
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestHandleMessageAttemptRecoveryNeverPostsAgain(t *testing.T) {
	for _, failure := range []string{"caller cancelled after POST", "outbox insert failed"} {
		t.Run(failure, func(t *testing.T) {
			// The reconcile cancel stays a lawful mutation, so it carries the
			// uncertain-outcome protocol: a committed attempt without a
			// recorded outcome recovers read-only, never a second POST.
			svc, st, daemon := boundRoutingHarness(t, stateReconcile, testAttention(kindReconcile, 11, 8))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			changeOutbox := func(ctx context.Context, sql string) error {
				return st.Change(ctx, func(tx *store.Tx) error {
					_, err := tx.Exec(sql)
					return err
				})
			}
			if failure == "outbox insert failed" {
				err := changeOutbox(ctx, `CREATE TRIGGER fail_action_outcome BEFORE INSERT ON outbox
					WHEN NEW.key LIKE 'hint:act:%' BEGIN SELECT RAISE(ABORT, 'outbox unavailable'); END`)
				if err != nil {
					t.Fatal(err)
				}
			}
			key := store.ActionKey(testBot, testMsgID)
			var reads int
			svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						reads++
						return daemon.transport(nil)(r)
					}
					acquired, err := st.BeginActionAttempt(r.Context(), key)
					if err != nil || acquired {
						t.Fatalf("attempt must already be durable at POST: acquired=%v, err=%v", acquired, err)
					}
					resp, err := daemon.transport(nil)(r)
					daemon.setTask(testTask(stateCancelled), nil)
					if failure == "caller cancelled after POST" {
						_ = resp.Body.Close()
						cancel()
						return nil, errors.New("lost response")
					}
					return resp, err
				}),
			})
			msg := Message{Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
				MessageID: testMsgID, SenderOpenID: testApprover, Text: "/cancel"}
			_, err := svc.HandleMessage(ctx, msg)
			if failure == "caller cancelled after POST" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("first delivery error = %v, want cancelled context", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "outbox unavailable") {
					t.Fatalf("first delivery error = %v, want outbox failure", err)
				}
				if err := changeOutbox(context.Background(), "DROP TRIGGER fail_action_outcome"); err != nil {
					t.Fatal(err)
				}
			}
			if recorded, err := st.ActionOutcomeRecorded(context.Background(), key); err != nil || recorded {
				t.Fatalf("outcome should be absent: recorded=%v err=%v", recorded, err)
			}
			for range 2 {
				if handled, err := svc.HandleMessage(context.Background(), msg); err != nil || !handled {
					t.Fatalf("recovery: handled=%v err=%v", handled, err)
				}
			}
			if calls := daemon.recorded(); len(calls) != 1 || reads != 2 {
				t.Fatalf("expected one POST and two reads (initial, recovery): %+v reads=%d", calls, reads)
			}
			notice := outboxText(t, st, testActKey)
			if !strings.Contains(notice, "执行结果未能确认") || !strings.Contains(notice, "当前任务阶段为") ||
				strings.Contains(notice, "已接受取消指令") {
				t.Fatalf("ambiguous state was not handled conservatively: %q", notice)
			}
		})
	}
}

// TestHandleMessageCancelPlanRecovery pins the durable cancel-plan rules.
// ANY still-pending saved cancel plan without a valid positive attention id
// and revision — including the current journal version carrying the old
// queued-only task revision — is refused before any attempt marker is
// created and recovers READ-ONLY (no POST, uncertain outcome). A plan whose
// attempt was already committed recovers read-only too, a previously
// recorded finalized outcome is retained and consumed, legacy
// provenance-less plans never POST again, and a valid reconcile cancel plan
// keeps replaying its saved endpoint, idempotency key and attention CAS even
// after the task left its original phase. Every case replays through the
// inbound bound-message handler (HandleMessage); the actual app inbox has
// its own HTTP overlay coverage.
func TestHandleMessageCancelPlanRecovery(t *testing.T) {
	seedPlan := func(t *testing.T, st *store.Store, key string, plan actionPlan) {
		t.Helper()
		raw, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SaveAction(context.Background(), key, raw); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("legacy bare cancel recovers read-only", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, stateQueued, nil)
		key := store.ActionKey(testBot, testMsgID)
		seedPlan(t, st, key, actionPlan{NodeID: testNode, TaskID: "t1", Kind: actCancel, Key: key,
			SourceMessageID: testMsgID})
		deliver(t, svc, testRequester, "/cancel")
		if calls := daemon.recorded(); len(calls) != 0 {
			t.Fatalf("legacy unguarded cancellation must be consumed without POST: %+v", calls)
		}
		if text := outboxText(t, st, testActKey); !strings.Contains(text, "无法核对") {
			t.Fatalf("legacy plan outcome = %q", text)
		}
	})

	t.Run("current-version cancel missing attention ID recovers read-only", func(t *testing.T) {
		// Queue-to-running interleave: the plan was saved while the task was
		// queued; by replay time the task is running. The old queued-only
		// task revision is never a valid dispatch credential.
		svc, st, daemon := boundRoutingHarness(t, stateRunning, nil)
		key := store.ActionKey(testBot, testMsgID)
		plan := actionPlan{JournalVersion: json.RawMessage(actionJournalVersion), NodeID: testNode,
			TaskID: "t1", Kind: actCancel, Key: key,
			Command: daemonclient.Command{Revision: 27}, SourceMessageID: testMsgID}
		// Even a cancelled context must not dispatch or record anything.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		binding := &store.Binding{Bot: testBot, IssueKey: testIssue, DaemonNodeID: testNode, TaskID: "t1"}
		msg := Message{Bot: testBot, MessageID: testMsgID}
		if _, err := svc.runPlan(ctx, binding, msg, daemon.roundTripperClient(), &plan); !errors.Is(err, context.Canceled) {
			t.Fatalf("run with a cancelled context: %v", err)
		}
		if calls := daemon.recorded(); len(calls) != 0 {
			t.Fatalf("cancelled context dispatched a plan: %+v", calls)
		}
		seedPlan(t, st, key, plan)
		deliver(t, svc, testRequester, "/cancel")
		if calls := daemon.recorded(); len(calls) != 0 {
			t.Fatalf("queued-era cancel plan must be refused without any POST: %+v", calls)
		}
		text := outboxText(t, st, testActKey)
		if !strings.Contains(text, "原取消指令缺少有效的对账待办编号或版本，未重新发送") ||
			!strings.Contains(text, "执行结果未能确认") || strings.Contains(text, "/cancel") {
			t.Fatalf("refusal must recover read-only without routes: %q", text)
		}
		// Redelivery consumes the recorded outcome: still zero POSTs.
		deliver(t, svc, testRequester, "/cancel")
		if calls := daemon.recorded(); len(calls) != 0 {
			t.Fatalf("redelivery after refusal must not POST: %+v", calls)
		}
	})

	t.Run("missing or negative revision recovers read-only", func(t *testing.T) {
		for _, cas := range []daemonclient.Command{
			{AttentionID: 11, Revision: 0},  // missing revision
			{AttentionID: -3, Revision: -8}, // negative CAS
		} {
			svc, st, daemon := boundRoutingHarness(t, stateQueued, nil)
			key := store.ActionKey(testBot, testMsgID)
			seedPlan(t, st, key, actionPlan{JournalVersion: json.RawMessage(actionJournalVersion),
				NodeID: testNode, TaskID: "t1", Kind: actCancel, Key: key,
				Command: cas, SourceMessageID: testMsgID})
			deliver(t, svc, testApprover, "/cancel")
			if calls := daemon.recorded(); len(calls) != 0 {
				t.Fatalf("invalid CAS %+v must be refused without any POST: %+v", cas, calls)
			}
			text := outboxText(t, st, testActKey)
			if !strings.Contains(text, "原取消指令缺少有效的对账待办编号或版本，未重新发送") ||
				strings.Contains(text, "/cancel") {
				t.Fatalf("invalid CAS %+v must recover read-only without routes: %q", cas, text)
			}
		}
	})

	t.Run("seeded finalized outcome is retained", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, stateQueued, nil)
		key := store.ActionKey(testBot, testMsgID)
		seedPlan(t, st, key, actionPlan{JournalVersion: json.RawMessage(actionJournalVersion),
			NodeID: testNode, TaskID: "t1", Kind: actCancel, Key: key,
			Command: daemonclient.Command{Revision: 5}, SourceMessageID: testMsgID})
		seeded := "预先记录的最终结果"
		if err := st.RecordActionOutcome(context.Background(), key, store.Outbox{
			Key: actionOutcomeKey(testBot, testMsgID), Bot: testBot, ChatID: testChat,
			ThreadID: "ot_thread_7", RootMessageID: "omroot_7", IssueKey: testIssue,
			Payload: []byte(`{"text":"` + seeded + `"}`),
		}); err != nil {
			t.Fatal(err)
		}
		reads := countRecoveryTaskReads(svc, daemon)
		deliver(t, svc, testRequester, "/cancel")
		if calls := daemon.recorded(); len(calls) != 0 {
			t.Fatalf("recorded outcome must consume the replay without POST: %+v", calls)
		}
		if *reads != 0 {
			t.Fatalf("recorded outcome must consume before any task read, got %d", *reads)
		}
		if text := outboxText(t, st, testActKey); text != seeded {
			t.Fatalf("previously finalized outcome overwritten: %q", text)
		}
	})

	t.Run("attempted valid-CAS cancel plan recovers read-only", func(t *testing.T) {
		// The attempt-marker branch is only reachable for a cancel plan with
		// a valid attention CAS (the CAS gate precedes attempt reservation):
		// a committed attempt without an outcome stays uncertain forever.
		svc, st, daemon := boundRoutingHarness(t, stateReconcile, testAttention(kindReconcile, 11, 8))
		key := store.ActionKey(testBot, testMsgID)
		seedPlan(t, st, key, actionPlan{JournalVersion: json.RawMessage(actionJournalVersion), NodeID: testNode,
			TaskID: "t1", Kind: actCancel, Key: key,
			Command: daemonclient.Command{AttentionID: 11, Revision: 8}, SourceMessageID: testMsgID})
		if acquired, err := st.BeginActionAttempt(context.Background(), key); err != nil || !acquired {
			t.Fatalf("seed attempt marker: acquired=%v err=%v", acquired, err)
		}
		deliver(t, svc, testApprover, "/cancel")
		if calls := daemon.recorded(); len(calls) != 0 {
			t.Fatalf("uncertain cancel plan must never be re-sent: %+v", calls)
		}
		text := outboxText(t, st, testActKey)
		if !strings.Contains(text, "执行结果未能确认") || !strings.Contains(text, "已记录发送尝试") {
			t.Fatalf("prior uncertain plan must recover read-only: %q", text)
		}
	})

	t.Run("reconcile cancel plan replays with attention CAS", func(t *testing.T) {
		svc, st, daemon := boundRoutingHarness(t, stateRunning, nil)
		key := store.ActionKey(testBot, testMsgID)
		seedPlan(t, st, key, actionPlan{JournalVersion: json.RawMessage(actionJournalVersion), NodeID: testNode,
			TaskID: "t1", Kind: actCancel, Key: key,
			Command: daemonclient.Command{AttentionID: 11, Revision: 8}, SourceMessageID: testMsgID})
		deliver(t, svc, testRequester, "/cancel")
		calls := daemon.recorded()
		if len(calls) != 1 || calls[0].Path != "/api/v1/tasks/t1/actions/cancel" ||
			calls[0].Key != key ||
			!strings.Contains(calls[0].Body, `"attention_id":11`) ||
			!strings.Contains(calls[0].Body, `"revision":8`) {
			t.Fatalf("valid cancel plan must preserve endpoint, key and attention CAS: %+v", calls)
		}
		if text := outboxText(t, st, testActKey); !strings.Contains(text, "已接受取消指令") {
			t.Fatalf("replayed cancel ack = %q", text)
		}
	})
}

func TestHandleMessageConflictPreservesRedactedCodeAndCause(t *testing.T) {
	for _, code := range []string{"conflict", "idempotency_key_conflict"} {
		t.Run(code, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateReconcile, testAttention(kindReconcile, 11, 8))
			daemon.setFailureBody("/actions/cancel", http.StatusConflict,
				`{"error":{"code":"`+code+`","message":"prior runs have not been reconciled\ncredential test-token `+
					strings.Repeat("长", 900)+`END"}}`)
			deliver(t, svc, testApprover, "/cancel")
			text := outboxText(t, st, testActKey)
			if !strings.Contains(text, "("+code+")") || !strings.Contains(text, "prior runs have not been reconciled") ||
				strings.Contains(text, "test-token") || strings.Contains(text, "END") || strings.Contains(text, "\n") ||
				strings.Contains(text, "/cancel") || strings.Contains(text, "再试") {
				t.Fatalf("unexpected conflict guidance: %q", text)
			}
			if got := daemon.countMutations("/actions/cancel"); got != 1 {
				t.Fatalf("cancellation attempts = %d", got)
			}
		})
	}
}

func TestReconcileReplyDispatchMatchesJournal(t *testing.T) {
	for _, tc := range []struct {
		name, effect, text, action string
		wantText                   string // dispatched text override (alias rewrite)
	}{
		{"resume without effect", "", "/resume", "resume", ""},
		{"explicit without effect", "", "/resolve-unmerged", "", ""},
		{"explicit merge effect", "merge:abc123", "/resolve-unmerged", "resolve_unmerged", ""},
		{"explicit push effect is merge-only", "push:abc123", "/resolve-unmerged", "", ""},
		{"confirm push effect", "push:abc123", " /resume --confirm ", "resume", ""},
		{"explicit merge alias", "merge:abc123", "/resolve_unmerged", "resolve_unmerged", ""},
		// The canonical /retry-merge spelling (case-insensitive, outer
		// whitespace tolerated) is wired to the exact /resolve-unmerged the
		// daemon validates; it never dispatches for a non-merge record.
		{"retry-merge dispatches canonical command", "merge:abc123", "/retry-merge", "resolve_unmerged", reconcile.ResolveCommand},
		{"retry-merge case-insensitive", "merge:abc123", " /Retry-Merge ", "resolve_unmerged", reconcile.ResolveCommand},
		{"retry-merge outer whitespace only", "merge:abc123", "/RETRY-MERGE ", "resolve_unmerged", reconcile.ResolveCommand},
		{"retry-merge needs a recorded merge", "push:abc123", "/retry-merge", "", ""},
		{"retry-merge question form is text", "merge:abc123", "/retry-merge?", "", ""},
		{"retry-merge embedded sentence is text", "merge:abc123", "先 /retry-merge 一下", "", ""},
		{"confirm text with an argument is not exact", "push:abc123", "/resume --confirm push:abc", "", ""},
		{"resume malformed effect", "push: ", "/resume", "", ""},
		{"confirm malformed effect", "push: ", "/resume --confirm", "", ""},
		{"explicit unknown effect", "future:abc123", "/resolve-unmerged", "", ""},
		{"cancel malformed effect", "push: ", "/cancel", "cancel", ""},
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
					wantText := tc.text
					if tc.wantText != "" {
						wantText = tc.wantText
					}
					if tc.action == reconcile.Cancel {
						wantText = ""
					}
					if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil ||
						cmd.AttentionID != 11 || cmd.Revision != 8 || cmd.Text != wantText {
						t.Fatalf("missing original command text or attention CAS: %+v (%v)", cmd, err)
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
