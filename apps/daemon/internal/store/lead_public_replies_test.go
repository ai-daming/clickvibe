package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func acceptFixtureReply(tx *Tx, taskID, text string) (int64, error) {
	lead := LeadActorID(taskID)
	turn := ActorTurn{TaskID: taskID, ActorID: lead, TriggerKind: "human_input"}
	if err := tx.StartActorTurn(&turn, nil); err != nil {
		return 0, err
	}
	actor, err := tx.Actor(taskID, lead)
	if err != nil {
		return 0, err
	}
	turn.Status, actor.State = TurnDone, ActorIdle
	if err := tx.FinishActorTurn(&turn, actor); err != nil {
		return 0, err
	}
	return turn.ID, tx.AcceptLeadDecision(LeadDecision{
		TaskID: taskID, TurnID: turn.ID, Action: "answer", Status: LeadDecisionCompleted,
		Decision: json.RawMessage(`{"summary":"private verdict"}`),
	}, text)
}

func TestLeadPublicReplyBackfillFromV15AndV16(t *testing.T) {
	for _, version := range []int{15, 16} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "daemon.sqlite")
			legacy := openStorePath(t, path)
			task := seedLeadMailboxTask(t, legacy, "fixture/reply")
			other := seedLeadMailboxTask(t, legacy, "fixture/other")
			var keptID, eventTime int64
			if err := legacy.Change(ctx, func(tx *Tx) error {
				kept, err := acceptFixtureReply(tx, task.ID, "Verbatim safe reply")
				if err != nil {
					return err
				}
				keptID = kept
				lost, err := acceptFixtureReply(tx, task.ID, "Evicted reply")
				if err != nil {
					return err
				}
				malformed, err := acceptFixtureReply(tx, task.ID, "Malformed event")
				if err != nil {
					return err
				}
				if _, err := acceptFixtureReply(tx, other.ID, "Other task reply"); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM api_events WHERE type='task.lead_reply' AND run_id=?`, lost); err != nil {
					return err
				}
				if _, err := tx.Exec(`UPDATE api_events SET payload_json='{' WHERE type='task.lead_reply' AND run_id=?`, malformed); err != nil {
					return err
				}
				if err := tx.QueryRow(`SELECT created_at FROM api_events WHERE type='task.lead_reply' AND run_id=?`, kept).Scan(&eventTime); err != nil {
					return err
				}
				if _, err := tx.Exec("DROP TABLE lead_public_replies"); err != nil {
					return err
				}
				if version == 15 {
					if _, err := tx.Exec(`DROP TABLE github_task_comment_receipts;
						ALTER TABLE lead_github_edits DROP COLUMN authorization_turn_id;
						ALTER TABLE lead_github_edits DROP COLUMN repo;`); err != nil {
						return err
					}
				}
				_, err = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", version))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := legacy.Close(); err != nil {
				t.Fatal(err)
			}
			upgraded := openStorePath(t, path)
			if err := upgraded.Change(ctx, func(tx *Tx) error {
				replies, err := tx.AcceptedLeadReplies(task.ID)
				if err != nil {
					return err
				}
				want := AcceptedLeadReply{LeadReplyEvent: LeadReplyEvent{
					TaskID: task.ID, TurnID: keptID, DecisionID: keptID, Status: "answer", Text: "Verbatim safe reply",
				}, AcceptedAt: fromNS(eventTime)}
				if len(replies) != 1 || replies[0] != want {
					t.Fatalf("v%d migrated replies = %+v, want %+v", version, replies, want)
				}
				sibling, err := tx.AcceptedLeadReplies(other.ID)
				if err != nil {
					return err
				}
				if len(sibling) != 1 || sibling[0].TaskID != other.ID || sibling[0].Text != "Other task reply" {
					t.Fatalf("sibling scope = %+v", sibling)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			snapshots := snapshotPaths(t, path)
			if len(snapshots) != 1 {
				t.Fatalf("migration backup count = %d", len(snapshots))
			}
			backup, err := sql.Open("sqlite", snapshots[0])
			if err != nil {
				t.Fatal(err)
			}
			defer backup.Close()
			var restoredVersion, publicTable, oldDecisions int
			if err := backup.QueryRow("PRAGMA user_version").Scan(&restoredVersion); err != nil {
				t.Fatal(err)
			}
			if err := backup.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='lead_public_replies'").Scan(&publicTable); err != nil {
				t.Fatal(err)
			}
			if err := backup.QueryRow("SELECT COUNT(*) FROM lead_decisions").Scan(&oldDecisions); err != nil {
				t.Fatal(err)
			}
			if restoredVersion != version || publicTable != 0 || oldDecisions != 4 {
				t.Fatalf("legacy snapshot = version %d, public tables %d, decisions %d", restoredVersion, publicTable, oldDecisions)
			}
			t.Logf("v%d to v17: retained task reply=1, evicted or invalid=0, original backup decisions=%d", version, oldDecisions)
		})
	}
}

func TestAcceptedLeadRepliesBoundAndTransactional(t *testing.T) {
	db := openTestStore(t, 8)
	ctx := t.Context()
	task := seedLeadMailboxTask(t, db, "fixture/bounded")
	other := seedLeadMailboxTask(t, db, "fixture/sibling")
	aborted := errors.New("abort acceptance")
	var rolledBackTurn int64
	if err := db.Change(ctx, func(tx *Tx) error {
		var err error
		rolledBackTurn, err = acceptFixtureReply(tx, task.ID, "rolled back")
		if err != nil {
			return err
		}
		return aborted
	}); !errors.Is(err, aborted) {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		replies, err := tx.AcceptedLeadReplies(task.ID)
		if err != nil || len(replies) != 0 {
			t.Fatalf("rolled-back public replies = %v (%v)", replies, err)
		}
		if _, err := tx.LeadDecision(task.ID, rolledBackTurn); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rolled-back decision returned %v", err)
		}
		var emitted int
		if err := tx.QueryRow("SELECT COUNT(*) FROM api_events WHERE type='task.lead_reply' AND task_id=?", task.ID).Scan(&emitted); err != nil || emitted != 0 {
			t.Fatalf("rolled-back SSE replies = %d (%v)", emitted, err)
		}
		for i := range 251 {
			if _, err := acceptFixtureReply(tx, task.ID, fmt.Sprint(i)); err != nil {
				return err
			}
		}
		_, err = acceptFixtureReply(tx, other.ID, "sibling")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		replies, err := tx.AcceptedLeadReplies(task.ID)
		if err != nil {
			return err
		}
		if len(replies) != 250 {
			t.Fatalf("bounded reply count = %d, want 250", len(replies))
		}
		for i, reply := range replies {
			if reply.TaskID != task.ID || reply.Text != fmt.Sprint(i+1) {
				t.Fatalf("reply %d scoped/order mismatch: %+v", i, reply)
			}
		}
		var sseAt int64
		last := replies[len(replies)-1]
		if err := tx.QueryRow("SELECT created_at FROM api_events WHERE type='task.lead_reply' AND run_id=?", last.TurnID).Scan(&sseAt); err != nil {
			return err
		}
		if last.AcceptedAt != fromNS(sseAt) {
			t.Fatalf("accepted time differs from SSE timestamp: %v vs. %v", last.AcceptedAt, fromNS(sseAt))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
