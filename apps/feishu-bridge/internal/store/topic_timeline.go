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
	// Card marks an execution-card anchor creation. Later PATCH receipts of
	// the same message are never recorded, so the card's timeline position
	// stays at its original creation. Every other delivered message — text
	// replies, attention cards (with their text fallbacks), intake cards —
	// records Card=0: they are visible conversation.
	Card bool
	// Source distinguishes bot-delivered rows (recorded at outbox
	// completion, ordered by delivery) from inbound admissions (recorded at
	// Feishu receipt): only inbound rows may be compared against the
	// anchor's dispatch attempt when the position is known.
	Source    string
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
		return insertTopicMessageTx(tx, m.Bot, m.ChatID, m.RootID, m.ThreadID, m.MessageID, card, m.Source, ms(m.CreatedAt))
	})
}

func insertTopicMessageTx(tx *Tx, bot, chatID, rootID, threadID, messageID string, card int, source string, createdAt int64) error {
	_, err := tx.Exec(
		"INSERT INTO topic_messages (bot,chat_id,root_id,thread_id,message_id,card,source,created_at)"+
			" VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(bot, message_id) DO NOTHING",
		bot, chatID, rootID, threadID, messageID, card, source, createdAt)
	return err
}

// TopicVisibleMessageBelowCard reports whether the Bridge has durable
// evidence of a visible non-progress message delivered into the same topic
// AFTER the given card message — the signal that an in-place card PATCH
// would jump above newer conversation. anchor is the card's outbox anchor
// row: its message receipt locates the recorded position, and — for anchors
// delivered before this table existed or completed after an admission — its
// first dispatch attempt is the safe baseline: any visible message observed
// at or after that instant is defensibly below the card. An anchor without a receipt was
// never posted, so nothing can sit below it and no evidence is invented.
// Messages the Bridge never observed remain unobservable: they leave no
// row and keep in-place patching allowed. Both topic aliases are probed
// through dedicated covering indexes; lookups are exact index hits — no
// per-row JSON inspection and no unbounded scan.
func (s *Store) TopicVisibleMessageBelowCard(ctx context.Context, bot, chatID, rootID, threadID, cardMessageID string, anchor Outbox) (bool, error) {
	if anchor.MessageID == "" {
		// Never posted: the card has no timeline position at all.
		return false, nil
	}
	return topicVisibleBelow(ctx, s.db, bot, chatID, rootID, threadID, cardMessageID, anchor)
}

// rowQuerier abstracts the one-cell query used by the probe so the claim
// transaction and direct reads share the same logic.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func topicVisibleBelow(ctx context.Context, q rowQuerier, bot, chatID, rootID, threadID, cardMessageID string, anchor Outbox) (bool, error) {
	if bot == "" || chatID == "" || (rootID == "" && threadID == "") {
		return false, nil
	}
	// A recorded position is authoritative: only rows above it count, and
	// the created-at fallback never runs (a known position with no rows
	// above it is a definitive "nothing below").
	if cardMessageID != "" {
		var position int64
		err := q.QueryRowContext(ctx,
			"SELECT id FROM topic_messages WHERE bot=? AND message_id=?", bot, cardMessageID).Scan(&position)
		if errors.Is(err, sql.ErrNoRows) {
			// fall through to the baseline probe below
		} else if err != nil {
			return false, err
		} else {
			var one int
			if rootID != "" {
				if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowQuery("root_id"),
					bot, chatID, rootID, bot, cardMessageID), &one); done || err != nil {
					return done, err
				}
			}
			if threadID != "" {
				if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowQuery("thread_id"),
					bot, chatID, threadID, bot, cardMessageID), &one); done || err != nil {
					return done, err
				}
			}
			// Inbound admissions recorded between the card's dispatch
			// attempt and its local completion sit at a lower id while being
			// below the card remotely: their receipt instant outranks the
			// position. Bot-delivered rows keep the completion stream's
			// delivery order, so their recorded created_at is never compared
			// here.
			if !anchor.FirstAttemptAt.IsZero() {
				cutoff := ms(anchor.FirstAttemptAt)
				if rootID != "" {
					if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowInboundQuery("root_id"),
						bot, chatID, rootID, cutoff), &one); done || err != nil {
						return done, err
					}
				}
				if threadID != "" {
					if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowInboundQuery("thread_id"),
						bot, chatID, threadID, cutoff), &one); done || err != nil {
						return done, err
					}
				}
			}
			return false, nil
		}
	}
	// Position unknown (a pre-#417 anchor or a completion recorded after an
	// admission): the anchor's first dispatch attempt is the safe baseline —
	// every visible message observed at or after it is defensibly below the
	// card.
	if !anchor.FirstAttemptAt.IsZero() {
		cutoff := ms(anchor.FirstAttemptAt)
		var one int
		if rootID != "" {
			if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowByTimeQuery("root_id"),
				bot, chatID, rootID, cutoff), &one); done || err != nil {
				return done, err
			}
		}
		if threadID != "" {
			if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowByTimeQuery("thread_id"),
				bot, chatID, threadID, cutoff), &one); done || err != nil {
				return done, err
			}
		}
	}
	return false, nil
}

func scanProbe(row *sql.Row, one *int) (bool, error) {
	err := row.Scan(one)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

// topicBelowQuery renders the shared alias probe. The scalar subquery is an
// exact (bot, message_id) unique-index lookup; the outer probe walks only
// the named alias index for visible (card=0) rows above that position.
func topicBelowQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.id > (SELECT c.id FROM topic_messages c WHERE c.bot=? AND c.message_id=?) LIMIT 1"
}

// topicBelowInboundQuery supplements a known position with the acceptance
// race: an inbound admission observed at or after the card's dispatch
// attempt (same-millisecond ties count as below, the conservative
// direction) is below the delivered card even when its recorded id landed
// before the card's completion.
func topicBelowInboundQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.source='inbound' AND t.created_at >= ? LIMIT 1"
}

// topicBelowByTimeQuery renders the fallback probe for anchors whose
// timeline position is unknown: a visible row observed strictly after the
// anchor's enqueue instant is below the delivered card.
func topicBelowByTimeQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.created_at >= ? LIMIT 1"
}
