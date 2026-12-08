package hitl

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestGitHubPollerPreservesFeedbackAcrossTaskPhases(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	tickTime := task.CreatedAt.Add(time.Minute)
	host := &fakeGitHub{comments: []github.Comment{
		{ID: 1, Author: "maintainer", Body: "a stale comment from before this task", CreatedAt: task.CreatedAt.Add(-time.Second)},
		{ID: 2, Author: "stranger", Body: "write into this task", CreatedAt: tickTime},
		{ID: 3, Author: "daemon-bot", Body: "bot output", CreatedAt: tickTime},
	}}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	post := func(id int64, author, body string) {
		tickTime = tickTime.Add(time.Second)
		host.comments = append(host.comments, github.Comment{ID: id, Author: author, Body: body, CreatedAt: tickTime})
	}
	tick := func() {
		t.Helper()
		if err := poller.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setPhase := func(phase string) {
		t.Helper()
		if err := db.Change(ctx, func(tx *store.Tx) error {
			current, err := tx.Task(task.ID)
			if err != nil {
				return err
			}
			if err := tx.RetireLeadBlocker(task.ID); err != nil {
				return err
			}
			current.State = phase
			if phase == store.ReadyToMerge {
				current.ReviewedSHA = "candidate"
			}
			if err := tx.SaveTask(&current); err != nil {
				return err
			}
			if phase == store.NeedsInput || phase == store.ReadyToMerge {
				return tx.NewAttention(current, phase, "pending human input")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	post(4, "Maintainer", "Continue the documented change.")
	tick()
	tick()
	setPhase(store.Reviewing)
	post(5, "maintainer", "/steer Keep updates short.")
	tick()
	tick()
	setPhase(store.NeedsInput)
	wait, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	post(6, "daemon-bot", attentionMarker(wait))
	post(7, "maintainer", "/reply Check the acceptance text.")
	tick()
	tick()
	setPhase(store.ReadyToMerge)
	ready, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	post(8, "daemon-bot", attentionMarker(ready))
	post(9, "maintainer", "Is approval still needed?")
	tick()
	tick()
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.ApprovedSHA != "" {
		t.Fatalf("natural conversation approved merge: %+v (%v)", current, err)
	}
	// Simulate the accepted answer returning to the same retained blocker.
	if _, err := db.UpdateTask(ctx, task.ID, current.State, func(current *store.Task) error {
		current.State = store.ReadyToMerge
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	post(10, "stranger", "/approve")
	post(11, "maintainer", "/approve")
	tick()
	tick()
	current, err = db.Task(ctx, task.ID)
	if err != nil || current.State != store.Queued || current.ResumeState != store.Merging || current.ApprovedSHA != "candidate" {
		t.Fatalf("explicit approval did not advance its bound candidate: %+v (%v)", current, err)
	}
	messages, err := db.ListActorMessages(ctx, task.ID, 25)
	want := []store.LeadReply{
		{Message: "Continue the documented change.", Phase: store.Running},
		{Message: "Keep updates short.", Phase: store.Reviewing},
		{Message: "Check the acceptance text.", Phase: store.NeedsInput, AttentionID: &wait.ID},
		{Message: "Is approval still needed?", Phase: store.ReadyToMerge, AttentionID: &ready.ID},
	}
	if err != nil || len(messages) != len(want) || host.posts != 0 {
		t.Fatalf("messages=%d posts=%d err=%v", len(messages), host.posts, err)
	}
	for i, msg := range messages {
		var reply store.LeadReply
		if err := json.Unmarshal(msg.Payload, &reply); err != nil {
			t.Fatal(err)
		}
		if msg.Kind != store.MailboxHumanReply || reply.Channel != ChannelGitHubComment ||
			reply.Message != want[i].Message || reply.Phase != want[i].Phase ||
			(reply.AttentionID == nil) != (want[i].AttentionID == nil) ||
			reply.AttentionID != nil && *reply.AttentionID != *want[i].AttentionID {
			t.Fatalf("message %d = %+v", i, reply)
		}
	}
}
