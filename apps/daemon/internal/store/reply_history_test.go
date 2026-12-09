package store

import (
	"testing"
)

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
