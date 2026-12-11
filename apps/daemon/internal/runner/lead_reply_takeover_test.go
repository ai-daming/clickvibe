package runner

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// seedNeedsInputTask parks a task in needs_input with one open ordinary
// question, then applies a human reply the way hitl does: the ask stays open,
// the task resumes to Running, and the reply is delivered to the Lead mailbox
// with the originating phase and the linked ask. It returns the task snapshot
// after delivery and the linked attention ID.
func seedNeedsInputTask(t *testing.T, db *store.Store) (store.Task, int64) {
	t.Helper()
	var task store.Task
	if db == nil {
		db = openRunnerStore(t)
	}
	var err error
	task, err = claimRunnerTask(t, db)
	if err != nil {
		t.Fatal(err)
	}
	var attentionID int64
	err = db.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState = store.NeedsInput, store.Running
		if err := tx.SaveLeadWait(&current); err != nil {
			return err
		}
		if err := tx.NewAttention(current, store.NeedsInput, "请补充一个需要修复的场景，以及实际结果和预期结果"); err != nil {
			return err
		}
		attention, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		attentionID = attention.ID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := deliverDialogueReply(t, db, task.ID, attentionID, store.NeedsInput, "请自行核对并补充验证证据"); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return current, attentionID
}

// claimRunnerTask commits a fresh discovery row and claims it.
func claimRunnerTask(t *testing.T, db *store.Store) (store.Task, error) {
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(t.Context(), "r", now); err != nil {
		return store.Task{}, err
	}
	if err := db.CommitDiscovery(t.Context(), "r", now, []store.Task{{Repo: "r", IssueKey: "r#1", IssueNumber: 1, State: store.Queued, CreatedAt: now}}, nil); err != nil {
		return store.Task{}, err
	}
	task, ok, err := db.Claim(t.Context(), 1, []string{"r"})
	if err != nil || !ok {
		return store.Task{}, errors.New("runner test fixture: task claim failed")
	}
	if err := seedLeadActor(db, task.ID); err != nil {
		return store.Task{}, err
	}
	return task, nil
}

// deliverDialogueReply records the human reply against the linked ask and
// delivers it to the Lead mailbox, keeping the ask open like hitl.Apply.
func deliverDialogueReply(t *testing.T, db *store.Store, taskID string, attentionID int64, phase string, text string) error {
	t.Helper()
	return db.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(taskID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState = store.Running, ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		payload, err := json.Marshal(store.LeadReply{
			Message: text, Phase: phase, ResumePhase: store.Running, AttentionID: &attentionID,
		})
		if err != nil {
			return err
		}
		message, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: taskID, ToActorID: store.LeadActorID(taskID), Kind: store.MailboxHumanReply, Payload: payload,
		})
		if err != nil {
			return err
		}
		return tx.MarkActorMessagesDelivered(taskID, store.LeadActorID(taskID), []int64{message.ID})
	})
}

// attentionByID reads an attention row regardless of its status.
func attentionByID(t *testing.T, db *store.Store, taskID string, id int64) store.Attention {
	t.Helper()
	var attention store.Attention
	err := db.Change(t.Context(), func(tx *store.Tx) error {
		var err error
		attention, err = tx.Attention(taskID, id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return attention
}

// seedMergeApprovalAsk prepares a ready_to_merge dialogue origin: an open
// protected-paths approval ask resumed by a delivered human reply.
func seedMergeApprovalAsk(t *testing.T, db *store.Store) (store.Task, int64) {
	t.Helper()
	if db == nil {
		db = openRunnerStore(t)
	}
	task, err := claimRunnerTask(t, db)
	if err != nil {
		t.Fatal(err)
	}
	var attentionID int64
	err = db.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ReviewedSHA = store.ReadyToMerge, "fedcba"
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if err := tx.NewProtectedPathsAttention(current, "确认合并？", []string{"internal/secret.go"}); err != nil {
			return err
		}
		attention, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		attentionID = attention.ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState = store.Running, ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		payload, err := json.Marshal(store.LeadReply{Message: "为什么需要保护这些路径？", Phase: store.ReadyToMerge, AttentionID: &attentionID})
		if err != nil {
			return err
		}
		message, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: store.LeadActorID(task.ID), Kind: store.MailboxHumanReply, Payload: payload,
		})
		if err != nil {
			return err
		}
		return tx.MarkActorMessagesDelivered(task.ID, store.LeadActorID(task.ID), []int64{message.ID})
	}); err != nil {
		t.Fatal(err)
	}
	task, err = db.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return task, attentionID
}

