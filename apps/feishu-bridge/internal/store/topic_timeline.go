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
	// RemoteCreatedAt is the Feishu server creation time of the message —
	// the normalized CreateTime of an inbound event or the create receipt's
	// create_time — when authoritatively known; zero keeps the row on its
	// local observation instant alone. Only server facts are ever compared
	// against other server facts (issue #417 review): local clocks never
	// order a card against a user message.
	RemoteCreatedAt time.Time
}

// RecordTopicMessage durably inserts one observed topic message. Recording
// the same bot message again is a no-op; a message already known under a
// different topic alias keeps its first observation (first-write-wins).
func (s *Store) RecordTopicMessage(ctx context.Context, m TopicMessage) error {
	switch {
	case m.Bot == "", m.ChatID == "", m.MessageID == "":
		return errors.New("topic message requires bot, chat id and message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		return insertTopicMessageTx(tx, m.Bot, m.ChatID, m.RootID, m.ThreadID, m.MessageID,
			topicCardFlag(m.Card), m.Source, ms(m.CreatedAt), topicRemoteMS(m.RemoteCreatedAt))
	})
}

// topicCardFlag encodes the card anchor marker; every non-card row is 0.
func topicCardFlag(card bool) int {
	if card {
		return 1
	}
	return 0
}

// topicRemoteMS encodes the comparable Feishu server creation fact; a zero
// time keeps the row on its local observation instant alone.
func topicRemoteMS(remote time.Time) int64 {
	if remote.IsZero() {
		return 0
	}
	return ms(remote)
}

func insertTopicMessageTx(tx *Tx, bot, chatID, rootID, threadID, messageID string, card int, source string, createdAt, remoteCreatedAt int64) error {
	_, err := tx.Exec(
		"INSERT INTO topic_messages (bot,chat_id,root_id,thread_id,message_id,card,source,created_at,remote_created_at)"+
			" VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(bot, message_id) DO NOTHING",
		bot, chatID, rootID, threadID, messageID, card, source, createdAt, remoteCreatedAt)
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
//
// Ordering evidence prefers comparable authoritative creation facts (issue
// #417 review): when the card's create receipt carried the Feishu server
// creation time and an inbound row carries its own, the comparison is
// definitive in both directions — a message the server created before the
// card is above it even when its admission landed between a failed first
// attempt and the successful retry that recovered the card through the
// stable UUID. Without a server fact on either side, the probe keeps the
// conservative dispatch baseline (admissions at or after the first attempt
// count as below); genuinely unprovable orderings therefore never patch in
// place, at the cost of an occasional bottom card instead of a PATCH.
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
		var position, cardRemoteAt int64
		err := q.QueryRowContext(ctx,
			"SELECT id, remote_created_at FROM topic_messages WHERE bot=? AND message_id=?", bot, cardMessageID).Scan(&position, &cardRemoteAt)
		if errors.Is(err, sql.ErrNoRows) {
			// fall through to the baseline probe below
		} else if err != nil {
			return false, err
		} else {
			var one int
			// Observation order (the timeline id) decides rows without a
			// comparable server fact: outbox deliveries and admission-only
			// inbound rows. When the card carries its server creation time,
			// inbound rows with their own are excluded here — the server
			// comparison below decides them in both directions regardless of
			// observation order, so a callback that lands after the card's
			// completion can no longer freeze the card for a message the
			// server created before it.
			observationQuery := topicBelowQuery
			if cardRemoteAt > 0 {
				observationQuery = topicBelowObservedQuery
			}
			if rootID != "" {
				if done, err := scanProbe(q.QueryRowContext(ctx, observationQuery("root_id"),
					bot, chatID, rootID, bot, cardMessageID), &one); done || err != nil {
					return done, err
				}
			}
			if threadID != "" {
				if done, err := scanProbe(q.QueryRowContext(ctx, observationQuery("thread_id"),
					bot, chatID, threadID, bot, cardMessageID), &one); done || err != nil {
					return done, err
				}
			}
			// The acceptance race and the retry recovery: an inbound admitted
			// while the create was in flight — or between a failed attempt and
			// the successful retry that recovered the card through the stable
			// UUID — carries a lower id while possibly sitting below the card.
			if cardRemoteAt > 0 {
				// The card's create receipt carried the Feishu server creation
				// time: inbound rows with their own server creation time at or
				// after it are definitively below (same-millisecond ties count
				// as below, the conservative direction) whatever their
				// observation order, and earlier server times are definitively
				// above — a retry's local attempt time never overrules the
				// server facts, and a delayed callback cannot invent a below.
				if rootID != "" {
					if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowInboundServerQuery("root_id"),
						bot, chatID, rootID, cardRemoteAt), &one); done || err != nil {
						return done, err
					}
				}
				if threadID != "" {
					if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowInboundServerQuery("thread_id"),
						bot, chatID, threadID, cardRemoteAt), &one); done || err != nil {
						return done, err
					}
				}
				// Admission-only rows (a legacy observation or a missing event
				// CreateTime) have no comparable server fact: their local
				// admission instant keeps the dispatch baseline below.
				if !anchor.FirstAttemptAt.IsZero() {
					cutoff := ms(anchor.FirstAttemptAt)
					if rootID != "" {
						if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowInboundAdmissionQuery("root_id"),
							bot, chatID, rootID, cutoff), &one); done || err != nil {
							return done, err
						}
					}
					if threadID != "" {
						if done, err := scanProbe(q.QueryRowContext(ctx, topicBelowInboundAdmissionQuery("thread_id"),
							bot, chatID, threadID, cutoff), &one); done || err != nil {
							return done, err
						}
					}
				}
				return false, nil
			}
			// The create receipt carried no usable server timestamp: the
			// dispatch attempt stays the only baseline and every inbound
			// admission at or after it is conservatively below.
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

