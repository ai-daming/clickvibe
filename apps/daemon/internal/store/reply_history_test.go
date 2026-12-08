package store

import (
	"encoding/json"
	"testing"
)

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
// typed human_reply payloads with a phase, no attention_id, and a non-empty
// message — while excluding legacy untyped mailbox entries and typed
// attention-linked replies (both already represented by the attention
// branch) so nothing duplicates.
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
	// Typed attention-linked reply: carries attention_id → must not duplicate.
	linked := LeadReply{Message: "attention-linked reply", Phase: "reviewing"}
	linkedPayload, err := json.Marshal(linked)
	if err != nil {
		t.Fatal(err)
	}
	attentionID := int64(42)
	linkedPayload, err = json.Marshal(struct {
		Message     string `json:"message"`
		Phase       string `json:"phase"`
		AttentionID int64  `json:"attention_id"`
	}{linked.Message, linked.Phase, attentionID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueActorMessage(ctx, ActorMessage{
		TaskID: task.ID, ToActorID: LeadActorID(task.ID),
		Kind: MailboxHumanReply, Payload: linkedPayload,
	}); err != nil {
		t.Fatal(err)
	}
	// A resolved attention with a response is the classic history entry.
	resolveReply(t, db, ctx, task.ID, legacyReply)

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
