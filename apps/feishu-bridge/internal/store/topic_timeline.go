package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// TopicMessage is one durably observed message of a bound chat topic: the
// local evidence a later execution-card PATCH consults before editing a
// card in place (issue #417). Rows are insert-once per (bot, message_id):
// replays and redeliveries never create a second timeline position.
type TopicMessage struct {
	Bot       string
	ChatID    string
	RootID    string // topic root alias (the "om_..." root message id)
	ThreadID  string // topic thread alias (the "ot_..." thread id)
	MessageID string
	// Card marks a card-anchor creation. Later PATCH receipts of the same
	// message are never recorded, so the card's timeline position stays at
	// its original creation. Visible non-progress messages record Card=0.
	Card      bool
	CreatedAt time.Time
}

// RecordTopicMessage durably inserts one observed topic message. Recording
// the same bot message again is a no-op; a message already known under a
// different topic alias keeps its first observation (first-write-wins).
func (s *Store) RecordTopicMessage(ctx context.Context, m TopicMessage) error {
	switch {
	case m.Bot == "", m.ChatID == "", m.MessageID == "":
		return errors.New("topic message requires bot, chat id and message id")
	}
	card := 0
	if m.Card {
		card = 1
	}
	return s.Change(ctx, func(tx *Tx) error {
		return insertTopicMessageTx(tx, m.Bot, m.ChatID, m.RootID, m.ThreadID, m.MessageID, card, ms(m.CreatedAt))
	})
}

func insertTopicMessageTx(tx *Tx, bot, chatID, rootID, threadID, messageID string, card int, createdAt int64) error {
	_, err := tx.Exec(
		"INSERT INTO topic_messages (bot,chat_id,root_id,thread_id,message_id,card,created_at)"+
			" VALUES (?,?,?,?,?,?,?) ON CONFLICT(bot, message_id) DO NOTHING",
		bot, chatID, rootID, threadID, messageID, card, createdAt)
	return err
}

// TopicVisibleMessageBelowCard reports whether the Bridge has durable
// evidence of a visible non-progress message delivered into the same topic
// AFTER the given card message — the signal that an in-place card PATCH
// would jump above newer conversation. The card position is looked up by
// its Feishu message id; an unknown id (an anchor delivered by an older
// binary before this table existed, or a message the Bridge never observed)
// yields false: no evidence, patch allowed. Both topic aliases are probed
// through dedicated covering indexes and the position lookup is an exact
// unique-index hit — no per-row JSON inspection and no unbounded scan.
func (s *Store) TopicVisibleMessageBelowCard(ctx context.Context, bot, chatID, rootID, threadID, cardMessageID string) (bool, error) {
	switch {
	case bot == "", chatID == "", cardMessageID == "":
		return false, nil
	case rootID == "" && threadID == "":
		return false, nil
	}
	var one int
	if rootID != "" {
		err := s.db.QueryRowContext(ctx, topicBelowQuery("root_id"),
			bot, chatID, rootID, bot, cardMessageID).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	if threadID != "" {
		err := s.db.QueryRowContext(ctx, topicBelowQuery("thread_id"),
			bot, chatID, threadID, bot, cardMessageID).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	return false, nil
}

// topicBelowQuery renders the shared alias probe. The scalar subquery is an
// exact (bot, message_id) unique-index lookup; the outer probe walks only
// the named alias index for visible (card=0) rows above that position.
func topicBelowQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.id > (SELECT c.id FROM topic_messages c WHERE c.bot=? AND c.message_id=?) LIMIT 1"
}
