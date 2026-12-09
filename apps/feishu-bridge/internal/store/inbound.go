package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	actionAttemptSuffix = ":attempt"
	actionOutcomeSuffix = ":outcome"
)

// ActionKey derives the stable durable-plan key for one bot/message action.
func ActionKey(bot, messageID string) string {
	sum := sha256.Sum256([]byte(bot + "\x1f" + messageID))
	return "act:" + hex.EncodeToString(sum[:])
}

// LoadAction returns the immutable payload saved under key, or ErrNotFound.
func (s *Store) LoadAction(ctx context.Context, key string) ([]byte, error) {
	if key == "" {
		return nil, errors.New("action key is required")
	}
	var payload []byte
	err := s.db.QueryRowContext(ctx, "SELECT payload FROM actions WHERE key=?", key).Scan(&payload)
	if err != nil {
		return nil, ifMissing(err)
	}
	return payload, nil
}

// SaveAction inserts an immutable payload. Re-saving the exact same bytes is
// idempotent; a different payload under the same key is ErrConflict
// (first-write-wins, so concurrent deliveries converge).
func (s *Store) SaveAction(ctx context.Context, key string, payload []byte) error {
	if key == "" {
		return errors.New("action key is required")
	}
	if len(payload) == 0 {
		return errors.New("action payload is required")
	}
	return s.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(
			"INSERT INTO actions (key,payload,created_at) VALUES (?,?,?)",
			key, payload, ms(s.now()))
		if err == nil {
			return nil
		}
		if !isUniqueViolation(err) {
			return err
		}
		var existing []byte
		if err := tx.QueryRow("SELECT payload FROM actions WHERE key=?", key).Scan(&existing); err != nil {
			return err
		}
		if string(existing) != string(payload) {
			return fmt.Errorf("%w: action %s already saved with different payload", ErrConflict, key)
		}
		return nil
	})
}

// BeginActionAttempt reserves the sole dispatch of a saved plan. The insert
// must commit before the caller can send the daemon request.
func (s *Store) BeginActionAttempt(ctx context.Context, key string) (bool, error) {
	var acquired bool
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		acquired, err = insertActionRecord(tx, key, actionAttemptSuffix, ms(s.now()))
		return err
	})
	return acquired && err == nil, err
}

// ActionOutcomeRecorded reports whether the plan has a durable outcome.
func (s *Store) ActionOutcomeRecorded(ctx context.Context, key string) (bool, error) {
	_, err := s.LoadAction(ctx, key+actionOutcomeSuffix)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// RecordActionOutcome commits the first outcome and its delivery together.
// If the enqueue fails, the attempt remains and replay can record uncertainty.
func (s *Store) RecordActionOutcome(ctx context.Context, key string, item Outbox) error {
	return s.Change(ctx, func(tx *Tx) error {
		now := s.now()
		inserted, err := insertActionRecord(tx, key, actionOutcomeSuffix, ms(now))
		if err != nil || !inserted {
			return err
		}
		_, err = enqueueOutboxTx(tx, item, now)
		return err
	})
}

// RecordActionOutcomeQuiet commits the first outcome marker without an
// outbox row (issue #417): the accepted action stays durably completed and
// idempotent for replays, but no duplicate success text is scheduled when
// the execution card already owns the status acknowledgement.
func (s *Store) RecordActionOutcomeQuiet(ctx context.Context, key string) error {
	return s.Change(ctx, func(tx *Tx) error {
		inserted, err := insertActionRecord(tx, key, actionOutcomeSuffix, ms(s.now()))
		if err != nil || !inserted {
			return err
		}
		return nil
	})
}

func insertActionRecord(tx *Tx, key, suffix string, createdAt int64) (bool, error) {
	result, err := tx.Exec(`
		INSERT INTO actions (key,payload,created_at)
		SELECT ?, X'', ? FROM actions WHERE key=?
		AND NOT EXISTS (SELECT 1 FROM actions WHERE key=?)
		ON CONFLICT(key) DO NOTHING`,
		key+suffix, createdAt, key, key+actionOutcomeSuffix)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func isUniqueViolation(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "UNIQUE constraint failed") ||
		strings.Contains(err.Error(), "constraint failed"))
}

// Inbound is a durable, deduplicated Feishu event payload awaiting
// processing. The payload is stored on admission so it cannot disappear
// between dedup and application processing.
type Inbound struct {
	EventID   string
	MessageID string
	Bot       string
	Payload   []byte
}

// AdmitInbound atomically inserts a new inbound event, returning false when
// the same bot already saw the event ID or the message ID. Both IDs are
// required so distinct events and messages are never conflated. The
// normalized payload is stored on the row immediately, in the same
// transaction as the dedup decision.
func (s *Store) AdmitInbound(ctx context.Context, in Inbound) (bool, error) {
	switch {
	case in.Bot == "", in.EventID == "", in.MessageID == "":
		return false, errors.New("admit inbound requires bot, event id and message id")
	case len(in.Payload) == 0:
		return false, errors.New("admit inbound requires a durable payload")
	}
	admitted := false
	err := s.Change(ctx, func(tx *Tx) error {
		var seen int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM inbound_events WHERE bot=? AND (event_id=? OR message_id=?)",
			in.Bot, in.EventID, in.MessageID,
		).Scan(&seen); err != nil {
			return err
		}
		if seen > 0 {
			return nil
		}
		_, err := tx.Exec(
			"INSERT INTO inbound_events (bot,event_id,message_id,payload,status,created_at) VALUES (?,?,?,?,?,?)",
			in.Bot, in.EventID, in.MessageID, in.Payload, InboundPending, ms(s.now()),
		)
		if err != nil {
			return err
		}
		admitted = true
		return nil
	})
	return admitted, err
}

// PendingInbound returns unprocessed inbound events, oldest first.
func (s *Store) PendingInbound(ctx context.Context, limit int) ([]Inbound, error) {
	if limit <= 0 {
		return nil, errors.New("limit must be positive")
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT bot,event_id,message_id,payload FROM inbound_events WHERE status=? ORDER BY id LIMIT ?",
		InboundPending, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Inbound
	for rows.Next() {
		var in Inbound
		if err := rows.Scan(&in.Bot, &in.EventID, &in.MessageID, &in.Payload); err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// CompleteInbound marks an inbound event processed while retaining the row
// for dedup: bot, event id, message id and status survive, but the raw
// payload is atomically erased to an empty blob and the action plan,
// attempt and outcome records for the same bot/message are deleted.
// Repeated ACKs of an already completed event stay ErrNotFound.
func (s *Store) CompleteInbound(ctx context.Context, bot, eventID string) error {
	if bot == "" || eventID == "" {
		return errors.New("complete inbound requires bot and event id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		var messageID string
		err := tx.QueryRow(
			"SELECT message_id FROM inbound_events WHERE bot=? AND event_id=? AND status=?",
			bot, eventID, InboundPending).Scan(&messageID)
		if err != nil {
			return ifMissing(err)
		}
		result, err := tx.Exec(
			"UPDATE inbound_events SET status=?, payload=X'' WHERE bot=? AND event_id=? AND status=?",
			InboundComplete, bot, eventID, InboundPending)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil {
			return err
		} else if affected == 0 {
			return ErrNotFound
		}
		key := ActionKey(bot, messageID)
		_, err = tx.Exec("DELETE FROM actions WHERE key IN (?,?,?)",
			key, key+actionAttemptSuffix, key+actionOutcomeSuffix)
		return err
	})
}