// topicBelowObservedQuery is the observation-order probe beside an
// authoritative card creation time: inbound rows carrying their own server
// creation fact are excluded — the server comparison decides them in both
// directions regardless of observation order — while outbox deliveries and
// admission-only inbound rows keep the local observation order. The
// exclusion is a residual row filter inside the same bounded alias-index
// range; nothing scans or extracts per row.
func topicBelowObservedQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.id > (SELECT c.id FROM topic_messages c WHERE c.bot=? AND c.message_id=?)" +
		" AND NOT (t.source='inbound' AND t.remote_created_at > 0) LIMIT 1"
}

// topicBelowInboundQuery supplements a known position without a server
// card creation time: an inbound admission observed at or after the card's
// dispatch attempt (same-millisecond ties count as below, the conservative
// direction) is below the delivered card even when its recorded id landed
// before the card's completion.
func topicBelowInboundQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.source='inbound' AND t.created_at >= ? LIMIT 1"
}

// topicBelowInboundServerQuery is the authoritative supplement for a card
// whose create receipt carried the Feishu server creation time: inbound
// rows with their own server creation time at or after the card's are
// below it; earlier server times are definitively above, so a message
// admitted between a failed create and the successful retry that recovered
// the card through the stable UUID no longer forces a bottom card.
func topicBelowInboundServerQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.source='inbound' AND t.remote_created_at > 0 AND t.remote_created_at >= ? LIMIT 1"
}

// topicBelowInboundAdmissionQuery keeps the dispatch baseline for
// admission-only rows beside an authoritative card creation time: without
// their own server fact their local admission instant is incomparable to
// the server clock, so the conservative direction applies unchanged.
func topicBelowInboundAdmissionQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.source='inbound' AND t.remote_created_at = 0 AND t.created_at >= ? LIMIT 1"
}

// topicBelowByTimeQuery renders the fallback probe for anchors whose
// timeline position is unknown: a visible row observed strictly after the
// anchor's enqueue instant is below the delivered card.
func topicBelowByTimeQuery(alias string) string {
	return "SELECT 1 FROM topic_messages t" +
		" WHERE t.bot=? AND t.chat_id=? AND t." + alias + "=? AND t.card=0" +
		" AND t.created_at >= ? LIMIT 1"
}
