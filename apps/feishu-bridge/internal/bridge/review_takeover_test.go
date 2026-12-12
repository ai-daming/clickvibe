package bridge

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestReviewTakeoverBoundReply(t *testing.T) {
	const opinion = "PASS"
	for _, message := range []string{opinion, "/reply " + opinion} {
		t.Run(message, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateNeedsInput, testAttention(kindReviewTakeover, 7, 3))
			reads := onlyScopedTaskReads(t, svc, daemon)
			deliver(t, svc, testOther, message)
			deliver(t, svc, testOther, "/reply replacement")

			calls := daemon.recorded()
			key := store.ActionKey(testBot, testMsgID)
			if *reads != 1 || len(calls) != 1 || calls[0].Path != "/api/v1/tasks/t1/reply" || calls[0].Key != key {
				t.Fatalf("reads=%d, calls=%+v", *reads, calls)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(calls[0].Body), &body); err != nil {
				t.Fatal(err)
			}
			if len(body) != 4 || body["text"] != opinion || body["attention_id"] != float64(7) ||
				body["revision"] != float64(3) || body["reply_source"] != "feishu" {
				t.Fatalf("expected only bound Lead reply fields, got %#v", body)
			}
			raw, err := st.LoadAction(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			var plan actionPlan
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			if plan.AttentionKind != kindReviewTakeover || plan.SourceMessageID != testMsgID {
				t.Fatalf("saved plan is missing phase or source: %+v", plan)
			}
		})
	}
}

func TestReviewTakeoverStaleInbound(t *testing.T) {
	wrongTask := testAttention(kindReviewTakeover, 7, 3)
	wrongTask.TaskID = "other-task"
	for _, tc := range []struct {
		name      string
		attention *daemonclient.Attention
	}{
		{"closed", closedAttention(kindReviewTakeover, 7, 3)},
		{"bad ID", testAttention(kindReviewTakeover, 0, 3)},
		{"bad revision", testAttention(kindReviewTakeover, 7, 0)},
		{"wrong task", wrongTask},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateNeedsInput, tc.attention)
			deliver(t, svc, testOther, "/reply continue")
			if len(daemon.recorded()) != 0 {
				t.Fatal("stale attention caused a POST")
			}
			hint := outboxText(t, st, outboxKey("hint", testIssue, "stale-attention", testMsgID))
			if !strings.Contains(hint, "已过期") || len(guidanceCommandPattern.FindAllString(hint, -1)) != 0 {
				t.Fatalf("unexpected stale hint %q", hint)
			}
		})
	}
}

func TestReviewTakeoverQueuedDiscussion(t *testing.T) {
	for _, continuing := range []bool{false, true} {
		name := "no active conversation"
		if continuing {
			name = "retained conversation"
		}
		t.Run(name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateQueued, testAttention(kindReviewTakeover, 7, 3))
			daemon.leadConversation = continuing
			if continuing {
				onlyScopedTaskReads(t, svc, daemon)
			}
			deliver(t, svc, testOther, "Which evidence is missing?")
			calls := daemon.recorded()
			if !continuing {
				if len(calls) != 0 {
					t.Fatalf("inactive conversation produced writes: %+v", calls)
				}
				return
			}
			if len(calls) != 1 || calls[0].Path != "/api/v1/tasks/t1/reply" {
				t.Fatalf("expected one bound reply: %+v", calls)
			}
			raw, err := st.LoadAction(t.Context(), calls[0].Key)
			if err != nil {
				t.Fatal(err)
			}
			var plan actionPlan
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			if plan.AttentionKind != kindReviewTakeover || plan.ReplyKind != replyDiscussion {
				t.Fatalf("queued reply plan lost the takeover phase: %+v", plan)
			}
		})
	}
}

func TestReviewTakeoverNotifications(t *testing.T) {
	const secret = "synthetic-secret-for-review-takeover"
	attention := testAttention(kindReviewTakeover, 20, 4)
	attention.PromptText = "Reviewer provider refused\npassword=" + secret + " /approve " +
		strings.Repeat("原因", 180) + reviewTakeoverPromptSuffix
	task := testTask(stateNeedsInput)
	svc, st, daemon := boundRoutingHarness(t, stateNeedsInput, attention)
	client := svc.Owners[testRepo]
	binding, err := st.BindingByIssue(t.Context(), testIssue)
	if err != nil {
		t.Fatal(err)
	}
	route := testRoute("compact")
	node := &nodeState{client: client, taskIndex: map[string]taskRef{}}
	key := notifyKey(testIssue, kindReviewTakeover, "20")

	for _, stale := range []*daemonclient.Attention{
		testAttention(kindReviewTakeover, 19, 4),
		testAttention(kindReviewTakeover, 20, 3),
		closedAttention(kindReviewTakeover, 20, 4),
		{TaskID: "other-task", Kind: kindReviewTakeover, ID: 20, Revision: 4, Status: "open"},
	} {
		if err := svc.handleAttentionEvent(t.Context(), node, stale); err != nil {
			t.Fatal(err)
		}
	}
	if countKeys(t, st, key) != 0 {
		t.Fatal("stale events produced a notice")
	}
	if err := svc.handleAttentionEvent(t.Context(), node, attention); err != nil {
		t.Fatal(err)
	}
	if err := svc.notifyTaskEvent(t.Context(), route, binding, task, client, false); err != nil {
		t.Fatal(err)
	}
	if countKeys(t, st, key) != 1 {
		t.Fatalf("expected one notification across both event paths, got %v", pendingKeys(t, st))
	}
	item, ok, err := svc.externalRootOutbox(t.Context(), route, &task, client)
	if err != nil || !ok || item.Key != key {
		t.Fatalf("missing takeover notice for new topic: %q, %v, %v", item.Key, ok, err)
	}
	payload := decodePayload(t, item)
	card := payload.AttentionCard
	if card == nil || card.Phase != feishu.PhaseReviewWait {
		t.Fatalf("expected a review pause card, got %+v", card)
	}
	_, reason, _ := strings.Cut(card.Core, "\n\n")
	if strings.ContainsAny(reason, "\r\n") || utf8.RuneCountInString(reason) > recoveryCauseBudget+1 ||
		!strings.Contains(reason, "[REDACTED]") || !strings.HasSuffix(reason, "…") {
		t.Fatalf("unsafe or unbounded reason %q", reason)
	}
	for _, rendered := range []string{strings.TrimSuffix(payload.Text, "\n"+card.Link), card.Core + "\n" + card.Instructions} {
		if !strings.Contains(rendered, "等待人工接手") || !strings.Contains(rendered, "Reviewer provider refused") ||
			!strings.Contains(rendered, reviewTakeoverVerdictInstructions) || strings.Contains(rendered, secret) ||
			strings.Contains(rendered, "Submit an independent verdict") ||
			!slices.Equal(guidanceCommandPattern.FindAllString(rendered, -1), []string{"/reply"}) {
			t.Fatalf("unexpected notification %q", rendered)
		}
	}

	// A task that moved out of needs_input must not open a takeover topic.
	moved := testTask(stateReadyMerge)
	daemon.setTask(moved, attention)
	if _, ok, err := svc.externalRootOutbox(t.Context(), route, &moved, client); err != nil || ok {
		t.Fatalf("takeover became actionable outside needs_input: %v, %v", ok, err)
	}
}
