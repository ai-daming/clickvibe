package bridge

// Issue #440 regression coverage for the two inbound-facing halves of the
// human-attention change:
//
//  1. New human-attention notifications compose as ONE actionable text in
//     the original topic — intro, concrete reason, phase-valid instructions,
//     authorized native mentions and the PR/Issue link — and start their
//     durable journal at the text checkpoint (never a card dispatch).
//
//  2. A reply that answered a superseded notice — quoted by Feishu
//     parent_id to a delivered attention receipt of another attention, or
//     unquoted but provably older than the current attention — is consumed
//     with the stale hint and never acts on the current attention, while
//     ordinary topic dialogue, in-flight answers and the explicit
//     authorization paths keep their exact existing behavior.
//
// Delivery itself (durable outbox, dispatch checkpoints, uncertain-write
// parking) is covered by app/outbox_attention_card_test.go; the receipt
// resolution primitive by store/outbox_attention_test.go.

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// fenceNoticeID is the attention id of the seeded historical notice: the
// superseded predecessor of the harness's current attention (id 7).
const fenceNoticeID = 3

// TestAttentionNoticeTextFirstCompose pins the text-first composition per
// attention kind: the row starts at the text checkpoint (the delivery
// journal's text path posts this text directly and never attempts a card),
// the card snapshot stays as the journal anchor, and the plain text carries
// intro, reason, phase instructions and the link footer.
func TestAttentionNoticeTextFirstCompose(t *testing.T) {
	binding := attentionSenderBinding()
	build := func(detail daemonclient.TaskDetail, attention daemonclient.Attention) store.OutboundPayload {
		t.Helper()
		return decodePayload(t, approverService().attentionOutbox(binding, detail, attention))
	}

	t.Run("needs_input", func(t *testing.T) {
		detail := daemonclient.TaskDetail{Task: testTask(stateNeedsInput)}
		payload := build(detail, daemonclient.Attention{ID: 12, Kind: kindNeedsInput,
			PromptText: "想要蓝色还是绿色的按钮？"})
		if payload.AttentionDelivery != store.AttentionTextPending {
			t.Fatalf("attention row must start text-first, got %q", payload.AttentionDelivery)
		}
		if payload.AttentionCard == nil || payload.AttentionCard.Phase != kindNeedsInput {
			t.Fatalf("card journal anchor lost: %+v", payload.AttentionCard)
		}
		for _, want := range []string{needsInputIntro, "想要蓝色还是绿色的按钮？", "请在此话题回复。", prLink} {
			if !contains(payload.Text, want) {
				t.Fatalf("needs_input text lost %q: %q", want, payload.Text)
			}
		}
	})

	t.Run("review takeover", func(t *testing.T) {
		detail := daemonclient.TaskDetail{Task: testTask(stateNeedsInput)}
		payload := build(detail, daemonclient.Attention{ID: 12, Kind: kindReviewTakeover,
			PromptText: "审查阻断原因 " + reviewTakeoverPromptSuffix})
		if payload.AttentionDelivery != store.AttentionTextPending {
			t.Fatalf("review takeover row must start text-first, got %q", payload.AttentionDelivery)
		}
		for _, want := range []string{reviewTakeoverIntro, "Web Console", prLink} {
			if !contains(payload.Text, want) {
				t.Fatalf("review takeover text lost %q: %q", want, payload.Text)
			}
		}
	})

	t.Run("ready_to_merge keeps approval authorization", func(t *testing.T) {
		detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
		detail.ReviewReport = approveVerdictPrefix + `"decisionBrief":"批准合并：补丁恢复外部测试服务。"` + approveVerdictSuffix
		detail.PRURL = prLink
		payload := build(detail, daemonclient.Attention{ID: 12, Kind: kindReadyToMerge})
		if payload.AttentionDelivery != store.AttentionTextPending {
			t.Fatalf("ready_to_merge row must start text-first, got %q", payload.AttentionDelivery)
		}
		for _, want := range []string{mergeReadyIntro, "批准合并：补丁恢复外部测试服务。", "/approve", prLink} {
			if !contains(payload.Text, want) {
				t.Fatalf("ready_to_merge text lost %q: %q", want, payload.Text)
			}
		}
		if !contains(payload.Text, mergeReadyApprovalPrefix) {
			t.Fatalf("approval audience instruction lost: %q", payload.Text)
		}
	})

	t.Run("reconcile", func(t *testing.T) {
		detail := daemonclient.TaskDetail{Task: testTask(stateReconcile)}
		detail.PendingEffect = "push:sha"
		detail.ReconcileReason = "push 被拒绝：分支受保护"
		payload := build(detail, daemonclient.Attention{ID: 12, Kind: kindReconcile,
			PromptText: detail.ReconcileReason})
		if payload.AttentionDelivery != store.AttentionTextPending {
			t.Fatalf("reconcile row must start text-first, got %q", payload.AttentionDelivery)
		}
		for _, want := range []string{"人工核对阶段", "push 被拒绝", prLink} {
			if !contains(payload.Text, want) {
				t.Fatalf("reconcile text lost %q: %q", want, payload.Text)
			}
		}
	})
}