// seedReviewTakeoverAsk prepares a review takeover dialogue origin: an open
// independent-review ask resumed by a delivered human reply.
func seedReviewTakeoverAsk(t *testing.T, db *store.Store) (store.Task, int64) {
	t.Helper()
	if db == nil {
		db = openRunnerStore(t)
	}
	task, err := claimRunnerTask(t, db)
	if err != nil {
		t.Fatal(err)
	}
	var attentionID int64
	err = db.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState, current.PRNumber = store.NeedsInput, store.Reviewing, 42
		if err := tx.SaveLeadWait(&current); err != nil {
			return err
		}
		if err := tx.NewReviewTakeover(current, store.ReviewTakeover{
			ReviewBinding: store.ReviewBinding{PRNumber: 42, CandidateSHA: "cand", BaseSHA: "base", BaseBranch: "dev", IssueDigest: "digest"},
			RunID:         1, Reason: "自动审查没有结论",
		}); err != nil {
			return err
		}
		attention, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		attentionID = attention.ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := deliverDialogueReply(t, db, task.ID, attentionID, store.NeedsInput, "审查的事你先推进"); err != nil {
		t.Fatal(err)
	}
	task, err = db.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return task, attentionID
}

// TestLeadReplyTakeOverRetiresAskWhileWorkerRuns reproduces the #430 order at
// the durable processing boundary: the Lead asked for a concrete scenario, the
// user delegated the check back to the Lead, the Lead took over with a
// verification Worker running, and the answer verdict must retire the stale
// ask instead of restoring needs_input. A worker finishing and waking the Lead
// keeps the task in Running through to the done verdict.
func TestLeadReplyTakeOverRetiresAskWhileWorkerRuns(t *testing.T) {
	var h *controllerHarness
	h = newControllerHarness(t, 0, func(h *controllerHarness) {
		h.c.config.Answer = func(tx *store.Tx, verdict leadResult) error {
			return (&Engine{}).routeLeadAnswer(tx, h.task, verdict)
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	// Dispatch evidence exists, but it alone must not consume the ask: the
	// consumption below comes from the explicit take_over conclusion.
	_, driver := h.startWorker(t, "verify", "repro_test.go")
	lead.finish(t, `{"status":"needs_input","question":"请补充一个需要修复的场景，以及实际结果和预期结果","options":["直接回复场景"]}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.NeedsInput {
		t.Fatalf("needs_input ask not parked: %+v (%v)", task, err)
	}
	ask, err := h.db.OpenAttention(h.ctx, h.task.ID)
	if err != nil || !strings.Contains(ask.Prompt, "需要修复的场景") {
		t.Fatalf("missing open ask: %+v (%v)", ask, err)
	}
	// The user delegates the check back to the Lead.
	h.apply(t, "reply", "请自行核对并补充验证证据")
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "请自行核对并补充验证证据") {
		t.Fatalf("delegating reply did not reach the Lead: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	turn := h.lastTurn(t, store.LeadActorID(h.task.ID))
	lead.finish(t, `{"status":"answer","summary":"已接手补充验证，正在安排复现","take_over":true}`)
	// The answer turn commits atomically; the idle actor marks the boundary.
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	// The stale ask is retired and the task keeps processing durably.
	current, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || current.State != store.Running {
		t.Fatalf("take_over did not keep the task running: %+v (%v)", current, err)
	}
	if _, err := h.db.OpenAttention(h.ctx, h.task.ID); err == nil {
		t.Fatal("take_over left the stale ask open")
	}
	retired := attentionByID(t, h.db, h.task.ID, ask.ID)
	if retired.Status != "resolved" || retired.ResolvedByChannel != "" || retired.Response != "" {
		t.Fatalf("ask was not retired without human authorization: %+v", retired)
	}
	// The persisted decision plan replays with the explicit take_over flag.
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		stored, err := tx.LeadDecision(h.task.ID, turn.ID)
		if err != nil {
			return err
		}
		plan, err := decodeLeadDecision(stored)
		if err != nil {
			return err
		}
		if !plan.Verdict.TakeOver || plan.Verdict.Status != "answer" {
			t.Fatalf("stored plan lost the take_over semantics: %+v", plan.Verdict)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		got, err := tx.LeadDecision(h.task.ID, turn.ID)
		if err != nil {
			return err
		}
		if got.Action != "answer" || got.Status != store.LeadDecisionCompleted || got.Outcome != store.Running {
			t.Fatalf("take_over decision not completed as running: %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The verification Worker finishes and wakes the Lead; processing
	// continues to done across the wake.
	driver.finish(t, "reproduction verified after the fix")
	worker := workerActorByID(t, h, "verify")
	h.awaitActor(t, worker, store.ActorIdle)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "worker_finished") {
		t.Fatalf("worker wake did not reach the Lead: %q", prompt)
	}
	lead.finish(t, `{"status":"done","summary":"验证完成并集成","pr_body":"evidence"}`)
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("wake-to-done continuation failed: %+v (%v)", exit.outcome, exit.err)
	}
	if _, err := h.db.OpenAttention(h.ctx, h.task.ID); err == nil {
		t.Fatal("done ended with an open ask")
	}
}

func workerActorByID(t *testing.T, h *controllerHarness, label string) string {
	t.Helper()
	actors, err := h.db.Actors(h.ctx, h.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, actor := range actors {
		if actor.Role == "worker" && actor.Label == label {
			return actor.ID
		}
	}
	t.Fatalf("no worker labeled %s", label)
	return ""
}

// TestRouteLeadAnswerTakeOverSemantics pins the distinguishable reply facts at
// the store boundary: a dialogue/status-only answer preserves the ask, an
// explicit take_over conclusion retires it without human authorization even
// without dispatch evidence, and a new question supersedes the old ask.
func TestRouteLeadAnswerTakeOverSemantics(t *testing.T) {
	t.Run("dialogue_answer_preserves_ask", func(t *testing.T) {
		db := openRunnerStore(t)
		task, ask := seedNeedsInputTask(t, db)
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "汇报当前进度"})
		}); err != nil {
			t.Fatalf("dialogue answer refused: %v", err)
		}
		current, err := db.Task(t.Context(), task.ID)
		if err != nil || current.State != store.NeedsInput || current.ResumeState != store.Running {
			t.Fatalf("dialogue answer did not preserve the blocker: %+v (%v)", current, err)
		}
		open, err := db.OpenAttention(t.Context(), task.ID)
		if err != nil || open.ID != ask {
			t.Fatalf("dialogue answer lost the ask: %+v %d (%v)", open, ask, err)
		}
	})
	t.Run("take_over_retires_ask_without_dispatch", func(t *testing.T) {
		db := openRunnerStore(t)
		task, ask := seedNeedsInputTask(t, db)
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "已接手自行核对", TakeOver: true})
		}); err != nil {
			t.Fatalf("take_over refused: %v", err)
		}
		current, err := db.Task(t.Context(), task.ID)
		if err != nil || current.State != store.Running {
			t.Fatalf("take_over did not keep the task running: %+v (%v)", current, err)
		}
		if _, err := db.OpenAttention(t.Context(), task.ID); err == nil {
			t.Fatal("take_over left the ask open")
		}
		retired := attentionByID(t, db, task.ID, ask)
		if retired.Status != "resolved" || retired.ResolvedByChannel != "" || retired.Response != "" {
			t.Fatalf("take_over fabricated a human resolution: %+v", retired)
		}
		// A replayed take_over after retirement stays a stable no-op.
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "已接手自行核对", TakeOver: true})
		}); err != nil {
			t.Fatalf("replayed take_over conflicted: %v", err)
		}
		if _, err := db.OpenAttention(t.Context(), task.ID); err == nil {
			t.Fatal("replayed take_over reopened the ask")
		}
	})
	t.Run("new_question_supersedes_old_ask", func(t *testing.T) {
		db := openRunnerStore(t)
		task, ask := seedNeedsInputTask(t, db)
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			return leadNeedsInput(tx, task.ID, leadResult{Status: "needs_input", Question: "请选择合并方案：A 还是 B？"})
		}); err != nil {
			t.Fatalf("new question refused: %v", err)
		}
		open, err := db.OpenAttention(t.Context(), task.ID)
		if err != nil || open.ID == ask || !strings.Contains(open.Prompt, "合并方案") {
			t.Fatalf("new question did not supersede the old ask: %+v %d (%v)", open, ask, err)
		}
		retired := attentionByID(t, db, task.ID, ask)
		if retired.Status != "resolved" || retired.ResolvedByChannel != "" {
			t.Fatalf("superseded ask kept a fake human resolution: %+v", retired)
		}
	})
	t.Run("take_over_refused_on_merge_approval", func(t *testing.T) {
		db := openRunnerStore(t)
		task, ask := seedMergeApprovalAsk(t, db)
		err := db.Change(t.Context(), func(tx *store.Tx) error {
			return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "自行决定合并", TakeOver: true})
		})
		if !errors.Is(err, errLeadTakeOverGate) {
			t.Fatalf("take_over on a merge approval was not refused: %v", err)
		}
		open, err := db.OpenAttention(t.Context(), task.ID)
		if err != nil || open.ID != ask || len(open.ProtectedPaths()) != 1 {
			t.Fatalf("merge approval ask changed: %+v (%v)", open, err)
		}
		current, err := db.Task(t.Context(), task.ID)
		if err != nil || current.State != store.Running {
			t.Fatalf("refused take_over changed the task: %+v (%v)", current, err)
		}
	})
	t.Run("take_over_refused_on_review_takeover", func(t *testing.T) {
		db := openRunnerStore(t)
		task, ask := seedReviewTakeoverAsk(t, db)
		err := db.Change(t.Context(), func(tx *store.Tx) error {
			return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "代签审查结论", TakeOver: true})
		})
		if !errors.Is(err, errLeadTakeOverGate) {
			t.Fatalf("take_over on a review takeover was not refused: %v", err)
		}
		open, err := db.OpenAttention(t.Context(), task.ID)
		if err != nil || open.ID != ask || open.ReviewTakeover() == nil {
			t.Fatalf("review takeover ask changed: %+v (%v)", open, err)
		}
		review, err := db.LatestHumanReview(t.Context(), task.ID)
		if err != nil || review != nil {
			t.Fatalf("refused take_over fabricated a human review: %+v (%v)", review, err)
		}
	})
}

// TestParseLeadResultTakeOverScope keeps take_over an answer-only element.
func TestParseLeadResultTakeOverScope(t *testing.T) {
	res, err := parseLeadResult(`{"status":"answer","summary":"已接手","take_over":true}`)
	if err != nil || !res.TakeOver {
		t.Fatalf("valid take_over answer rejected: %+v (%v)", res, err)
	}
	for _, raw := range []string{
		`{"status":"done","summary":"s","pr_body":"b","take_over":true}`,
		`{"status":"needs_input","question":"q","take_over":true}`,
		`{"status":"no_changes","summary":"s","take_over":true}`,
		`{"status":"review","summary":"s","take_over":true}`,
	} {
		if _, err := parseLeadResult(raw); err == nil {
			t.Errorf("take_over accepted outside answer: %q", raw)
		}
	}
	if _, err := parseLeadResult(`{"status":"answer","summary":"s","take_over":false}`); err != nil {
		t.Fatalf("plain answer rejected: %v", err)
	}
}

// TestTaskControllerTakeOverGateRejectionNudges covers the failure path when
// a take_over conclusion hits a formal gate: the controller stays alive and
// the Lead receives bounded recovery guidance instead of a crash.
func TestTaskControllerTakeOverGateRejectionNudges(t *testing.T) {
	h, lead := newAnswerHarness(t, func(tx *store.Tx, verdict leadResult) error {
		if verdict.TakeOver {
			return errLeadTakeOverGate
		}
		return nil
	})
	lead.finish(t, `{"status":"answer","summary":"代签独立审查","take_over":true}`)
	prompt := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(prompt, "take_over") || !strings.Contains(prompt, "answer") {
		t.Fatalf("gate rejection lacked recovery guidance: %s", prompt)
	}
	select {
	case exit := <-h.exit:
		t.Fatalf("rejected take_over must not end the controller: %+v (%v)", exit.outcome, exit.err)
	case <-time.After(25 * time.Millisecond):
	}
	lead.finish(t, `{"status":"done","summary":"continued"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("recovery after rejection: %+v (%v)", exit.outcome, exit.err)
	}
}

// TestRouteLeadAnswerTakeOverWithoutQualifyingReply pins that a take_over
// conclusion only consumes an ask with a live reply provenance: without any
// delivered reply it is a pure no-op, and a stale reply whose ask was
// superseded by a newer open ask is a competing transition.
func TestRouteLeadAnswerTakeOverWithoutQualifyingReply(t *testing.T) {
	t.Run("no_delivered_reply_no_op", func(t *testing.T) {
		db := openRunnerStore(t)
		task, err := claimRunnerTask(t, db)
		if err != nil {
			t.Fatal(err)
		}
		var askID int64
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			current.State, current.ResumeState = store.NeedsInput, store.Running
			if err := tx.SaveLeadWait(&current); err != nil {
				return err
			}
			if err := tx.NewAttention(current, store.NeedsInput, "待补充场景"); err != nil {
				return err
			}
			ask, err := tx.LatestAttention(task.ID)
			askID = ask.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// No human reply was ever delivered to this task.
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			current.State, current.ResumeState = store.Running, ""
			return tx.SaveTask(&current)
		}); err != nil {
			t.Fatal(err)
		}
		current, err := db.Task(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			return (&Engine{}).routeLeadAnswer(tx, current, leadResult{Status: "answer", Summary: "no origin take_over", TakeOver: true})
		}); err != nil {
			t.Fatalf("take_over without any delivered reply conflicted: %v", err)
		}
		open, err := db.OpenAttention(t.Context(), task.ID)
		if err != nil || open.ID != askID {
			t.Fatalf("take_over without a reply consumed the ask: %d (%v)", open.ID, err)
		}
		after, err := db.Task(t.Context(), task.ID)
		if err != nil || after.Revision != current.Revision {
			t.Fatalf("take_over without a reply mutated the task: %+v (%v)", after, err)
		}
	})
	t.Run("stale_reply_newer_ask_conflicts", func(t *testing.T) {
		db := openRunnerStore(t)
		task, ask := seedNeedsInputTask(t, db)
		// A newer ordinary question supersedes the replied ask.
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			return leadNeedsInput(tx, task.ID, leadResult{Status: "needs_input", Question: "更新的问题"})
		}); err != nil {
			t.Fatal(err)
		}
		newer, err := db.OpenAttention(t.Context(), task.ID)
		if err != nil || newer.ID == ask {
			t.Fatalf("newer ask missing: %+v (%v)", newer, err)
		}
		if err = db.Change(t.Context(), func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			current.State, current.ResumeState = store.Running, ""
			return tx.SaveTask(&current)
		}); err != nil {
			t.Fatal(err)
		}
		current, err := db.Task(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			return (&Engine{}).routeLeadAnswer(tx, current, leadResult{Status: "answer", Summary: "stale take_over", TakeOver: true})
		}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("stale take_over over a newer ask must conflict, got %v", err)
		}
		open, err := db.OpenAttention(t.Context(), task.ID)
		if err != nil || open.ID != newer.ID {
			t.Fatalf("the newer live ask changed: %+v (%v)", open, err)
		}
	})
}

