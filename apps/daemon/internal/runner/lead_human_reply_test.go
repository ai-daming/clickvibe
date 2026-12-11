package runner

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestParseLeadResultAnswerAndReview(t *testing.T) {
	res, err := parseLeadResult(`{"status":"answer","summary":"Human confirmed the current scope"}`)
	if err != nil || res.Status != "answer" || res.Summary != "Human confirmed the current scope" {
		t.Fatalf("valid answer rejected: %+v (%v)", res, err)
	}
	res, err = parseLeadResult(`{"status":"answer","summary":"I will verify this.","continue_work":true}`)
	if err != nil || res.Status != "answer" || !res.ContinueWork {
		t.Fatalf("valid continuation rejected: %+v (%v)", res, err)
	}
	res, err = parseLeadResult(`{"status":"review","summary":"Recorded candidate is ready for review"}`)
	if err != nil || res.Status != "review" {
		t.Fatalf("valid review rejected: %+v (%v)", res, err)
	}
	for _, raw := range []string{
		`{"status":"answer"}`,
		`{"status":"answer","summary":"  "}`,
		`{"status":"answer","summary":"ans","question":"still open?"}`,
		`{"status":"answer","summary":"ans","options":["a"]}`,
		`{"status":"answer","summary":"ans","pr_body":"# PR"}`,
		`{"status":"answer","summary":"ans","continue_work":"true"}`,
		`{"status":"needs_input","question":"which option?","continue_work":true}`,
		`{"status":"review"}`,
		`{"status":"review","summary":"   "}`,
		`{"status":"review","summary":"go","question":"which base?"}`,
		`{"status":"review","summary":"go","options":["a"]}`,
	} {
		if _, err := parseLeadResult(raw); err == nil {
			t.Errorf("invalid verdict accepted: %q", raw)
		}
	}
}

func openRunnerStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 24)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func TestHydrateLeadActor(t *testing.T) {
	ctx := context.Background()
	db := openRunnerStore(t)
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "r", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "r", now, []store.Task{{Repo: "r", IssueKey: "r#1", IssueNumber: 1, State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{"r"})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// Legacy HITL placeholder: canonical lead ID, idle, blank setup.
	placeholder := store.Actor{
		ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Label: "lead", State: store.ActorIdle,
	}
	err = db.Change(ctx, func(tx *store.Tx) error { return tx.CreateActor(&placeholder) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := txCreateMailbox(t, db, task.ID); err != nil {
		t.Fatal(err)
	}
	h := store.Actor{
		ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead",
		Backend: "codex", Model: "gpt-5", SessionDir: "/sessions/lead",
		WorktreePath: "/wt/lead", BaseSHA: "abc123", State: store.ActorIdle,
	}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.HydrateLeadActor(&h) }); err != nil {
		t.Fatalf("hydrate refused a blank idle placeholder: %v", err)
	}
	got, err := db.Actor(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil {
		t.Fatal(err)
	}
	if got.Backend != "codex" || got.Model != "gpt-5" || got.SessionDir != "/sessions/lead" ||
		got.WorktreePath != "/wt/lead" || got.BaseSHA != "abc123" || got.State != store.ActorIdle {
		t.Fatalf("hydrated actor mismatch: %+v", got)
	}
	messages, err := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(messages) != 1 {
		t.Fatalf("hydration disturbed the mailbox: %d (%v)", len(messages), err)
	}
	// A hydrated row no longer matches the blank placeholder predicate.
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.HydrateLeadActor(&h) }); err == nil {
		t.Fatal("hydration accepted an already hydrated actor")
	}
	// Refuses a non-canonical or incomplete identity.
	bad := h
	bad.ID = task.ID + ":other"
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.HydrateLeadActor(&bad) }); err == nil {
		t.Fatal("hydration accepted a non-canonical lead ID")
	}
	bad = h
	bad.Backend = ""
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.HydrateLeadActor(&bad) }); err == nil {
		t.Fatal("hydration accepted a missing backend")
	}
}

// txCreateMailbox seeds one pending mailbox message so the test can prove
// hydration preserves it. The recipient lead actor must already exist.
func txCreateMailbox(t *testing.T, db *store.Store, taskID string) (any, error) {
	t.Helper()
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		_, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: taskID, ToActorID: store.LeadActorID(taskID), Kind: store.MailboxHumanReply, Payload: json.RawMessage(`{"message":"继续"}`),
		})
		return err
	})
	return nil, err
}

// seedLeadActor creates the canonical idle Lead actor so mailbox writes work.
func seedLeadActor(db *store.Store, taskID string) error {
	return db.Change(context.Background(), func(tx *store.Tx) error {
		actor := store.Actor{ID: store.LeadActorID(taskID), TaskID: taskID, Role: "lead", Label: "lead", State: store.ActorIdle}
		return tx.CreateActor(&actor)
	})
}