func contains(haystack, needle string) bool { return strings.Contains(haystack, needle) }

// TestSupersededNoticeReplyFence reproduces the #430 misattribution end to
// end: a reply physically quoted to a superseded notice — even with a fresh
// timestamp — must never answer the attention that replaced it, while
// quoting the current notice, quoting ordinary topic messages and fresh
// unquoted replies keep dispatching. Explicit authorization paths keep
// their own gates: quoted stale approvals and reconcile commands fence,
// delayed unquoted approvals still flow through the existing
// stale-approval notice, and quoted stale /reply fences like ordinary text.
func TestSupersededNoticeReplyFence(t *testing.T) {
	needsInputCurrent := func() *daemonclient.Attention { return testAttention(kindNeedsInput, 7, 3) }
	staleHintKey := outboxKey("hint", testIssue, "stale-attention", testMsgID)
	for _, tc := range []inboundCase{
		{
			// THE regression: the #430 sequence. The reply quotes the old
			// needs_input notice; the current attention is a different one.
			// Before the fence this dispatched the old answer onto the new
			// attention; now it is consumed with the stale hint and the
			// phase-valid recovery actions.
			name: "quoted stale notice with fresh timestamp never answers", taskState: stateNeedsInput,
			attention: needsInputCurrent(), sender: testOther, text: "蓝色",
			parentID: oldNoticeMessageID, oldNoticeKind: kindNeedsInput, oldNoticeID: fenceNoticeID,
			wantMutations: 0, wantHintKey: staleHintKey,
			wantHintText: "这个提问已被其他人处理或已过期，请查看最新进展后再回复。当前可用指令：/reply <答复内容>。",
		},
		{
			// In-flight compatibility: quoting the CURRENT notice is the
			// natural answer and still dispatches with the attention CAS.
			name: "quoted current notice still answers", taskState: stateNeedsInput,
			attention: needsInputCurrent(), sender: testOther, text: "蓝色",
			parentID:      currentNoticeMessageID,
			wantMutations: 1, wantPath: "/reply",
			wantBodySub: []string{`"attention_id":7`, `"revision":3`},
		},
		{
			// Ordinary topic-root semantics: the parent is not an attention
			// notice the Bridge delivered (progress card, root ping), so no
			// fence applies and the fresh reply dispatches.
			name: "unknown parent keeps ordinary dialogue", taskState: stateNeedsInput,
			attention: needsInputCurrent(), sender: testOther, text: "蓝色",
			parentID:      "om_unrelated_card",
			wantMutations: 1, wantPath: "/reply",
		},
		{
			// Delayed unquoted reply: time proves it predates the current
			// attention, so it cannot be that attention's answer.
			name: "unquoted reply older than the attention is consumed", taskState: stateNeedsInput,
			attention: needsInputCurrent(), sender: testOther, text: "蓝色", msgAt: staleMsgAt,
			wantMutations: 0, wantHintKey: staleHintKey,
		},
		{
			// Explicit /reply quoted to the stale notice fences exactly like
			// ordinary text: the quote names a different prompt.
			name: "explicit /reply quoting stale notice fences", taskState: stateNeedsInput,
			attention: needsInputCurrent(), sender: testOther, text: "/reply 蓝色",
			parentID: oldNoticeMessageID, oldNoticeKind: kindNeedsInput, oldNoticeID: fenceNoticeID,
			wantMutations: 0, wantHintKey: staleHintKey,
		},
		{
			// Legacy attention-root topic usability: ordinary replies to the
			// topic quote the ROOT (which is itself a superseded notice), and
			// that wire fact is indistinguishable from quoting the root
			// notice — so the quote fence never applies to ParentID == RootID
			// and the fresh topic reply still dispatches.
			name: "ordinary reply to a legacy attention root keeps dispatching", taskState: stateNeedsInput,
			attention: needsInputCurrent(), sender: testOther, text: "蓝色",
			parentID: "omroot_7", oldNoticeKind: kindNeedsInput, oldNoticeID: fenceNoticeID, oldNoticeAsRoot: true,
			wantMutations: 1, wantPath: "/reply",
		},
		{
			// The same topic with a provably older reply still fences — by
			// TIME, not by the root quote.
			name: "delayed reply on a legacy attention root fences by time", taskState: stateNeedsInput,
			attention: needsInputCurrent(), sender: testOther, text: "蓝色", msgAt: staleMsgAt,
			parentID: "omroot_7", oldNoticeKind: kindNeedsInput, oldNoticeID: fenceNoticeID, oldNoticeAsRoot: true,
			wantMutations: 0, wantHintKey: staleHintKey,
		},
		{
			// A quote of a NON-root superseded notice message is targeted and
			// fences even in a legacy-root topic.
			name: "non-root stale quote still fences", taskState: stateNeedsInput,
			attention: needsInputCurrent(), sender: testOther, text: "蓝色",
			parentID: oldNoticeMessageID, oldNoticeKind: kindNeedsInput, oldNoticeID: fenceNoticeID,
			wantMutations: 0, wantHintKey: staleHintKey,
		},
		{
			// Review takeover answers route through the same fence.
			name: "quoted stale takeover reply fences", taskState: stateNeedsInput,
			attention: testAttention(kindReviewTakeover, 7, 3), sender: testOther, text: "继续",
			parentID: oldNoticeMessageID, oldNoticeKind: kindNeedsInput, oldNoticeID: fenceNoticeID,
			wantMutations: 0, wantHintKey: staleHintKey,
		},
		{
			// A quoted approval names an older approval request; even a
			// fresh timestamp never lets it authorize the current one.
			name: "quoted stale approval fences before authorization", taskState: stateReadyMerge,
			attention: testAttention(kindReadyToMerge, 7, 3), sender: testApprover, text: "/approve",
			parentID: oldNoticeMessageID, oldNoticeKind: kindReadyToMerge, oldNoticeID: fenceNoticeID,
			wantMutations: 0, wantHintKey: staleHintKey,
		},
		{
			// Contrast: a delayed UNQUOTED approval keeps the existing
			// authorization gate and its own distinct notice.
			name: "unquoted delayed approval keeps stale-approval notice", taskState: stateReadyMerge,
			attention: testAttention(kindReadyToMerge, 7, 3), sender: testApprover, text: "/approve", msgAt: staleMsgAt,
			wantMutations: 0, wantHintKey: "hint:" + testIssue + ":stale-approval:",
		},
		{
			// Contrast: a fresh unquoted approval by an approver still
			// authorizes (existing gate chain untouched).
			name: "fresh unquoted approval still authorizes", taskState: stateReadyMerge,
			attention: testAttention(kindReadyToMerge, 7, 3), sender: testApprover, text: "/approve",
			wantMutations: 1, wantPath: "/actions/approve_merge",
		},
		{
			// A recovery command quoted to a superseded reconcile notice
			// never authorizes the current journal.
			name: "quoted stale reconcile command fences", taskState: stateReconcile,
			pendingEffect: "merge:abc123", attention: testAttention(kindReconcile, 11, 8),
			sender: testApprover, text: "/retry-merge",
			parentID: oldNoticeMessageID, oldNoticeKind: kindReconcile, oldNoticeID: fenceNoticeID,
			wantMutations: 0, wantHintKey: staleHintKey,
		},
		{
			// Contrast: the same command unquoted keeps dispatching through
			// the existing reconcile authorization chain.
			name: "unquoted reconcile command still dispatches", taskState: stateReconcile,
			pendingEffect: "merge:abc123", attention: testAttention(kindReconcile, 11, 8),
			sender: testApprover, text: "/retry-merge",
			wantMutations: 1, wantPath: "/actions/resolve_unmerged",
		},
	} {
		t.Run(tc.name, func(t *testing.T) { runInboundCase(t, tc) })
	}
}

