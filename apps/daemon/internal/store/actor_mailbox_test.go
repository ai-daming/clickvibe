package store

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

func TestListActorMessages(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "mailbox.sqlite")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seedTasks(t, db, "test/mailbox", Running)
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil || len(tasks) != 2 {
		t.Fatalf("fixture tasks = %v, err = %v", tasks, err)
	}
	taskID, otherID := tasks[0].ID, tasks[1].ID
	lead := Actor{ID: LeadActorID(taskID), TaskID: taskID, Role: "lead"}
	worker := Actor{ID: "worker", TaskID: taskID, Role: "worker"}
	other := Actor{ID: LeadActorID(otherID), TaskID: otherID, Role: "lead"}
	if err := db.Change(ctx, func(tx *Tx) error {
		for _, actor := range []*Actor{&lead, &worker, &other} {
			if err := tx.CreateActor(actor); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	enqueue := func(actor Actor, kind string) ActorMessage {
		t.Helper()
		message, err := db.EnqueueActorMessage(ctx, ActorMessage{
			TaskID: actor.TaskID, ToActorID: actor.ID, Kind: kind, Interrupt: true,
			Payload: json.RawMessage(`{"text":"mailbox content"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		return message
	}

	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	empty, err := reader.ListActorMessages(ctx, taskID, 3)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty mailbox = %#v, err = %v", empty, err)
	}

	oldest := enqueue(lead, "oldest")
	delivered := enqueue(lead, "delivered")
	if err := db.MarkActorMessagesDelivered(ctx, taskID, lead.ID, []int64{oldest.ID, delivered.ID}); err != nil {
		t.Fatal(err)
	}
	dropped := enqueue(worker, "dropped")
	if err := db.DropActorMessages(ctx, taskID, worker.ID); err != nil {
		t.Fatal(err)
	}
	foreign := enqueue(other, "other task")
	pending := enqueue(lead, "pending")
	newestForeign := enqueue(other, "newest other task")

	got, err := reader.ListActorMessages(ctx, taskID, 3)
	if err != nil || len(got) != 3 {
		t.Fatalf("mailbox = %+v, err = %v", got, err)
	}
	want := []ActorMessage{delivered, dropped, pending}
	want[0].Status, want[0].DeliveredAt = "delivered", got[0].DeliveredAt
	want[1].Status = "dropped"
	if got[0].DeliveredAt.IsZero() || !reflect.DeepEqual(got, want) {
		t.Fatalf("mailbox = %+v, want %+v with delivery time", got, want)
	}

	got, err = reader.ListActorMessages(ctx, otherID, 10)
	if err != nil || !reflect.DeepEqual(got, []ActorMessage{foreign, newestForeign}) {
		t.Fatalf("other task mailbox = %+v, err = %v", got, err)
	}
}
