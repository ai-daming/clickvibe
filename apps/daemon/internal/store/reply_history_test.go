package store

import (
	"encoding/json"
	"testing"
)

func TestReviewCoordinationRoutesPendingLeadAfterReviewReadmission(t *testing.T) {
	db := openTestStore(t, 25)
	task := seedLeadMailboxTask(t, db, "test/review-coordination")
	if err := db.Change(t.Context(), func(tx *Tx) error {
		for _, tc := range []struct {
			payload string
			route   bool
		}{
			{`{"decision":"WAIT"}`, false},
			{`{"decision":"WAIT","lead_coordination":true}`, true},
		} {
			if _, err := tx.EnqueueActorMessage(ActorMessage{
				TaskID: task.ID, ToActorID: LeadActorID(task.ID),
				Kind: MailboxReviewOutcome, Payload: json.RawMessage(tc.payload),
			}); err != nil {
				return err
			}
			routed, err := tx.RoutePendingLeadReply(&task)
			if err != nil {
				return err
			}
			if routed != tc.route {
				t.Errorf("route for %s = %v, want %v", tc.payload, routed, tc.route)
			}
		}
		if task.State != Running || task.ResumeState != Reviewing {
			t.Errorf("review coordination routed to %s/%s", task.State, task.ResumeState)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// seedLeadMailboxTask creates one task with its Lead actor registered so
// mailbox messages can be enqueued to it.
func seedLeadMailboxTask(t *testing.T, db *Store, repo string) Task {
	t.Helper()
	seedTasks(t, db, repo, Reviewing)
	tasks, _, err := db.Tasks(t.Context(), Filter{Repo: repo})
	if err != nil || len(tasks) == 0 {
		t.Fatalf("seeded tasks = %v, err = %v", tasks, err)
	}
	task := tasks[0]
	if err := db.Change(t.Context(), func(tx *Tx) error {
		return tx.CreateActor(&Actor{ID: LeadActorID(task.ID), TaskID: task.ID, Role: "lead"})
	}); err != nil {
		t.Fatal(err)
	}
	return task
}
