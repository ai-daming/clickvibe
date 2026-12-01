package store

import (
	"context"
	"encoding/json"
	"time"
)

type Event struct {
	ID        int64
	Type      string
	TaskID    string
	Payload   json.RawMessage
	CreatedAt time.Time
}

func (tx *Tx) Event(eventType, taskID string, payload any) error {
	data, err := encode(payload)
	if err != nil {
		return err
	}
	result, err := tx.Exec("INSERT INTO api_events(type, task_id, payload_json, created_at) VALUES (?,?,?,?)",
		eventType, taskID, data, ns(time.Now().UTC()))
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
		rows, err := tx.Query(`SELECT id, type, task_id, payload_json, created_at FROM api_events
			WHERE id>? ORDER BY id LIMIT 250`, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var event Event
			var created int64
			var payload string
			err = rows.Scan(&event.ID, &event.Type, &event.TaskID, &payload, &created)
			if err != nil {
				return err
			}
			event.Payload, event.CreatedAt = json.RawMessage(payload), fromNS(created)
			events = append(events, event)
		}
		return rows.Err()
	})
	return
}