// TestRouteLeadAnswerTakeOverPendingEffect keeps a recorded pending effect out
// of reply routing: the durable boundary refuses before consuming any ask.
func TestRouteLeadAnswerTakeOverPendingEffect(t *testing.T) {
	db := openRunnerStore(t)
	task, ask := seedNeedsInputTask(t, db)
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.PendingEffect = string(reconcile.VerifyMerge)
		return tx.SaveTask(&current)
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, verdict := range []leadResult{
		{Status: "answer", Summary: "take over with pending effect", TakeOver: true},
		{Status: "answer", Summary: "dialogue with pending effect"},
	} {
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			return (&Engine{}).routeLeadAnswer(tx, current, verdict)
		}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("routing with a pending effect must conflict, got %v", err)
		}
	}
	open, err := db.OpenAttention(t.Context(), task.ID)
	if err != nil || open.ID != ask {
		t.Fatalf("pending-effect routing touched the ask: %d (%v)", open.ID, err)
	}
}

// TestRouteLeadAnswerTakeOverReviewResume covers the ordinary review-wait ask
// resumed by a reply: take_over retires the stale ask and keeps processing,
// while the review gate evidence stays untouched for the fresh round.
func TestRouteLeadAnswerTakeOverReviewResume(t *testing.T) {
	db := openRunnerStore(t)
	if db == nil {
		t.Fatal("store missing")
	}
	task, err := claimRunnerTask(t, db)
	if err != nil {
		t.Fatal(err)
	}
	const waitReport = "{\"decision\":\"WAIT\",\"baseline\":\"abc\",\"summary\":\"等待决定\",\"decisionBrief\":\"需要人工决定。\"}"
	var attentionID int64
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.ReviewReport = waitReport
		current.State, current.ResumeState = store.NeedsInput, store.Reviewing
		if err := tx.SaveLeadWait(&current); err != nil {
			return err
		}
		if err := tx.NewAttention(current, store.NeedsInput, "请决定审查结论"); err != nil {
			return err
		}
		ask, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		attentionID = ask.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The reply resumes from the review wait: the payload carries the review
	// resume phase, the task resumes Running.
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState = store.Running, ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		payload, err := json.Marshal(store.LeadReply{
			Message: "审查你自行推进", Phase: store.NeedsInput, ResumePhase: store.Reviewing, AttentionID: &attentionID,
		})
		if err != nil {
			return err
		}
		message, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: store.LeadActorID(task.ID), Kind: store.MailboxHumanReply, Payload: payload,
		})
		if err != nil {
			return err
		}
		return tx.MarkActorMessagesDelivered(task.ID, store.LeadActorID(task.ID), []int64{message.ID})
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return (&Engine{}).routeLeadAnswer(tx, current, leadResult{Status: "answer", Summary: "已接手推进验证", TakeOver: true})
	}); err != nil {
		t.Fatalf("review-resume take_over refused: %v", err)
	}
	after, err := db.Task(t.Context(), task.ID)
	if err != nil || after.State != store.Running {
		t.Fatalf("review-resume take_over did not keep processing: %+v (%v)", after, err)
	}
	// No review evidence may be fabricated: the fresh round still runs the
	// independent review gate.
	if after.ApprovedSHA != "" || after.ReviewReport != waitReport || after.ReviewRounds != current.ReviewRounds {
		t.Fatalf("take_over fabricated review evidence: %+v", after)
	}
	if _, err := db.OpenAttention(t.Context(), task.ID); err == nil {
		t.Fatal("review-resume take_over left the stale ask open")
	}
	retired := attentionByID(t, db, task.ID, attentionID)
	if retired.Status != "resolved" || retired.ResolvedByChannel != "" || retired.Response != "" {
		t.Fatalf("review-wait ask was not retired without authorization: %+v", retired)
	}
}

