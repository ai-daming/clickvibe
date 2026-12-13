package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// withdrawalText is the one human reply that ends a partial delivery.
const withdrawalText = "取消部分交付"

// The Lead interprets the human's reply; the daemon binds that reading to
// the mailbox record of the reply delivered in the recording turn and to the
// evidence the Issue declares. A withdrawal would let the next merge close
// the Issue, so it stands on the human's exact words alone.
func TestPartialDeliveryDecisionBindsHumanReply(t *testing.T) {
	db, task, _, _ := newDetachedStore(t)
	ctx := t.Context()
	leadID := store.LeadActorID(task.ID)
	declared := []review.Requirement{
		{Kind: review.NamedCI, Name: "build"},
		{Kind: review.Manual, Name: "真实机构验收", Command: "./verify-real-tenant.sh"},
	}
	// record delivers reply, if any, to a fresh Lead turn and captures the
	// decision there; it also reports the ID of that turn.
	record := func(reply store.LeadReply, verdict leadResult, declared []review.Requirement) (*leadDeliveryDecision, int64, error) {
		var decision *leadDeliveryDecision
		var turnID int64
		err := db.Change(ctx, func(tx *store.Tx) error {
			if _, err := tx.Actor(task.ID, leadID); errors.Is(err, store.ErrNotFound) {
				actor := store.Actor{TaskID: task.ID, ID: leadID, Role: "lead", Label: "lead", State: store.ActorIdle}
				if err := tx.CreateActor(&actor); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
			turn := store.ActorTurn{TaskID: task.ID, ActorID: leadID, TriggerKind: "human_input"}
			if err := tx.StartActorTurn(&turn, nil); err != nil {
				return err
			}
			turnID = turn.ID
			if reply.Message != "" {
				payload, err := json.Marshal(reply)
				if err != nil {
					return err
				}
				input, err := tx.EnqueueActorMessage(store.ActorMessage{
					TaskID: task.ID, ToActorID: leadID, Kind: store.MailboxHumanReply, Payload: payload,
				})
				if err != nil {
					return err
				}
				if err := tx.DeliverLeadTurnInputs(turn, []int64{input.ID}); err != nil {
					return err
				}
			}
			verdict.turnID = turn.ID
			var captureErr error
			decision, captureErr = captureDeliveryDecision(tx, task, verdict, declared)
			if captureErr != nil {
				return captureErr
			}
			actor, err := tx.Actor(task.ID, leadID)
			if err != nil {
				return err
			}
			turn.Status, actor.State = store.TurnDone, store.ActorIdle
			return tx.FinishActorTurn(&turn, actor)
		})
		return decision, turnID, err
	}
	partial := leadResult{Status: "answer", Summary: "本轮部分交付", DeliveryDecision: deliveryPartial, DeferredEvidence: []string{" 真实机构验收 "}}
	complete := leadResult{Status: "answer", Summary: "撤回", DeliveryDecision: deliveryComplete}
	controlAPI := store.LeadReply{Message: "同意本轮部分交付，真实机构验收留到下一轮", Channel: hitl.ChannelControlAPI}
	withdrawal := store.LeadReply{Message: withdrawalText, Channel: hitl.ChannelControlAPI}

	// A delivery decision needs no exact words from the human, but it needs
	// a delivered human reply in the recording turn; the fix is a human
	// reply, not another verdict, so no shape is offered.
	for _, tc := range []struct {
		name  string
		reply store.LeadReply
	}{
		{"no human reply in the turn", store.LeadReply{}},
		{"reply from a non-human channel", store.LeadReply{Message: "同意本轮部分交付", Channel: "worker"}},
	} {
		for _, verdict := range []leadResult{partial, complete} {
			decision, _, err := record(tc.reply, verdict, declared)
			var rejected *leadDeliveryRejectionError
			if !errors.As(err, &rejected) || decision != nil || !errors.Is(err, errNoBoundHumanReply) ||
				!strings.Contains(err.Error(), "a delivery decision requires a delivered human reply bound to the Lead turn") ||
				strings.Contains(rejected.nudge(), "Return one JSON object") {
				t.Fatalf("%s (%s): decision=%+v err=%v", tc.name, verdict.DeliveryDecision, decision, err)
			}
		}
	}
	for _, channel := range []string{hitl.ChannelControlAPI, hitl.ChannelGitHubComment} {
		controlAPI.Channel = channel
		decision, turnID, err := record(controlAPI, partial, declared)
		if err != nil || decision == nil || !decision.Partial || decision.InputID == 0 || decision.Repo != task.Repo ||
			decision.Issue != task.IssueNumber || decision.TurnID != turnID || strings.Join(decision.Deferred, "|") != "真实机构验收" {
			t.Fatalf("agreed decision (%s) = %+v, turn %d, %v", channel, decision, turnID, err)
		}
	}
	undeclared := leadResult{Status: "answer", DeliveryDecision: deliveryPartial, DeferredEvidence: []string{"真实机构 验收"}}
	_, _, err := record(controlAPI, undeclared, declared)
	var rejected *leadDeliveryRejectionError
	if !errors.As(err, &rejected) ||
		!strings.Contains(err.Error(), "deferred_evidence must name evidence the Issue declares (真实机构 验收 is not declared)") ||
		rejected.shape != leadShapeAnswerPartial {
		t.Fatalf("undeclared evidence name = %v", err)
	}
	// A controller that could not read the Issue cannot check the names: a
	// name nothing declares then suspends nothing at the review gate.
	if decision, _, err := record(controlAPI, undeclared, nil); err != nil || decision == nil ||
		len(decision.Deferred) != 1 || decision.Deferred[0] != "真实机构 验收" {
		t.Fatalf("unknown declarations = %+v, %v", decision, err)
	}

	// The withdrawal lets the next merge close the Issue: any reply but the
	// exact one is refused, and no verdict shape can repair it.
	for _, tc := range []struct {
		name, message string
	}{
		{"an unrelated reply", "顺便把文档也更新一下"},
		{"a reply about the partial delivery", "先不用部分交付了，把剩下的也做完"},
		{"the words with a trailing full stop", withdrawalText + "。"},
		{"the words with a leading space", " " + withdrawalText},
	} {
		withdrawal.Message = tc.message
		decision, _, err := record(withdrawal, complete, declared)
		if !errors.As(err, &rejected) || decision != nil || rejected.shape != "" ||
			!strings.Contains(err.Error(), "withdrawing a partial delivery lets the next merge close the source Issue, "+
				"so it requires the human's reply bound to this turn to be exactly 取消部分交付") ||
			strings.Contains(rejected.nudge(), "Return one JSON object") {
			t.Fatalf("%s: decision=%+v err=%v", tc.name, decision, err)
		}
	}
	withdrawal.Message = withdrawalText
	decision, turnID, err := record(withdrawal, complete, declared)
	if err != nil || decision == nil || decision.Partial || decision.InputID == 0 || decision.TurnID != turnID ||
		decision.Deferred != nil {
		t.Fatalf("withdrawal = %+v, turn %d, %v", decision, turnID, err)
	}

	// The record names the turn that carried the human's reply, not a later
	// turn that merely wrote the decision down.
	row := store.Task{}
	recordDeliveryDecision(&row, &leadDeliveryDecision{Partial: true, TurnID: 11, Deferred: []string{"真实机构验收"}})
	if row.PartialDelivery == nil || row.PartialDelivery.TurnID != 11 || len(row.PartialDelivery.Deferred) != 1 ||
		row.PartialDelivery.Deferred[0] != "真实机构验收" || row.PartialDelivery.Remaining != "" {
		t.Fatalf("the agreement was not installed on the task: %+v", row.PartialDelivery)
	}
	recordDeliveryDecision(&row, &leadDeliveryDecision{})
	if row.PartialDelivery != nil {
		t.Fatalf("the withdrawal left the record on the task: %+v", row.PartialDelivery)
	}
}

// The reply a refused recording attempt consumed is available to the turn its
// own nudge starts. That turn spends the slot: when it does not restate the
// recording, a decision can from then on be recorded on a new human reply only.
func TestTaskControllerDeliveryRetryOnlyFollowsTheRejectedTurn(t *testing.T) {
	h := newControllerHarness(t, 0, partialController)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, driver := h.startWorker(t, "verify", "a.txt")
	lead.finish(t, `{"status":"needs_input","question":"本轮是否按部分交付？"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	h.apply(t, "reply", "同意本轮部分交付")
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "同意本轮部分交付") {
		t.Fatalf("reply did not reach the turn: %.60s", prompt)
	}
	h.awaitLeadMailboxEmpty(t)

	// The first attempt names evidence the Issue does not declare.
	lead.finish(t, `{"status":"answer","summary":"记录决定","delivery_decision":"partial","deferred_evidence":["真实机构 验收"]}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
		"deferred_evidence must name evidence the Issue declares (真实机构 验收 is not declared)") {
		t.Fatalf("the rejected attempt was not explained to the Lead: %.200s", prompt)
	}
	// Its nudge turn may retry, but this Lead spends that turn otherwise.
	lead.finish(t, `{"status":"answer","summary":"先核对声明的名字","continue_work":true}`)
	driver.finish(t, "worker done")
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "worker_finished") {
		t.Fatalf("wake missing the worker event: %.60s", prompt)
	}
	// The wake turn carries no human reply: nothing can be recorded now.
	lead.finish(t, `{"status":"answer","summary":"补记决定","delivery_decision":"partial"}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
		"a delivery decision requires a delivered human reply bound to the Lead turn") {
		t.Fatalf("a turn after the spent retry recorded a decision against an old reply: %.200s", prompt)
	}
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.PartialDelivery != nil {
		t.Fatalf("a decision was recorded without a reply bound to the turn: %+v (%v)", task.PartialDelivery, err)
	}
	lead.finish(t, `{"status":"done","summary":"继续按普通交付"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("recovery after the refused decision: %+v", exit)
	}
}

// recordPartialDelivery puts an agreement on the task before its controller
// starts: on the row and in the controller's copy of it.
func recordPartialDelivery(t *testing.T, h *controllerHarness) {
	t.Helper()
	record := &store.TaskPartialDelivery{TurnID: 1}
	h.task.PartialDelivery = record
	h.c.task.PartialDelivery = record
	if _, err := h.db.UpdateTask(h.ctx, h.task.ID, h.task.State, func(task *store.Task) error {
		task.PartialDelivery = record
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func recentLeadTurns(t *testing.T, h *controllerHarness) []store.ActorTurn {
	t.Helper()
	var turns []store.ActorTurn
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		var err error
		turns, err = tx.RecentActorTurns(h.task.ID, store.LeadActorID(h.task.ID))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return turns
}

// partialController wires what recording a delivery needs in a controller
// test: the Issue's declarations, the answer route and a readable candidate.
func partialController(h *controllerHarness) {
	h.c.config.DeclaredEvidence = review.Requirements(partialTaskBody)
	h.c.config.Answer = func(tx *store.Tx, verdict leadResult) error {
		return (&Engine{}).routeLeadAnswer(tx, h.task, verdict)
	}
	h.c.config.LeadClosingCommits = func(context.Context, string, int) ([]string, error) { return nil, nil }
}

const partialDone = `{"status":"done","summary":"Delivered","partial_delivery":{"remaining":"- [ ] 真实机构验收"}}`

// awaitPartialRecord waits until the task row carries a recorded decision.
func (h *controllerHarness) awaitPartialRecord(t *testing.T) *store.TaskPartialDelivery {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		task, err := h.db.Task(h.ctx, h.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if task.PartialDelivery != nil {
			return task.PartialDelivery
		}
		if time.Now().After(deadline) {
			t.Fatal("the delivery decision was not recorded")
		}
	}
}

const (
	recordingAttempt = `{"status":"answer","summary":"记录决定","delivery_decision":"partial","deferred_evidence":["真实机构验收"],"continue_work":true}`
	partialTaskBody  = "## Verification\n- Manual: 真实机构验收 | ./verify.sh\n"
)

// askForPartialDelivery drives the Lead to a needs_input wait and delivers
// the human's agreement; it returns the Worker that keeps the controller
// alive across the wait, and returns the turn that consumed the reply.
func askForPartialDelivery(t *testing.T, h *controllerHarness, lead *mockSession) int64 {
	t.Helper()
	lead.finish(t, `{"status":"needs_input","question":"本轮是否按部分交付？"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	h.apply(t, "reply", "同意本轮部分交付")
	nextValue(t, h.ctx, lead.initial)
	h.awaitLeadMailboxEmpty(t)
	turns := recentLeadTurns(t, h)
	if len(turns) == 0 || turns[0].TriggerKind != "human_input" || turns[0].Status != store.TurnRunning {
		t.Fatalf("expected the turn that consumed the reply: %+v", turns)
	}
	return turns[0].ID
}

// The corrected recording in the retry turn is bound to the reply of the
// turn before it, and the record names that turn: the one the human wrote in.
func TestTaskControllerDeliveryRetryRecordsTheReplyTurn(t *testing.T) {
	h := newControllerHarness(t, 0, partialController)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, driver := h.startWorker(t, "verify", "a.txt")
	replyTurn := askForPartialDelivery(t, h, lead)

	lead.finish(t, `{"status":"answer","summary":"记录决定","delivery_decision":"partial","deferred_evidence":["真实机构 验收"]}`)
	nextValue(t, h.ctx, lead.initial)
	turns := recentLeadTurns(t, h)
	if len(turns) != 2 || turns[0].Status != store.TurnRunning || turns[1].ID != replyTurn {
		t.Fatalf("expected the nudge turn over the reply turn: %+v", turns)
	}
	recordingTurn := turns[0].ID
	lead.finish(t, recordingAttempt)
	record := h.awaitPartialRecord(t)
	if !reflect.DeepEqual(record, &store.TaskPartialDelivery{TurnID: replyTurn, Deferred: []string{"真实机构验收"}}) {
		t.Fatalf("recorded decision = %+v, want the reply turn %d", record, replyTurn)
	}
	// The Worker's event wakes the next turn, whose reminder names the turn
	// the human wrote in.
	driver.finish(t, "worker done")
	prompt := nextValue(t, h.ctx, lead.initial)
	for _, want := range []string{
		"worker_finished",
		fmt.Sprintf("A partial delivery is in effect: the human agreed in Lead turn %d.", replyTurn),
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("the Lead context is missing %q: %.500s", want, prompt)
		}
	}
	if strings.Contains(prompt, fmt.Sprintf("the human agreed in Lead turn %d.", recordingTurn)) {
		t.Fatalf("the reminder named the turn that wrote the decision down, not the reply: %.500s", prompt)
	}
	lead.finish(t, partialDone)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("the done after the recorded decision: %+v", exit)
	}
}

// A retry that is rejected again keeps the reply offered: nothing has
// recorded the decision yet, so the turn after the rejected retry may still
// restate it, within the usual limit on consecutive refusals.
func TestTaskControllerDeliveryRetrySurvivesARejectedRetry(t *testing.T) {
	h := newControllerHarness(t, 0, partialController)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, driver := h.startWorker(t, "verify", "a.txt")
	replyTurn := askForPartialDelivery(t, h, lead)
	const undeclared = `{"status":"answer","summary":"记录决定","delivery_decision":"partial","deferred_evidence":["真实机构 验收"],"continue_work":true}`
	lead.finish(t, undeclared)
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, undeclared)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
		"deferred_evidence must name evidence the Issue declares (真实机构 验收 is not declared)") {
		t.Fatalf("the rejected retry was not explained to the Lead: %.300s", prompt)
	}
	lead.finish(t, recordingAttempt)
	record := h.awaitPartialRecord(t)
	if !reflect.DeepEqual(record, &store.TaskPartialDelivery{TurnID: replyTurn, Deferred: []string{"真实机构验收"}}) {
		t.Fatalf("recorded decision = %+v, want the reply turn %d", record, replyTurn)
	}
	driver.finish(t, "worker done")
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, partialDone)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("the done after the recorded decision: %+v", exit)
	}
}

// One answer may carry a recording and a GitHub authorization. The
// authorization is checked first, so when it is refused the recording is left
// unprocessed as well: the reply stays available, and the Lead is told that
// the next turn may record the decision on its own.
func TestTaskControllerRefusedGitHubAuthorizationKeepsTheReplyForRecording(t *testing.T) {
	h := newControllerHarness(t, 0, partialController)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, driver := h.startWorker(t, "verify", "a.txt")
	replyTurn := askForPartialDelivery(t, h, lead)

	// No pull request exists yet, so a PR-title authorization has no target.
	lead.finish(t, `{"status":"answer","summary":"记录决定并请求授权","delivery_decision":"partial",`+
		`"deferred_evidence":["真实机构验收"],"github_authorization":["pr_title"],"continue_work":true}`)
	prompt := nextValue(t, h.ctx, lead.initial)
	for _, want := range []string{
		"GitHub metadata delivery was rejected.",
		"The delivery_decision on the same answer was not recorded either: the next turn may record it alone against the same human reply.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("the Lead context is missing %q: %.600s", want, prompt)
		}
	}
	if task, err := h.db.Task(h.ctx, h.task.ID); err != nil || task.PartialDelivery != nil {
		t.Fatalf("a recording was accepted together with a refused authorization: %+v (%v)", task.PartialDelivery, err)
	}
	// The turn after it carries no reply of its own and restates only the recording.
	lead.finish(t, recordingAttempt)
	record := h.awaitPartialRecord(t)
	if !reflect.DeepEqual(record, &store.TaskPartialDelivery{TurnID: replyTurn, Deferred: []string{"真实机构验收"}}) {
		t.Fatalf("recorded decision = %+v, want the reply turn %d", record, replyTurn)
	}
	driver.finish(t, "worker done")
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, partialDone)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("the done after the recorded decision: %+v", exit)
	}
}

// A newer human reply supersedes the older one. When the input that
// supersedes a recording is itself a human reply, the turn that reply starts
// owns the restatement: the recording binds to the newer reply, never to the
// one the superseded turn consumed.
func TestTaskControllerSupersedingHumanReplyOwnsTheRestatement(t *testing.T) {
	h := newControllerHarness(t, 0, partialController)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, driver := h.startWorker(t, "verify", "a.txt")
	replyTurn := askForPartialDelivery(t, h, lead)

	// A second human reply arrives while the Lead is answering the first.
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()
	h.apply(t, "reply", "同意部分交付，真实机构验收也照常做")
	lead.finish(t, recordingAttempt)
	wake := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(wake, "真实机构验收也照常做") || strings.Contains(wake, "A partial delivery is in effect") {
		t.Fatalf("the superseded recording was not woken by the newer reply: %.500s", wake)
	}
	if task, err := h.db.Task(h.ctx, h.task.ID); err != nil || task.PartialDelivery != nil {
		t.Fatalf("a superseded verdict was processed: %+v (%v)", task.PartialDelivery, err)
	}
	turns := recentLeadTurns(t, h)
	if len(turns) != 2 || turns[0].Status != store.TurnRunning || turns[0].TriggerKind != "human_input" ||
		turns[1].ID != replyTurn {
		t.Fatalf("expected the turn of the newer reply over the first reply turn: %+v", turns)
	}
	newerTurn := turns[0].ID

	// The Lead follows the newer reply: nothing is deferred.
	lead.finish(t, `{"status":"answer","summary":"记录决定","delivery_decision":"partial","continue_work":true}`)
	record := h.awaitPartialRecord(t)
	if !reflect.DeepEqual(record, &store.TaskPartialDelivery{TurnID: newerTurn}) {
		t.Fatalf("restated decision = %+v, want the turn of the newer reply %d (the older reply was turn %d)",
			record, newerTurn, replyTurn)
	}
	driver.finish(t, "worker done")
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, partialDone)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("the done after the restated decision: %+v", exit)
	}
}

// The same holds for a withdrawal. When the input that supersedes it is a
// newer human reply, the exact words are read from that newer reply: the
// superseded reply's words cannot withdraw the agreement.
func TestTaskControllerSupersedingHumanReplyOwnsTheWithdrawal(t *testing.T) {
	h := newControllerHarness(t, 0, func(h *controllerHarness) {
		recordPartialDelivery(t, h)
		partialController(h)
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	// The Worker keeps the controller alive across the needs_input wait.
	_, driver := h.startWorker(t, "verify", "a.txt")

	// The human asks to withdraw with the exact words, then thinks better of
	// it while the Lead is answering.
	lead.finish(t, `{"status":"needs_input","question":"是否撤回部分交付？"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	h.apply(t, "reply", withdrawalText)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, withdrawalText) {
		t.Fatalf("the withdrawal did not reach the turn: %.60s", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	withdrawalTurn := recentLeadTurns(t, h)[0].ID
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()
	h.apply(t, "reply", "先不撤回了")
	lead.finish(t, `{"status":"answer","summary":"撤回决定","delivery_decision":"complete","continue_work":true}`)
	wake := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(wake, "先不撤回了") {
		t.Fatalf("the superseded withdrawal was not woken by the newer reply: %.500s", wake)
	}
	if task, err := h.db.Task(h.ctx, h.task.ID); err != nil || task.PartialDelivery == nil {
		t.Fatalf("a superseded withdrawal was processed: %+v (%v)", task.PartialDelivery, err)
	}
	// RecentActorTurns reports the two latest turns: the newer reply's turn
	// must be running over the withdrawal turn.
	turns := recentLeadTurns(t, h)
	if len(turns) != 2 || turns[0].ID == withdrawalTurn || turns[0].Status != store.TurnRunning ||
		turns[0].TriggerKind != "human_input" || turns[1].ID != withdrawalTurn {
		t.Fatalf("expected the turn of the newer reply over the withdrawal turn %d: %+v", withdrawalTurn, turns)
	}
	// The turn of the newer reply carries no withdrawal words.
	lead.finish(t, `{"status":"answer","summary":"撤回决定","delivery_decision":"complete","continue_work":true}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
		"withdrawing a partial delivery lets the next merge close the source Issue, "+
			"so it requires the human's reply bound to this turn to be exactly 取消部分交付") {
		t.Fatalf("a withdrawal was recorded against words a newer reply had superseded: %.500s", prompt)
	}
	if task, err := h.db.Task(h.ctx, h.task.ID); err != nil || !reflect.DeepEqual(task.PartialDelivery,
		&store.TaskPartialDelivery{TurnID: 1}) {
		t.Fatalf("the agreement did not survive the superseded withdrawal: %+v (%v)", task.PartialDelivery, err)
	}
	// The refusal's nudge turn ends without a decision; the Worker's result
	// then wakes a turn that delivers under the agreement still in effect.
	lead.finish(t, `{"status":"answer","summary":"保持部分交付","continue_work":true}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	driver.finish(t, "worker done")
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "worker_finished") ||
		!strings.Contains(prompt, "A partial delivery is in effect") {
		t.Fatalf("the wake after the refused withdrawal lost the worker event or the reminder: %.500s", prompt)
	}
	lead.finish(t, partialDone)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("the done after the refused withdrawal: %+v", exit)
	}
}

// A verdict that races new input is superseded: it is never processed and
// the input starts the next turn. A recording attempt met that way is not
// lost — the turn the input starts may restate it against the same reply —
// and no later turn may.
func TestTaskControllerSupersededRecordingIsRestatedAgainstTheReply(t *testing.T) {
	for _, tc := range []struct {
		name     string
		restates bool
		// plain supersedes a verdict that carried no recording at all.
		plain bool
	}{
		{name: "the woken turn restates the recording", restates: true},
		{name: "the woken turn spends the slot otherwise"},
		{name: "a superseded verdict without a recording passes no slot", plain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControllerHarness(t, 0, partialController)
			lead := nextValue(t, h.ctx, h.lead)
			nextValue(t, h.ctx, lead.initial)
			_, driver := h.startWorker(t, "verify", "a.txt")
			replyTurn := askForPartialDelivery(t, h, lead)

			// A Worker result that cannot enter the running turn stays
			// pending, so the recording below is superseded.
			lead.mu.Lock()
			lead.blockSteer = true
			lead.mu.Unlock()
			driver.finish(t, "worker done")
			nextValue(t, h.ctx, lead.rejected)
			if tc.plain {
				lead.finish(t, `{"status":"answer","summary":"先看看 Worker 的结果","continue_work":true}`)
			} else {
				lead.finish(t, recordingAttempt)
			}
			wake := nextValue(t, h.ctx, lead.initial)
			if !strings.Contains(wake, "worker_finished") || strings.Contains(wake, "A partial delivery is in effect") {
				t.Fatalf("the superseded recording was not woken by the Worker result: %.500s", wake)
			}
			if task, err := h.db.Task(h.ctx, h.task.ID); err != nil || task.PartialDelivery != nil {
				t.Fatalf("a superseded verdict was processed: %+v (%v)", task.PartialDelivery, err)
			}

			// The woken turn carries no reply of its own.
			if tc.plain {
				lead.finish(t, recordingAttempt)
				if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
					"a delivery decision requires a delivered human reply bound to the Lead turn") {
					t.Fatalf("a verdict without a recording handed its reply to a later turn: %.400s", prompt)
				}
				if task, err := h.db.Task(h.ctx, h.task.ID); err != nil || task.PartialDelivery != nil {
					t.Fatalf("a decision was recorded against a reply no recording consumed: %+v (%v)", task.PartialDelivery, err)
				}
				lead.finish(t, `{"status":"done","summary":"继续按普通交付"}`)
				if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
					t.Fatalf("recovery after the refused decision: %+v", exit)
				}
				return
			}
			if !tc.restates {
				lead.finish(t, `{"status":"answer","summary":"先看看 Worker 的结果","continue_work":true}`)
				nextValue(t, h.ctx, lead.initial)
				lead.finish(t, recordingAttempt)
				if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
					"a delivery decision requires a delivered human reply bound to the Lead turn") {
					t.Fatalf("a turn after the spent slot recorded a decision against an old reply: %.400s", prompt)
				}
				if task, err := h.db.Task(h.ctx, h.task.ID); err != nil || task.PartialDelivery != nil {
					t.Fatalf("a decision was recorded without the restating turn: %+v (%v)", task.PartialDelivery, err)
				}
				lead.finish(t, `{"status":"done","summary":"继续按普通交付"}`)
				if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
					t.Fatalf("recovery after the superseded decision: %+v", exit)
				}
				return
			}
			lead.finish(t, recordingAttempt)
			prompt := nextValue(t, h.ctx, lead.initial)
			// The turn before the confirmation nudge is the one that recorded.
			recordingTurn := recentLeadTurns(t, h)[1].ID
			for _, want := range []string{
				fmt.Sprintf("The human's partial-delivery decision was recorded in turn %d.", recordingTurn),
				fmt.Sprintf("A partial delivery is in effect: the human agreed in Lead turn %d.", replyTurn),
			} {
				if !strings.Contains(prompt, want) {
					t.Fatalf("the Lead context is missing %q: %.500s", want, prompt)
				}
			}
			record := h.awaitPartialRecord(t)
			if !reflect.DeepEqual(record, &store.TaskPartialDelivery{TurnID: replyTurn, Deferred: []string{"真实机构验收"}}) {
				t.Fatalf("restated decision = %+v, want the reply turn %d", record, replyTurn)
			}
			lead.finish(t, partialDone)
			if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
				t.Fatalf("the done after the restated decision: %+v", exit)
			}
		})
	}
}

