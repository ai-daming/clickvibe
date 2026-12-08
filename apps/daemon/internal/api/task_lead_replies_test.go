package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestTaskConversationAuthorizationAndAcceptedHistory(t *testing.T) {
	db := openStore(t, 100)
	ctx := t.Context()
	h := New(Options{Store: db, Token: "test-token", ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, body []byte) (store.Task, error) {
		return hitl.Apply(ctx, tx, id, action, hitl.ChannelControlAPI, body)
	}})
	login := authHTTP(h, "POST", "setup", authLoginBody, nil)
	requireCode(t, login, http.StatusCreated)
	cookie := login.Result().Cookies()[0]

	now := time.Now().UTC()
	const repo = "example/project"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	for i, phase := range []string{store.Running, store.Reviewing, store.NeedsInput, store.ReadyToMerge} {
		t.Run(phase, func(t *testing.T) {
			seed := store.Task{State: phase, Repo: repo, IssueNumber: i + 1, IssueKey: fmt.Sprintf("%s#%d", repo, i+1), CreatedAt: now}
			if err := db.CommitDiscovery(ctx, repo, now, []store.Task{seed}, nil); err != nil {
				t.Fatal(err)
			}
			tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo, State: phase})
			if err != nil || len(tasks) != 1 {
				t.Fatalf("seed tasks = %v (%v)", tasks, err)
			}
			task := tasks[0]
			task.ReviewedSHA = "abc"
			if phase == store.NeedsInput {
				task.ResumeState = store.Reviewing
			}
			attentionPhase := phase == store.NeedsInput || phase == store.ReadyToMerge
			if err := db.Change(ctx, func(tx *store.Tx) error {
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				if attentionPhase {
					return tx.NewAttention(task, phase, "Existing blocker")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			path := "/api/v1/tasks/" + task.ID
			const text = "How was the reviewer finding resolved?"
			body := fmt.Sprintf(`{"reply":%q}`, text) // legacy wire alias
			var blocker store.Attention
			if attentionPhase {
				var err error
				blocker, err = db.OpenAttention(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				body = fmt.Sprintf(`{"text":%q,"attention_id":%d,"revision":%d}`, text, blocker.ID, blocker.Revision)
			}
			requireCode(t, authHTTP(h, "POST", path+"/reply", body, nil), http.StatusUnauthorized)
			requireCode(t, authHTTP(h, "POST", path+"/reply", body, cookie, "Origin", "http://untrusted.test"), http.StatusForbidden)
			for range 2 {
				requireCode(t, authHTTP(h, "POST", path+"/reply", body, cookie, "Origin", "http://example.com", "Idempotency-Key", "reply-"+task.ID), http.StatusOK)
			}

			if err := db.Change(ctx, func(tx *store.Tx) error {
				lead := store.LeadActorID(task.ID)
				pending, err := tx.PendingActorMessages(task.ID, lead)
				if err != nil {
					return err
				}
				if len(pending) != 1 || pending[0].Kind != store.MailboxHumanReply {
					t.Fatalf("Lead messages = %+v", pending)
				}
				if attentionPhase {
					open, err := tx.OpenAttention(task.ID)
					if err != nil || open.ID != blocker.ID || open.Revision != blocker.Revision {
						t.Fatalf("retained attention = %+v (%v)", open, err)
					}
				}
				turn := store.ActorTurn{TaskID: task.ID, ActorID: lead, TriggerKind: "human_input"}
				if err := tx.StartActorTurn(&turn, nil); err != nil {
					return err
				}
				if err := tx.DeliverLeadTurnInputs(turn, []int64{pending[0].ID}); err != nil {
					return err
				}
				actor, err := tx.Actor(task.ID, lead)
				if err != nil {
					return err
				}
				turn.Status, actor.State = store.TurnDone, store.ActorIdle
				if err := tx.FinishActorTurn(&turn, actor); err != nil {
					return err
				}
				return tx.AcceptLeadDecision(store.LeadDecision{TaskID: task.ID, TurnID: turn.ID,
					Action: "answer", Status: store.LeadDecisionCompleted, Outcome: phase,
					Decision: json.RawMessage(`{"raw":"private fixture decision"}`),
				}, "Public Lead answer")
			}); err != nil {
				t.Fatal(err)
			}

			rec := authHTTP(h, "GET", path, "", cookie)
			requireCode(t, rec, http.StatusOK)
			var detail taskDetail
			if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || len(detail.LeadReplies) != 1 ||
				detail.LeadReplies[0].TaskID != task.ID || detail.LeadReplies[0].Text != "Public Lead answer" ||
				detail.LeadReplies[0].AcceptedAt.IsZero() || strings.Contains(rec.Body.String(), "private fixture decision") {
				t.Fatalf("public task history = %s (%v)", rec.Body, err)
			}
			if attentionPhase && (detail.Attention == nil || detail.Attention.ID != blocker.ID || detail.Attention.Revision != blocker.Revision || !detail.LeadConversation) {
				t.Fatalf("actionable blocker changed: %+v", detail.Attention)
			}

			replies := readBranchEvents(t, h, i+1, "task.lead_reply")
			var public store.LeadReplyEvent
			if err := json.Unmarshal(replies[i], &public); err != nil || public != detail.LeadReplies[0].LeadReplyEvent {
				t.Fatalf("SSE reply and snapshot differ: %s (%v)", replies[i], err)
			}
			actions := readBranchEvents(t, h, i+1, "task.lead_action")
			var action struct {
				TaskID     string `json:"task_id"`
				TurnID     int64  `json:"turn_id"`
				DecisionID int64  `json:"decision_id"`
				Status     string `json:"status"`
				Outcome    string `json:"outcome"`
			}
			if err := json.Unmarshal(actions[i], &action); err != nil || action.TaskID != public.TaskID ||
				action.TurnID != public.TurnID || action.DecisionID != public.DecisionID ||
				action.Status != store.LeadDecisionCompleted || action.Outcome != phase {
				t.Fatalf("SSE action did not correlate to public reply: %s (%v)", actions[i], err)
			}
		})
	}
}