// TestTaskControllerDeferredReplyWakeTakeOver pins the retained-blocker
// continuation: the reply was delivered to an earlier turn that ended without
// a verdict; the wake turn carries no reply input, and the take_over
// conclusion still retires the still-open ask durably.
func TestTaskControllerDeferredReplyWakeTakeOver(t *testing.T) {
	var h *controllerHarness
	h = newControllerHarness(t, 0, func(h *controllerHarness) {
		h.c.config.Answer = func(tx *store.Tx, verdict leadResult) error {
			return (&Engine{}).routeLeadAnswer(tx, h.task, verdict)
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, driver := h.startWorker(t, "verify", "a.txt")
	lead.finish(t, `{"status":"needs_input","question":"请补充需要修复的场景"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	h.apply(t, "reply", "请自行核对")
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "请自行核对") {
		t.Fatalf("reply did not reach the turn: %.60s", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	// The turn ends without a verdict: the ask stays open behind the worker.
	lead.finish(t, "Still verifying, no verdict yet")
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	if _, err := h.db.OpenAttention(h.ctx, h.task.ID); err != nil {
		t.Fatalf("verdict-less turn lost the ask: %v", err)
	}
	// The worker finishes; the wake turn carries no reply input.
	driver.finish(t, "worker done")
	h.awaitActor(t, workerActorByID(t, h, "verify"), store.ActorIdle)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "worker_finished") {
		t.Fatalf("wake missing the worker event: %.60s", prompt)
	}
	lead.finish(t, `{"status":"answer","summary":"已接手收尾","take_over":true}`)
	// No Worker runs any more, so the recorded running outcome nudges a fresh
	// Lead turn: that nudge commits only after the durable take_over boundary.
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "Continue the work") {
		t.Fatalf("deferred take_over did not nudge continued processing: %.80s", prompt)
	}
	current, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || current.State != store.Running {
		t.Fatalf("deferred take_over did not keep processing: %+v (%v)", current, err)
	}
	if _, err := h.db.OpenAttention(h.ctx, h.task.ID); err == nil {
		t.Fatal("deferred take_over left an ask open")
	}
}
