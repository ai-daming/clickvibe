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

// mailboxHumanReply enqueues one typed LeadReply mailbox message to the task's
// Lead, mirroring the HITL natural-reply path without its channel wiring.
func mailboxHumanReply(t *testing.T, db *Store, taskID string, reply LeadReply) {
	t.Helper()
	payload, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.EnqueueActorMessage(t.Context(), ActorMessage{
		TaskID: taskID, ToActorID: LeadActorID(taskID),
		Kind: MailboxHumanReply, Payload: payload,
	})
	if err != nil {
		t.Fatalf("enqueue human reply: %v", err)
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

// TestResolvedRepliesCoversMailboxHumanReplies pins the privacy invariant:
// the audit reply history must include durable mailbox-only human replies —
// typed human_reply payloads with a phase and non-empty message, including
// dialogue linked to a retained Attention. Legacy duplicates are excluded
// when the Attention already records the identical resolved reply.
func TestResolvedRepliesCoversMailboxHumanReplies(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := t.Context()
	task := seedLeadMailboxTask(t, db, "test/mailbox-replies")

	const (
		mailboxReply = "mailbox steer reply that audit must redact"
		legacyReply  = "legacy attention reply already in history"
	)
	mailboxHumanReply(t, db, task.ID, LeadReply{Message: mailboxReply, Phase: "reviewing"})
	// Legacy untyped entry: no phase field → must not duplicate.
	legacyPayload, err := json.Marshal(map[string]string{"text": legacyReply})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueActorMessage(ctx, ActorMessage{
		TaskID: task.ID, ToActorID: LeadActorID(task.ID),
		Kind: MailboxHumanReply, Payload: legacyPayload,
	}); err != nil {
		t.Fatal(err)
	}
	// A legacy resolved Attention and its mailbox link represent one reply.
	resolveReply(t, db, ctx, task.ID, legacyReply)
	var attention Attention
	if err := db.Change(ctx, func(tx *Tx) error {
		var err error
		attention, err = tx.LatestAttention(task.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	linkedPayload, err := json.Marshal(LeadReply{Message: legacyReply, Phase: NeedsInput, AttentionID: &attention.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueActorMessage(ctx, ActorMessage{
		TaskID: task.ID, ToActorID: LeadActorID(task.ID),
		Kind: MailboxHumanReply, Payload: linkedPayload,
	}); err != nil {
		t.Fatal(err)
	}

	replies, err := db.ResolvedReplies(ctx, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 2 || replies[0] != legacyReply || replies[1] != mailboxReply {
		t.Fatalf("reply history = %q, want attention reply + mailbox reply once each", replies)
	}

	// A sibling task's Lead mailbox never leaks in.
	sibling := seedLeadMailboxTask(t, db, "test/mailbox-sibling")
	mailboxHumanReply(t, db, sibling.ID, LeadReply{Message: "sibling private reply", Phase: "reviewing"})
	if replies, err = db.ResolvedReplies(ctx, task.ID, 10); err != nil || len(replies) != 2 {
		t.Fatalf("cross-task read = %q (err=%v), want sibling reply excluded", replies, err)
	}

	// Bounded, newest-first across both sources.
	if replies, err = db.ResolvedReplies(ctx, task.ID, 1); err != nil || len(replies) != 1 || replies[0] != legacyReply {
		t.Fatalf("bounded read = %q (err=%v), want newest reply only", replies, err)
	}

	// The transaction-scoped read shares the same envelope contract.
	if err := db.Change(ctx, func(tx *Tx) error {
		replies, err = tx.ResolvedReplies(ctx, task.ID, 10)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(replies) != 2 || replies[0] != legacyReply || replies[1] != mailboxReply {
		t.Fatalf("tx reply history = %q, want the same union", replies)
	}
}