// Under a recorded agreement a done verdict is refused, and told why, while
// it lacks the declaration and again while the candidate carries a commit
// that would close the source Issue; the clean verdict is then accepted.
func TestTaskControllerPartialDoneChecksDeclarationAndCommits(t *testing.T) {
	var commits []string
	h := newControllerHarness(t, 0, func(h *controllerHarness) {
		recordPartialDelivery(t, h)
		h.c.config.LeadClosingCommits = func(_ context.Context, base string, issueNumber int) ([]string, error) {
			if base != "lead-base" || issueNumber != 1 {
				return nil, fmt.Errorf("asked for the commits over %q of issue %d", base, issueNumber)
			}
			return commits, nil
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)

	lead.finish(t, `{"status":"done","summary":"Delivered"}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
		"the human agreed in turn 1 to a partial delivery; declare the acceptance work that remains") {
		t.Fatalf("the missing declaration was not explained to the Lead: %.400s", prompt)
	}
	// The Lead cannot repair the history with another verdict shape: the
	// nudge asks for reworded commits, or for the human when they are
	// already published.
	commits = []string{"1a2b3c4", "0d1f2e3"}
	lead.finish(t, partialDone)
	// The Lead cannot repair the history with another verdict shape: the
	// nudge asks for reworded commits, and for a published history it names
	// the choice that is the human's to make.
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
		"The delivery declaration was rejected: commit 1a2b3c4, 0d1f2e3 carries a closing keyword for the source Issue #1, "+
			"and a partial delivery leaves it open; reword the unpublished commit messages to refer to #1 without one and report done again. "+
			"The daemon never rewrites a published history: when such a commit is already published, raise needs_input and put "+
			"the choice to the human, who can reply exactly 取消部分交付 so this round is delivered as a whole and its merge "+
			"closes the Issue, or decide how the published history is reworded") ||
		strings.Contains(prompt, "Return one JSON object") {
		t.Fatalf("a candidate that would close the source Issue was not refused: %.600s", prompt)
	}
	commits = nil
	lead.finish(t, partialDone)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" ||
		exit.outcome.Verdict.PartialDelivery == nil {
		t.Fatalf("the reworded candidate was not accepted: %+v", exit)
	}
}

// A partial delivery is never published unread: when the candidate's
// history cannot be read the done verdict is refused with its cause, and
// the third refusal in a row pauses the Lead with that cause.
func TestTaskControllerPartialDoneIsRefusedWhileTheHistoryIsUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name, cause string
		wire        bool
	}{
		{"no way to read the history", errLeadCandidateUnavailable.Error(), false},
		{"a failing read", "exit status 128", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newControllerHarness(t, 0, func(h *controllerHarness) {
				recordPartialDelivery(t, h)
				if tc.wire {
					h.c.config.LeadClosingCommits = func(context.Context, string, int) ([]string, error) {
						return nil, errors.New("exit status 128")
					}
				}
			})
			lead := nextValue(t, h.ctx, h.lead)
			nextValue(t, h.ctx, lead.initial)
			for refused := 0; refused < 2; refused++ {
				lead.finish(t, partialDone)
				if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt,
					"The done verdict was not accepted: the candidate's commits could not be checked against the recorded partial delivery.") {
					t.Fatalf("an unreadable candidate was not explained to the Lead: %.400s", prompt)
				}
			}
			lead.finish(t, partialDone)
			exit := nextValue(t, h.ctx, h.exit)
			if exit.err == nil || exit.outcome.Verdict.Status != "" || !strings.Contains(exit.err.Error(),
				"inspect the commits of a partial delivery: "+tc.cause) {
				t.Fatalf("the unreadable candidate was published or paused without its cause: %+v", exit)
			}
			task, err := h.db.Task(h.ctx, h.task.ID)
			if err != nil || task.PartialDelivery == nil || task.PartialDelivery.Remaining != "" {
				t.Fatalf("a refused verdict wrote the remainder: %+v (%v)", task.PartialDelivery, err)
			}
		})
	}
}