// TestFenceReceiptReadFailurePropagates pins the failure path: an
// unavailable receipt lookup must not guess. The inbox keeps the row
// pending and the error propagates, so the message is retried instead of
// being dispatched or silently consumed.
func TestFenceReceiptReadFailurePropagates(t *testing.T) {
	current := testAttention(kindNeedsInput, 7, 3)
	tc := inboundCase{
		name: "receipt lookup failure propagates", taskState: stateNeedsInput,
		attention: current, sender: testOther, text: "蓝色",
		parentID: oldNoticeMessageID, oldNoticeKind: kindNeedsInput, oldNoticeID: fenceNoticeID,
		wantErr: true,
	}
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.roundTripperClient()
	seedTaskBinding(t, st)
	task := testTask(tc.taskState)
	daemon.setTask(task, current)
	seedAttentionNoticeReceipt(t, st, oldNoticeMessageID, kindNeedsInput, fenceNoticeID)
	// Close the store to force a database-level failure on the receipt
	// lookup; the fence must propagate it instead of treating the parent as
	// unknown or stale.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	msg := Message{
		Bot: testBot, ChatID: testChat,
		RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: tc.sender, Text: tc.text,
		CreatedAt: testMsgAt, ParentID: tc.parentID,
	}
	if _, err := svc.HandleMessage(t.Context(), msg); err == nil {
		t.Fatalf("expected the receipt lookup failure to propagate")
	}
}
