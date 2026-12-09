package store

import (
	"context"
	"database/sql"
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
	return s.AdmitInboundObserved(ctx, in, nil)
}

// AdmitInboundObserved admits the inbound event and, when obs carries topic
// aliases, records the durable topic-timeline evidence (issue #417) in the
// same transaction. A failed evidence insert rolls the admission back, so a
// redelivered event re-admits both atomically and inbox consumption can
// never observe a newly admitted event without its evidence — the gap the
// prior two-step admission left behind (a dedup row without timeline
// evidence could never be healed, because the redelivery took the early
// duplicate return). One observation instant, stamped inside the
// transaction, lands on both rows; the normalized Feishu server creation
// time and both topic aliases ride along unchanged. obs.CreatedAt is
// ignored in favour of that shared instant. A nil obs, or one without any
// topic alias, keeps the original alias-free admission behavior: no
// evidence row, no extra failure surface.
//
// The dedup identity is unchanged (bot + event ID or message ID). A
// duplicate redelivery whose stored row carries the same event AND message
// identity may repair evidence that the legacy two-step admission lost:
// the topic row is inserted once, keeping the stored admission instant as
// its local observation time — the redelivery instant is not evidence of
// the original receipt — while the redelivery's own normalized Feishu
// server time provides the comparable creation fact. Existing observations
// are never rewritten (first-write-wins), a completed event is never
// re-enqueued or re-admitted, and a repeated event ID carrying a different
// message ID never invents an observation.
func (s *Store) AdmitInboundObserved(ctx context.Context, in Inbound, obs *TopicMessage) (bool, error) {
	switch {
	case in.Bot == "", in.EventID == "", in.MessageID == "":
		return false, errors.New("admit inbound requires bot, event id and message id")
	case len(in.Payload) == 0:
		return false, errors.New("admit inbound requires a durable payload")
	}
	if obs != nil {
		switch {
		case obs.Bot == "", obs.ChatID == "", obs.MessageID == "":
			return false, errors.New("topic message requires bot, chat id and message id")
		case obs.Bot != in.Bot, obs.MessageID != in.MessageID:
			return false, errors.New("inbound observation must carry the admitted bot and message identity")
		case obs.RootID == "" && obs.ThreadID == "":
			// No topic aliases: nothing comparable to record, so the call
			// keeps the original admission behavior without evidence.
			obs = nil
		}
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
			if obs != nil {
				return repairInboundEvidenceTx(tx, in.Bot, in.EventID, in.MessageID, obs)
			}
			return nil
		}
		now := s.now()
		if _, err := tx.Exec(
			"INSERT INTO inbound_events (bot,event_id,message_id,payload,status,created_at) VALUES (?,?,?,?,?,?)",
			in.Bot, in.EventID, in.MessageID, in.Payload, InboundPending, ms(now),
		); err != nil {
			return err
		}
		admitted = true
		if obs == nil {
			return nil
		}
		return insertTopicMessageTx(tx, obs.Bot, obs.ChatID, obs.RootID, obs.ThreadID,
			obs.MessageID, topicCardFlag(obs.Card), obs.Source, ms(now), topicRemoteMS(obs.RemoteCreatedAt))
	})
	return admitted, err
}

// repairInboundEvidenceTx re-records timeline evidence that the legacy
// two-step admission lost (issue #417 review): the redelivered event must
// match the stored row on bot, event ID and message ID before anything is
// inserted, so a repeated event ID for a different message — or a duplicate
// by message ID under a new event ID — invents no observation. The stored
// admission instant stays the local observation time and the stored
// admission row itself is left untouched: first-write-wins observations are
// never rewritten and a completed event is never re-enqueued or resurrected.
func repairInboundEvidenceTx(tx *Tx, bot, eventID, messageID string, obs *TopicMessage) error {
	var storedMessageID string
	var admittedAt int64
	err := tx.QueryRow(
		"SELECT message_id, created_at FROM inbound_events WHERE bot=? AND event_id=?",
		bot, eventID,
	).Scan(&storedMessageID, &admittedAt)
	if errors.Is(err, sql.ErrNoRows) {
		// Duplicate by message ID under a different event ID: not the same
		// event, so nothing is observed here.
		return nil
	}
	if err != nil {
		return err
	}
	if storedMessageID != messageID {
		// The event ID was stored with a different message: no observation.
		return nil
	}
	return insertTopicMessageTx(tx, obs.Bot, obs.ChatID, obs.RootID, obs.ThreadID,
		obs.MessageID, topicCardFlag(obs.Card), obs.Source, admittedAt, topicRemoteMS(obs.RemoteCreatedAt))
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
