package runner

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestCarriedGitHubAuthorizationBindsInputTargetAndScope(t *testing.T) {
	db, task, _, _ := newDetachedStore(t)
	ctx := t.Context()
	var err error
	task, err = db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.PRNumber = 17
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	leadID := store.LeadActorID(task.ID)
	accept := func(channel string, scope *[]string) (int64, error) {
		var turn store.ActorTurn
		err := db.Change(ctx, func(tx *store.Tx) error {
			if _, err := tx.Actor(task.ID, leadID); errors.Is(err, store.ErrNotFound) {
				actor := store.Actor{TaskID: task.ID, ID: leadID, Role: "lead", Label: "lead", State: store.ActorIdle}
				if err := tx.CreateActor(&actor); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
			msg, err := json.Marshal(store.LeadReply{Message: "Human intent", Channel: channel, Phase: store.Running})
			if err != nil {
				return err
			}
			input, err := tx.EnqueueActorMessage(store.ActorMessage{
				TaskID: task.ID, ToActorID: leadID, Kind: store.MailboxHumanReply, Payload: msg,
			})
			if err != nil {
				return err
			}
			turn = store.ActorTurn{TaskID: task.ID, ActorID: leadID, TriggerKind: "human_input"}
			if err := tx.StartActorTurn(&turn, nil); err != nil {
				return err
			}
			if err := tx.DeliverLeadTurnInputs(turn, []int64{input.ID}); err != nil {
				return err
			}
			verdict := leadResult{Status: "answer", GitHubAuthorization: scope, turnID: turn.ID}
			plan := leadDecisionPlan{Verdict: verdict}
			if scope != nil {
				plan.GitHubScope, err = captureGitHubScope(tx, task, verdict)
				if err != nil {
					return err
				}
			}
			raw, err := json.Marshal(plan)
			if err != nil {
				return err
			}
			actor, err := tx.Actor(task.ID, leadID)
			if err != nil {
				return err
			}
			turn.Status, actor.State = store.TurnDone, store.ActorIdle
			if err := tx.FinishActorTurn(&turn, actor); err != nil {
				return err
			}
			return tx.AcceptLeadDecision(store.LeadDecision{
				TaskID: task.ID, TurnID: turn.ID, Action: "answer", Status: store.LeadDecisionCompleted, Decision: raw,
			}, "Recorded.")
		})
		return turn.ID, err
	}
	fields := []string{store.LeadEditPRTitle}
	if _, err := accept("worker", &fields); !errors.Is(err, errInvalidLeadGitHubEdits) {
		t.Fatalf("unknown channel accepted: %v", err)
	}
	turn, err := accept(hitl.ChannelGitHubComment, &fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accept(hitl.ChannelControlAPI, nil); err != nil {
		t.Fatal(err)
	}

	otherTask, otherRepo, otherPR := task, task, task
	otherTask.ID += "-another-task"
	otherRepo.Repo = "another/repository"
	otherPR.PRNumber++
	for _, tc := range []struct {
		task  store.Task
		field string
		valid bool
	}{
		{task, store.LeadEditPRTitle, true},
		{task, store.LeadEditIssueBody, false},
		{otherTask, store.LeadEditPRTitle, false},
		{otherRepo, store.LeadEditPRTitle, false},
		{otherPR, store.LeadEditPRTitle, false},
	} {
		err := db.Change(ctx, func(tx *store.Tx) error {
			return carriedGitHubScope(tx, tc.task, turn, tc.field)
		})
		if tc.valid && err != nil || !tc.valid && !errors.Is(err, errInvalidLeadGitHubEdits) {
			t.Fatalf("task %s repository %s PR %d field %s valid=%v, error=%v",
				tc.task.ID, tc.task.Repo, tc.task.PRNumber, tc.field, tc.valid, err)
		}
	}
	revoke := []string{}
	if _, err := accept(hitl.ChannelControlAPI, &revoke); err != nil {
		t.Fatal(err)
	}
	err = db.Change(ctx, func(tx *store.Tx) error {
		return carriedGitHubScope(tx, task, turn, store.LeadEditPRTitle)
	})
	if !errors.Is(err, errInvalidLeadGitHubEdits) {
		t.Fatalf("newer revocation did not supersede scope: %v", err)
	}
}