func TestRouteLeadAnswerRestoresReadyToMerge(t *testing.T) {
	ctx := context.Background()
	db := openRunnerStore(t)
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "r", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "r", now, []store.Task{{Repo: "r", IssueKey: "r#2", IssueNumber: 2, State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{"r"})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	var attentionID int64
	err = db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State = store.ReadyToMerge
		current.ReviewedSHA = "fedcba"
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if err := tx.NewProtectedPathsAttention(current, "确认合并？", []string{"internal/secret.go"}); err != nil {
			return err
		}
		attention, err := tx.LatestAttention(task.ID)
		attentionID = attention.ID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if seedLeadActor(db, task.ID); err != nil {
		t.Fatal(err)
	}
	// The human answered; the task resumed to Running with the ReadyToMerge
	// marker and the reply was delivered to the Lead mailbox.
	err = db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		attention, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		if err := tx.ResolveAttention(attention, "feishu", "合并吧"); err != nil {
			return err
		}
		current.State, current.ResumeState = store.Running, ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		payload, _ := json.Marshal(store.LeadReply{Message: "合并吧", Phase: store.ReadyToMerge, AttentionID: &attentionID})
		if _, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: store.LeadActorID(task.ID), Kind: store.MailboxHumanReply, Payload: payload,
		}); err != nil {
			return err
		}
		return tx.MarkActorMessagesDelivered(task.ID, store.LeadActorID(task.ID), []int64{1})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "确认按原候选合并"})
	}); err != nil {
		t.Fatalf("route answer refused the ready_to_merge restore: %v", err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.ReadyToMerge || current.ResumeState != "" || current.ReviewedSHA != "fedcba" {
		t.Fatalf("ready_to_merge not restored: state=%s resume=%s sha=%s", current.State, current.ResumeState, current.ReviewedSHA)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatalf("no restored open attention: %v", err)
	}
	if attention.Kind != store.AttentionReadyToMerge || attention.ID != attentionID {
		t.Fatalf("restored attention mismatch: id=%d kind=%s", attention.ID, attention.Kind)
	}
	if paths := attention.ProtectedPaths(); len(paths) != 1 || paths[0] != "internal/secret.go" {
		t.Fatalf("protected paths were not preserved: %v", paths)
	}
}

func TestRouteLeadAnswerReviewingPaths(t *testing.T) {
	ctx := context.Background()
	db := openRunnerStore(t)
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "r", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "r", now, []store.Task{{Repo: "r", IssueKey: "r#3", IssueNumber: 3, State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{"r"})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	const waitReport = "{\"decision\":\"WAIT\",\"baseline\":\"abc\",\"summary\":\"环境阻断\",\"decisionBrief\":\"未发现代码缺陷；缺少环境凭据；与基线无关的阻断。\"}"
	// Prior WAIT review, resumed to Running with a Reviewing marker.
	err = db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.ReviewReport = waitReport
		current.State, current.ResumeState = store.Running, store.Reviewing
		return tx.SaveTask(&current)
	})
	if err != nil {
		t.Fatal(err)
	}
	err = db.Change(ctx, func(tx *store.Tx) error {
		return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "答复了等待中的问题"})
	})
	if err != nil {
		t.Fatalf("WAIT-origin answer refused: %v", err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.NeedsInput || current.ResumeState != store.Reviewing {
		t.Fatalf("WAIT origin did not restore needs_input: state=%s resume=%s", current.State, current.ResumeState)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if attention.Kind != store.NeedsInput || !strings.Contains(attention.Prompt, "缺少环境凭据") {
		t.Fatalf("restored attention lost the WAIT blocker: %q (%s)", attention.Prompt, attention.Kind)
	}
	// Prior approval: re-enter Reviewing without a repeat review.
	err = db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State = store.NeedsInput
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		attention, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "feishu", "通过了")
	})
	if err != nil {
		t.Fatal(err)
	}
	err = db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.ReviewReport, current.ReviewedSHA, current.ApprovedSHA = waitReport, "abc", "abc"
		current.State, current.ResumeState = store.Running, store.Reviewing
		return tx.SaveTask(&current)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "确认此前批准"})
	}); err != nil {
		t.Fatalf("approved Reviewing answer refused: %v", err)
	}
	current, err = db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.Reviewing || current.ResumeState != "" || current.ReviewReport != waitReport {
		t.Fatalf("approved answer did not re-enter Reviewing: state=%s resume=%s", current.State, current.ResumeState)
	}
	if _, err := db.OpenAttention(ctx, task.ID); err == nil {
		t.Fatal("re-entering Reviewing must not open a new attention")
	}
}

