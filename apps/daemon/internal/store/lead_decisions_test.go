package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestLeadDecisionUpgradeFromV14(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "prior.sqlite")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	task := seedLeadMailboxTask(t, db, "test/old-lead")
	leadID := LeadActorID(task.ID)
	old := ActorTurn{TaskID: task.ID, ActorID: leadID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.StartActorTurn(&old, nil); err != nil {
			return err
		}
		actor, err := tx.Actor(task.ID, leadID)
		if err != nil {
			return err
		}
		old.Status, actor.State = TurnDone, ActorIdle
		if err := tx.FinishActorTurn(&old, actor); err != nil {
			return err
		}
		// Keep only v14 structures before opening with the new binary.
		_, err = tx.Exec(`DROP TABLE lead_public_replies;
            DROP TABLE github_task_comment_receipts;
			ALTER TABLE lead_github_edits DROP COLUMN authorization_turn_id;
			ALTER TABLE lead_github_edits DROP COLUMN repo;
			DROP TABLE attention_comment_receipts;
			DROP TABLE lead_turn_inputs;
			DROP TABLE lead_decisions;
			PRAGMA user_version=14;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.UnsettledLeadDecision(ctx, task.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy settlement was inferred as an active decision: %v", err)
	}
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("migrated version=%d (%v)", version, err)
	}
	turn := ActorTurn{TaskID: task.ID, ActorID: leadID, TriggerKind: "human_input"}
	var ids []int64
	if err := db.Change(ctx, func(tx *Tx) error {
		for range 2 {
			msg, err := tx.EnqueueActorMessage(ActorMessage{
				TaskID: task.ID, ToActorID: leadID, Kind: MailboxHumanReply, Payload: json.RawMessage(`{"message":"fixture input"}`),
			})
			if err != nil {
				return err
			}
			ids = append(ids, msg.ID)
		}
		return tx.StartActorTurn(&turn, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.DeliverLeadTurnInputs(turn, []int64{ids[1], ids[0]})
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("unordered input accepted: %v", err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.DeliverLeadTurnInputs(turn, ids); err != nil {
			return err
		}
		actor, err := tx.Actor(task.ID, leadID)
		if err != nil {
			return err
		}
		turn.Status, actor.State = TurnDone, ActorIdle
		if err := tx.FinishActorTurn(&turn, actor); err != nil {
			return err
		}
		return tx.AcceptLeadDecision(LeadDecision{
			TaskID: task.ID, TurnID: turn.ID, Action: "answer", Status: LeadDecisionCompleted,
			Decision: json.RawMessage(`{"private":"fixture"}`), Outcome: Running,
		}, "Public fixture reply")
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		input, err := tx.LeadTurnInputs(task.ID, turn.ID)
		if err != nil {
			return err
		}
		if len(input) != 2 || input[0].ID != ids[0] || input[1].ID != ids[1] || turn.ResumedFrom == nil || *turn.ResumedFrom != old.ID {
			t.Fatalf("lost turn linkage: input=%+v resumed-from=%v", input, turn.ResumedFrom)
		}
		same, err := tx.LeadDecision(task.ID, turn.ID)
		if err != nil {
			return err
		}
		return tx.AcceptLeadDecision(same, "Duplicate")
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate accepted: %v", err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	replies, actions := 0, 0
	for _, event := range events {
		if event.Type == "task.lead_reply" {
			replies++
		}
		if event.Type == "task.lead_action" {
			actions++
		}
	}
	if replies != 1 || actions != 1 {
		t.Fatalf("event count after duplicate: replies=%d actions=%d", replies, actions)
	}
}
