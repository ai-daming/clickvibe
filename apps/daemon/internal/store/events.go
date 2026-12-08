package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

type Event struct {
	ID        int64
	Type      string
	TaskID    string
	RunID     *int64
	Payload   json.RawMessage
	CreatedAt time.Time
}

func (tx *Tx) Event(eventType, taskID string, payload any) error {
	if err := tx.insertEvent(eventType, taskID, nil, payload); err != nil {
		return err
	}
	if eventType == "task.updated" {
		tx.signalTask(taskID)
	}
	return nil
}

// RunEvent persists an event bound to a specific run within the current
// transaction (durable publication on commit).
func (tx *Tx) RunEvent(eventType, taskID string, runID int64, payload any) error {
	return tx.insertEvent(eventType, taskID, &runID, payload)
}

func (tx *Tx) insertEvent(eventType, taskID string, runID *int64, payload any) error {
	return tx.insertEventAt(eventType, taskID, runID, payload, time.Now().UTC())
}

func (tx *Tx) insertEventAt(eventType, taskID string, runID *int64, payload any, createdAt time.Time) error {
	data, err := encode(payload)
	if err != nil {
		return err
	}
	result, err := tx.Exec("INSERT INTO api_events(type, task_id, run_id, payload_json, created_at) VALUES (?,?,?,?,?)",
		eventType, taskID, runID, data, ns(createdAt))
	if err != nil {
		return err
	}
	eventID, err := result.LastInsertId()
	if err != nil {
		return err
	}
	_, err = tx.Exec("DELETE FROM api_events WHERE id<=?", eventID-int64(tx.retention))
	return err
}

func (s *Store) AppendEvent(ctx context.Context, eventType, taskID string, payload any) error {
	return s.Change(ctx, func(tx *Tx) error {
		return tx.Event(eventType, taskID, payload)
	})
}

// AppendRunEvent durably publishes a run-scoped event.
func (s *Store) AppendRunEvent(ctx context.Context, eventType, taskID string, runID int64, payload any) error {
	return s.Change(ctx, func(tx *Tx) error {
		return tx.RunEvent(eventType, taskID, runID, payload)
	})
}

func (s *Store) Events(ctx context.Context, after int64) (events []Event, latest int64, resync bool, err error) {
	err = s.Change(ctx, func(tx *Tx) error {
		var oldest int64
		err := tx.QueryRow("SELECT COALESCE(MIN(id),0), COALESCE(MAX(id),0) FROM api_events").Scan(&oldest, &latest)
		if err != nil {
			return err
		}
		if after > latest || after < oldest-1 {
			resync = true
			return nil
		}
		rows, err := tx.Query(`SELECT id, type, task_id, run_id, payload_json, created_at FROM api_events
			WHERE id>? ORDER BY id LIMIT 250`, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var event Event
			var created int64
			var payload string
			var runID sql.NullInt64
			err = rows.Scan(&event.ID, &event.Type, &event.TaskID, &runID, &payload, &created)
			if err != nil {
				return err
			}
			if runID.Valid {
				id := runID.Int64
				event.RunID = &id
			}
			event.Payload, event.CreatedAt = json.RawMessage(payload), fromNS(created)
			events = append(events, event)
		}
		return rows.Err()
	})
	return
}