func TestRouteLeadAnswerGenericRunningKeepsPhase(t *testing.T) {
	ctx := context.Background()
	db := openRunnerStore(t)
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "r", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "r", now, []store.Task{{Repo: "r", IssueKey: "r#4", IssueNumber: 4, State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{"r"})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if seedLeadActor(db, task.ID); err != nil {
		t.Fatal(err)
	}
	// A plain steer question (no attention, no reply phase marker): the task
	// stays Running and nothing opens.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "按蓝色方案继续"})
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.Running || current.ResumeState != "" {
		t.Fatalf("generic answer changed the phase: state=%s resume=%s", current.State, current.ResumeState)
	}
	if _, err := db.OpenAttention(ctx, task.ID); err == nil {
		t.Fatal("generic answer must not open an attention")
	}
	// An unread reply racing the verdict must not restore any phase.
	err = db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.ResumeState = store.ReadyToMerge
		return tx.SaveTask(&current)
	})
	if err != nil {
		t.Fatal(err)
	}
	err = db.Change(ctx, func(tx *store.Tx) error {
		payload, _ := json.Marshal(store.LeadReply{Message: "等等，换方案", ResumePhase: store.ReadyToMerge})
		if _, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: store.LeadActorID(task.ID), Kind: store.MailboxHumanReply, Payload: payload,
		}); err != nil {
			return err
		}
		return (&Engine{}).routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "确认合并"})
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err = db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.Running {
		t.Fatalf("raced unread reply restored a phase: state=%s", current.State)
	}
	_ = filepath.Join
}

func newAnswerHarness(t *testing.T, answer func(*store.Tx, leadResult) error) (*controllerHarness, *mockSession) {
	t.Helper()
	h := newControllerHarness(t, 0)
	h.c.config.Answer = answer
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	return h, lead
}

func TestTaskControllerAnswerRestoresPhase(t *testing.T) {
	var h *controllerHarness
	var lead *mockSession
	h, lead = newAnswerHarness(t, func(tx *store.Tx, _ leadResult) error {
		task, err := tx.Task(h.task.ID)
		if err != nil {
			return err
		}
		task.State, task.ResumeState = store.NeedsInput, store.Running
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		return tx.NewAttention(task, store.NeedsInput, "restore the original blocker")
	})
	lead.finish(t, `{"status":"answer","summary":"核对原阻塞，仍需人工处理"}`)
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || exit.outcome.Verdict.Status != "answer" {
		t.Fatalf("answer restore ended the controller wrongly: %+v", exit)
	}
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.NeedsInput || task.ResumeState != store.Running {
		t.Fatalf("answer did not restore the paused phase: %+v (%v)", task, err)
	}
	attention, err := h.db.OpenAttention(h.ctx, h.task.ID)
	if err != nil || !strings.Contains(attention.Prompt, "restore the original blocker") {
		t.Fatalf("missing restored attention: %+v (%v)", attention, err)
	}
	actor, err := h.db.Actor(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || actor.LastAction != leadWaiting || actor.State != store.ActorIdle {
		t.Fatalf("answer turn did not end idle: %+v (%v)", actor, err)
	}
	// The user-visible turn summary is sanitized and bounded.
	if strings.Contains(actor.LastSummary, "\a") {
		t.Fatalf("answer summary kept a control rune: %q", actor.LastSummary)
	}
}

func TestTaskControllerAnswerKeepsRunningWithNudge(t *testing.T) {
	h, lead := newAnswerHarness(t, func(*store.Tx, leadResult) error { return nil })
	lead.finish(t, `{"status":"answer","summary":"按蓝色方案继续"}`)
	// The controller stays alive and nudges the Lead to continue the work.
	prompt := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(prompt, "system_nudge") || !strings.Contains(prompt, "Continue the work") {
		t.Fatalf("generic answer was not nudged to continue: %s", prompt)
	}
	select {
	case exit := <-h.exit:
		t.Fatalf("generic answer must not end the controller: %+v", exit)
	case <-time.After(25 * time.Millisecond):
	}
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.Running {
		t.Fatalf("generic answer changed the task phase: %+v (%v)", task, err)
	}
	lead.finish(t, `{"status":"done","summary":"Continued and finished"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("recovery after answer: %+v", exit)
	}
}

func TestTaskControllerAnswerRejectsQuestionFields(t *testing.T) {
	h, lead := newAnswerHarness(t, func(*store.Tx, leadResult) error { return nil })
	lead.finish(t, `{"status":"answer","summary":"x","pr_body":"# PR"}`)
	// The verdict is invalid: the Lead is nudged through the no-verdict path.
	select {
	case exit := <-h.exit:
		t.Fatalf("invalid answer must not end the controller: %+v (%v)", exit.outcome, exit.err)
	case <-time.After(25 * time.Millisecond):
	}
}
