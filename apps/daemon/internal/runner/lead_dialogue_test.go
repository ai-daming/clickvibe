package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestLeadReplyTakesOwnershipAndWakesOnWorkers(t *testing.T) {
	for _, tc := range []struct {
		name               string
		firstFinishesEarly bool
	}{
		{name: "workers finish after acceptance"},
		{name: "worker completion races acceptance", firstFinishesEarly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, repo, root := newDetachedStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := db.Change(ctx, func(tx *store.Tx) error {
				return leadNeedsInput(tx, task.ID, leadResult{Question: "请提供能复现问题的验证步骤。"})
			}); err != nil {
				t.Fatal(err)
			}
			attention, err := db.OpenAttention(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			const userReply = "我不知道，你自己去找"
			body, err := json.Marshal(map[string]any{
				"text": userReply, "attention_id": attention.ID, "revision": attention.Revision, "reply_source": "feishu",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				_, err := hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, body)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			task, claimed, err := db.Claim(ctx, 1, []string{repo.Repo})
			if err != nil || !claimed {
				t.Fatalf("claim=%v err=%v", claimed, err)
			}
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			lead := newMockSession()
			h := &controllerHarness{ctx: ctx, db: db, task: task, worker: make(chan *mockSession, 2), exit: make(chan controllerExit, 1)}
			cfg := detachedConfig(db, task, repo, root, nil)
			cfg.Answer = func(tx *store.Tx, verdict leadResult) error {
				return (&Engine{}).routeLeadAnswer(tx, task, verdict)
			}
			cfg.NewDriver = func(role config.Role) (SessionDriver, error) {
				if role.Backend == repo.Roles.Lead.Backend {
					return lead, nil
				}
				worker := newMockSession()
				h.worker <- worker
				return worker, nil
			}
			h.c = NewTaskController(cfg)
			go func() {
				outcome, err := h.c.Run(ctx)
				h.exit <- controllerExit{outcome, err}
			}()
			if prompt := nextValue(t, ctx, lead.initial); !strings.Contains(prompt, userReply) ||
				!strings.Contains(prompt, `cv-worker decide answer --turn ID --message-file PATH --continue-work`) {
				t.Fatalf("Lead did not receive the Feishu reply and continuation contract: %s", prompt)
			}
			h.awaitLeadMailboxEmpty(t)
			protection, protectionDriver := h.startWorker(t, "protection reload", "protection.go")
			capacity, capacityDriver := h.startWorker(t, "capacity reload", "capacity.go")
			const protectionReport = "protection reload verified"
			const capacityReport = "capacity reload verified"
			const answer = `{"status":"answer","summary":"我会补齐真实 Daemon 的验证。","continue_work":true}`
			if tc.firstFinishesEarly {
				lead.mu.Lock()
				lead.blockSteer = true
				lead.mu.Unlock()
				protectionDriver.finish(t, protectionReport)
				// The first Worker result is durable but unread when the Lead tries to settle.
				nextValue(t, ctx, lead.rejected)
				h.pendingLeadPayload(t, "worker_finished")
				lead.finish(t, answer)
				if prompt := nextValue(t, ctx, lead.initial); !strings.Contains(prompt, protectionReport) {
					t.Fatalf("pending Worker result was not delivered to the next Lead turn: %s", prompt)
				}
				h.awaitLeadMailboxEmpty(t)
			}
			lead.finish(t, answer)
			leadID := store.LeadActorID(task.ID)
			h.awaitActor(t, leadID, store.ActorIdle)
			current, err := db.Task(ctx, task.ID)
			if err != nil || current.State != store.Running || current.ResumeState != "" ||
				current.ExecutionGeneration != task.ExecutionGeneration {
				t.Fatalf("Lead did not keep the current execution running: %+v (%v)", current, err)
			}
			if open, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("old human question remains open: %+v (%v)", open, err)
			}
			turn := h.lastTurn(t, leadID)
			var decision store.LeadDecision
			if err := db.Change(ctx, func(tx *store.Tx) error {
				var err error
				decision, err = tx.LeadDecision(task.ID, turn.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if decision.Status != store.LeadDecisionCompleted || decision.Outcome != store.Running {
				t.Fatalf("accepted Lead decision has the wrong outcome: %+v", decision)
			}
			events, _, _, err := db.Events(ctx, cursor)
			if err != nil {
				t.Fatal(err)
			}
			resolutions := 0
			for _, event := range events {
				if event.Type != "attention.changed" {
					continue
				}
				var changed store.Attention
				if err := json.Unmarshal(event.Payload, &changed); err != nil {
					t.Fatal(err)
				}
				if changed.ID != attention.ID || changed.Status != "resolved" ||
					changed.ResolvedByChannel != "" || changed.Response != "" {
					t.Fatalf("unexpected attention projection: %+v", changed)
				}
				resolutions++
			}
			if resolutions != 1 {
				t.Fatalf("got %d resolution events for the original attention", resolutions)
			}
			if !tc.firstFinishesEarly {
				protectionDriver.finish(t, protectionReport)
				if prompt := nextValue(t, ctx, lead.initial); !strings.Contains(prompt, protectionReport) {
					t.Fatalf("first Worker did not wake Lead: %s", prompt)
				}
				h.awaitLeadMailboxEmpty(t)
				lead.finish(t, `{"status":"answer","summary":"保护规则已验证，继续核对队列容量。"}`)
				h.awaitActor(t, leadID, store.ActorIdle)
			}
			capacityDriver.finish(t, capacityReport)
			if prompt := nextValue(t, ctx, lead.initial); !strings.Contains(prompt, capacityReport) ||
				strings.Contains(prompt, protectionReport) {
				t.Fatalf("last Worker did not independently wake Lead: %s", prompt)
			}
			h.awaitLeadMailboxEmpty(t)
			mailbox, err := db.ListActorMessages(ctx, task.ID, 50)
			if err != nil {
				t.Fatal(err)
			}
			delivered := make(map[string]int)
			for _, msg := range mailbox {
				if msg.Kind == "worker_finished" && msg.Status == "delivered" {
					delivered[msg.FromActorID]++
				}
			}
			if delivered[protection.WorkerID] != 1 || delivered[capacity.WorkerID] != 1 {
				t.Fatalf("wrong number of Worker deliveries: %v", delivered)
			}
			lead.finish(t, `{"status":"done","summary":"已整合并核验两项结果。"}`)
			if exit := nextValue(t, ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
				t.Fatalf("Lead did not reach the normal delivery boundary: %+v", exit)
			}
		})
	}
}

func TestLeadDialogueRetainsOriginalAttention(t *testing.T) {
	for _, tc := range []struct {
		name     string
		phase    string
		reviewer string
	}{
		{name: "review wait", phase: store.NeedsInput},
		{name: "review CI handoff", phase: store.NeedsInput, reviewer: "reviewer-ci-handoff"},
		{name: "merge approval", phase: store.ReadyToMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase := tc.phase
			db, task, repo, root := newDetachedStore(t)
			ctx := t.Context()
			if err := db.Change(ctx, func(tx *store.Tx) error {
				current, err := tx.Task(task.ID)
				if err != nil {
					return err
				}
				current.State, current.PRNumber = phase, 42
				current.ReviewedSHA, current.ApprovedSHA = "fixture-head", "fixture-head"
				current.ReviewRounds = 1
				if phase == store.NeedsInput && tc.reviewer == "" {
					current.ResumeState = store.Reviewing
					current.ReviewReport = `{"decision":"WAIT","baseline":"fixture-head","summary":"Waiting for decision","decisionBrief":"A human decision is required."}`
				} else if tc.reviewer != "" {
					current.ResumeState = store.Running
				}
				if err := tx.SaveTask(&current); err != nil {
					return err
				}
				if tc.reviewer != "" {
					return tx.NewReviewerCIAttention(current, "Existing reviewer CI decision", tc.reviewer)
				}
				return tx.NewAttention(current, phase, "Existing human decision")
			}); err != nil {
				t.Fatal(err)
			}
			original, err := db.OpenAttention(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, dialogue := range []struct{ question, result string }{
				{"What progress has been made?", `{"status":"answer","summary":"The existing decision is still open."}`},
				{"Can you handle this yourself?", `{"status":"answer","summary":"I will continue.","continue_work":true}`},
			} {
				question := dialogue.question
				body, _ := json.Marshal(map[string]any{"text": question, "attention_id": original.ID, "revision": original.Revision})
				if err := db.Change(ctx, func(tx *store.Tx) error {
					if current, err := tx.OpenAttention(task.ID); err == nil && current.ID != original.ID {
						// Still exercise the second dialogue turn on the baseline.
						body, _ = json.Marshal(map[string]any{"text": question, "attention_id": current.ID, "revision": current.Revision})
					}
					_, err := hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, body)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				current, claimed, err := db.Claim(ctx, 1, []string{repo.Repo})
				if err != nil || !claimed {
					t.Fatalf("claim=%v err=%v", claimed, err)
				}
				cfg := detachedConfig(db, current, repo, root, nil)
				cfg.Answer = func(tx *store.Tx, verdict leadResult) error {
					return (&Engine{}).routeLeadAnswer(tx, current, verdict)
				}
				session, exit, _ := runReplyLead(t, ctx, cfg)
				if prompt := nextValue(t, ctx, session.initial); !strings.Contains(prompt, question) {
					t.Fatalf("missing question in prompt: %q", prompt)
				}
				h := controllerHarness{db: db, task: current, ctx: ctx}
				h.awaitLeadMailboxEmpty(t)
				session.finish(t, dialogue.result)
				if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.Verdict.Status != "answer" {
					t.Fatalf("answer outcome: %+v", got)
				}
			}
			latest, err := db.OpenAttention(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			events, _, resync, err := db.Events(ctx, cursor)
			if err != nil || resync {
				t.Fatalf("events resync=%v err=%v", resync, err)
			}
			var opened, changed, reviewing, merging int
			for _, event := range events {
				if event.Type == "attention.changed" {
					changed++
					var attention store.Attention
					if err := json.Unmarshal(event.Payload, &attention); err != nil {
						t.Fatal(err)
					}
					if attention.Status == "open" {
						opened++
					}
				}
				if event.Type == "task.updated" {
					var state struct {
						State string `json:"state"`
					}
					if err := json.Unmarshal(event.Payload, &state); err != nil {
						t.Fatal(err)
					}
					switch state.State {
					case store.Reviewing:
						reviewing++
					case store.Merging:
						merging++
					}
				}
			}
			t.Logf("attention ID %d -> %d, new=%d changes=%d, review rounds=%d additional review/merge transitions=%d/%d approval=%q",
				original.ID, latest.ID, opened, changed, current.ReviewRounds, reviewing, merging, current.ApprovedSHA)
			if latest.ID != original.ID || latest.Revision != original.Revision || opened != 0 || changed != 0 ||
				current.State != phase || current.ApprovedSHA != "fixture-head" || current.ReviewRounds != 1 || reviewing != 0 || merging != 0 {
				t.Fatal("ordinary dialogue changed the existing decision or review evidence")
			}
		})
	}
}

func TestLeadContinuationCannotRetireReplacementAttention(t *testing.T) {
	db, task, repo, _ := newDetachedStore(t)
	ctx := t.Context()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return leadNeedsInput(tx, task.ID, leadResult{Question: "Original question"})
	}); err != nil {
		t.Fatal(err)
	}
	replyToNeedsInput(t, ctx, db, task.ID, "Please find the evidence")
	task, claimed, err := db.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		leadID := store.LeadActorID(task.ID)
		pending, err := tx.PendingActorMessages(task.ID, leadID)
		if err != nil {
			return err
		}
		if len(pending) != 1 || pending[0].Kind != store.MailboxHumanReply {
			return errors.New("expected the reply to the original question")
		}
		if err := tx.MarkActorMessagesDelivered(task.ID, leadID, []int64{pending[0].ID}); err != nil {
			return err
		}
		return tx.NewAttention(task, store.NeedsInput, "Replacement question")
	}); err != nil {
		t.Fatal(err)
	}
	err = db.Change(ctx, func(tx *store.Tx) error {
		return (&Engine{}).routeLeadAnswer(tx, task, leadResult{
			Status: "answer", Summary: "I will continue.", ContinueWork: true,
		})
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale continuation should conflict, got %v", err)
	}
	open, err := db.OpenAttention(ctx, task.ID)
	if err != nil || open.Prompt != "Replacement question" {
		t.Fatalf("stale continuation did not preserve the replacement question: %+v (%v)", open, err)
	}
}
