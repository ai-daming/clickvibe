package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Root-topic reactions keep a durable desired/applied emoji state per bound
// issue, stage desired states whose binding root is not confirmed yet, and
// expose a claim/complete/mark protocol so every remote Feishu reaction
// write stays single-flight and crash-safe. Each operation below is an
// independent SQLite transaction: staging and root processing never join
// the primary notification acknowledgement transaction, and nothing in the
// store touches the network.

// Lifecycle states of a root reaction record. idle records are claimable;
// sending records have one operation in flight; uncertain records parked
// after a failed or ambiguous remote write keep their applied data and are
// never automatically retried.
const (
	RootReactionIdle      = "idle"
	RootReactionSending   = "sending"
	RootReactionUncertain = "uncertain"
)

// Operations recorded on a sending or uncertain root reaction record.
const (
	RootReactionOpCreate = "create"
	RootReactionOpDelete = "delete"
)

// maxRootReactionEmojiLen bounds the stored Feishu emoji type so garbage
// input cannot bloat the durable record.
const maxRootReactionEmojiLen = 64

// RootReaction is one durable root-topic reaction operation. Claim returns
// a snapshot frozen at claim time; Complete and Mark must receive that
// snapshot unchanged. ReactionID is the Feishu reaction id: non-empty on a
// claimed delete, empty on a claimed create, and set by a completed create.
type RootReaction struct {
	Bot          string `json:"bot"`
	MessageID    string `json:"message_id"`
	DesiredEmoji string `json:"desired_emoji"`
	AppliedEmoji string `json:"applied_emoji"`
	ReactionID   string `json:"reaction_id"`
}

// rootReactionRow is the durable record behind one bound issue topic.
type rootReactionRow struct {
	Bot           string
	RootMessageID string
	IssueKey      string
	DesiredEmoji  string
	AppliedEmoji  string
	ReactionID    string
	State         string
	Operation     string
	Seq           int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

const rootReactionColumns = "bot,root_message_id,issue_key,desired_emoji,applied_emoji," +
	"reaction_id,state,operation,seq,created_at,updated_at"

func scanRootReaction(row rowScanner) (rootReactionRow, error) {
	var r rootReactionRow
	var seq, created, updated int64
	if err := row.Scan(&r.Bot, &r.RootMessageID, &r.IssueKey, &r.DesiredEmoji, &r.AppliedEmoji,
		&r.ReactionID, &r.State, &r.Operation, &seq, &created, &updated); err != nil {
		return rootReactionRow{}, ifMissing(err)
	}
	r.Seq = seq
	r.CreatedAt = fromMS(created)
	r.UpdatedAt = fromMS(updated)
	return r, nil
}

func readRootReactionTx(tx *Tx, bot, root string) (rootReactionRow, error) {
	return scanRootReaction(tx.QueryRow(
		"SELECT "+rootReactionColumns+" FROM root_reactions WHERE bot=? AND root_message_id=?",
		bot, root))
}

// rootReactionOperation maps a claimed reaction id to its remote operation:
// an existing reaction id is deleted, an empty one is created.
func rootReactionOperation(reactionID string) string {
	if reactionID == "" {
		return RootReactionOpCreate
	}
	return RootReactionOpDelete
}

// normalizeRootReactionEmoji trims the requested emoji. The trimmed empty
// string means removal of our own reaction (never anyone else's);
// blank-but-nonempty input is a caller bug and fails instead of silently
// removing anything.
func normalizeRootReactionEmoji(emoji string) (string, error) {
	trimmed := strings.TrimSpace(emoji)
	if emoji != "" && trimmed == "" {
		return "", errors.New("root reaction emoji must not be blank; pass an explicit empty string to remove the reaction")
	}
	if len(trimmed) > maxRootReactionEmojiLen {
		return "", fmt.Errorf("root reaction emoji exceeds %d bytes", maxRootReactionEmojiLen)
	}
	return trimmed, nil
}

// nextRootReactionSeq returns the next monotonic desired-state sequence.
// The sequence orders claims FIFO and lets a late staging write be
// recognized as stale against a more recent direct write.
func nextRootReactionSeq(tx *Tx) (int64, error) {
	var rootMax, stagedMax sql.NullInt64
	if err := tx.QueryRow("SELECT MAX(seq) FROM root_reactions").Scan(&rootMax); err != nil {
		return 0, err
	}
	if err := tx.QueryRow("SELECT MAX(seq) FROM root_reaction_staging").Scan(&stagedMax); err != nil {
		return 0, err
	}
	next := int64(1)
	if rootMax.Valid && rootMax.Int64 >= next {
		next = rootMax.Int64 + 1
	}
	if stagedMax.Valid && stagedMax.Int64 >= next {
		next = stagedMax.Int64 + 1
	}
	return next, nil
}

// SetRootReactionDesired records the desired root-topic reaction for an
// issue: a non-empty emoji must be applied to the binding's root message,
// an empty emoji removes our own reaction (never anyone else's). The issue
// key is canonicalized and must reference an existing thread_bindings row;
// a missing binding is ErrNotFound.
//
// When the authoritative binding already carries a confirmed root message
// the desired emoji is written directly onto the (bot, root_message_id)
// record: an in-flight sending state stays intact, an uncertain record is
// never resurrected into an automatic retry, and only the desired emoji
// plus its sequence move. When the Daemon-linked binding still has an empty
// root — i.e. the external root outbox item has not been delivered yet —
// the desired emoji is staged durably by issue key and ClaimRootReaction
// materializes it once the root is confirmed through thread_bindings.
//
// Every successful call bumps a monotonic sequence, so a late staging write
// can never override a more recent direct desired state. Refinements:
// blank-but-nonempty emoji and emoji longer than 64 bytes are rejected, and
// whitespace is trimmed before storing.
func (s *Store) SetRootReactionDesired(ctx context.Context, issueKey, emoji string) error {
	canonical, err := canonicalIssueKey(issueKey)
	if err != nil {
		return err
	}
	emoji, err = normalizeRootReactionEmoji(emoji)
	if err != nil {
		return err
	}
	return s.Change(ctx, func(tx *Tx) error {
		binding, err := readBindingTx(tx, canonical)
		if err != nil {
			return err
		}
		if binding.RootMessageID != "" {
			if binding.Bot == "" {
				return fmt.Errorf("binding for %s confirms root %s without a bot", canonical, binding.RootMessageID)
			}
			if err := setDirectRootReactionTx(tx, binding, canonical, emoji, s.now()); err != nil {
				return err
			}
			// The root is confirmed: any staged desired state is superseded
			// by the direct write just made.
			if _, err := tx.Exec("DELETE FROM root_reaction_staging WHERE issue_key=?", canonical); err != nil {
				return err
			}
			return nil
		}
		return stageRootReactionTx(tx, canonical, emoji, s.now())
	})
}

// setDirectRootReactionTx writes the desired emoji onto the confirmed
// (bot, root_message_id) record, creating it on first use.
func setDirectRootReactionTx(tx *Tx, binding Binding, issueKey, emoji string, now time.Time) error {
	seq, err := nextRootReactionSeq(tx)
	if err != nil {
		return err
	}
	existing, err := readRootReactionTx(tx, binding.Bot, binding.RootMessageID)
	switch {
	case err == nil:
		if existing.IssueKey != issueKey {
			return fmt.Errorf("%w: root %s on %s already tracks issue %s",
				ErrConflict, binding.RootMessageID, binding.Bot, existing.IssueKey)
		}
		// Only the desired emoji and its sequence move; the sending state,
		// the recorded applied data, and any uncertainty stay untouched.
		_, err = tx.Exec(
			"UPDATE root_reactions SET desired_emoji=?, seq=?, updated_at=?"+
				" WHERE bot=? AND root_message_id=?",
			emoji, seq, ms(now), binding.Bot, binding.RootMessageID)
		return err
	case !errors.Is(err, ErrNotFound):
		return err
	}
	_, err = tx.Exec(
		"INSERT INTO root_reactions (bot,root_message_id,issue_key,desired_emoji,applied_emoji,"+
			"reaction_id,state,operation,seq,created_at,updated_at)"+
			" VALUES (?,?,?,?,'','','idle','',?,?,?)",
		binding.Bot, binding.RootMessageID, issueKey, emoji, seq, ms(now), ms(now))
	return err
}

// stageRootReactionTx upserts the desired emoji by issue key for a binding
// whose root message is not confirmed yet.
func stageRootReactionTx(tx *Tx, issueKey, emoji string, now time.Time) error {
	seq, err := nextRootReactionSeq(tx)
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		"INSERT INTO root_reaction_staging (issue_key,desired_emoji,seq,created_at,updated_at)"+
			" VALUES (?,?,?,?,?)"+
			" ON CONFLICT (issue_key) DO UPDATE SET desired_emoji=excluded.desired_emoji,"+
			" seq=excluded.seq, updated_at=excluded.updated_at",
		issueKey, emoji, seq, ms(now), ms(now))
	return err
}

// ClaimRootReaction atomically claims the next deliverable root reaction
// operation and freezes its send state before the caller performs the
// remote Feishu write. The returned snapshot carries the desired and
// applied data captured at claim time, so later desired changes cannot
// corrupt the in-flight operation. At most one operation is claimed per
// call; claims are FIFO by desired-state sequence and only handed out for
// idle records whose desired emoji differs from the applied one: an
// existing reaction id claims a delete, an empty one a create with the
// claimed emoji. Sending records stay in flight and uncertain records are
// never retried automatically — not even after the desired emoji changes.
//
// Staged desired states whose binding has since confirmed its root are
// materialized onto the (bot, root_message_id) record inside the same
// transaction; a staged state older than the record's current desired state
// is dropped instead of overriding it. Materialization is durable even when
// this call ends up claiming nothing, and ErrNotFound then reports that
// nothing is deliverable. The claim is an independent transaction and never
// joins the notification acknowledgement flow.
func (s *Store) ClaimRootReaction(ctx context.Context) (RootReaction, error) {
	var claimed RootReaction
	var found bool
	err := s.Change(ctx, func(tx *Tx) error {
		// Already-materialized records first, FIFO by desired sequence.
		row, err := scanRootReaction(tx.QueryRow(
			"SELECT "+rootReactionColumns+" FROM root_reactions"+
				" WHERE state=? AND desired_emoji<>applied_emoji ORDER BY seq, issue_key LIMIT 1",
			RootReactionIdle))
		switch {
		case err == nil:
			claimed, err = claimRootReactionTx(tx, row, s.now())
			found = err == nil
			return err
		case !errors.Is(err, ErrNotFound):
			return err
		}

		// Then staged desired states whose binding root has since been
		// confirmed. Candidates are collected before any write so the
		// staging table is never mutated under an open scan cursor.
		type stagedDesired struct {
			IssueKey string
			Emoji    string
			Seq      int64
		}
		stagedRows, err := tx.Query(
			"SELECT issue_key,desired_emoji,seq FROM root_reaction_staging ORDER BY seq, issue_key")
		if err != nil {
			return err
		}
		var staged []stagedDesired
		for stagedRows.Next() {
			var st stagedDesired
			if err := stagedRows.Scan(&st.IssueKey, &st.Emoji, &st.Seq); err != nil {
				stagedRows.Close()
				return err
			}
			staged = append(staged, st)
		}
		if err := stagedRows.Err(); err != nil {
			stagedRows.Close()
			return err
		}
		stagedRows.Close()

		for _, st := range staged {
			binding, err := readBindingTx(tx, st.IssueKey)
			if errors.Is(err, ErrNotFound) {
				continue // binding vanished: the staged state stays parked
			}
			if err != nil {
				return err
			}
			if binding.Bot == "" || binding.RootMessageID == "" {
				continue // root not confirmed yet
			}
			materialized, err := materializeRootReactionTx(tx, binding, st.IssueKey, st.Emoji, st.Seq, s.now())
			if err != nil {
				return err
			}
			if materialized.State == RootReactionIdle &&
				materialized.DesiredEmoji != materialized.AppliedEmoji {
				claimed, err = claimRootReactionTx(tx, materialized, s.now())
				found = err == nil
				return err
			}
		}
		// Nothing deliverable: the transaction still commits, persisting any
		// staging materialization or stale drop performed above.
		return nil
	})
	if err != nil {
		return RootReaction{}, err
	}
	if !found {
		return RootReaction{}, ErrNotFound
	}
	return claimed, nil
}

// materializeRootReactionTx moves a staged desired state onto the confirmed
// (bot, root_message_id) record. A staged state older than the record's
// current desired state is stale: it is dropped without overriding the
// newer state. The staging row is consumed in every case.
func materializeRootReactionTx(tx *Tx, binding Binding, issueKey, emoji string, seq int64, now time.Time) (rootReactionRow, error) {
	existing, err := readRootReactionTx(tx, binding.Bot, binding.RootMessageID)
	switch {
	case err == nil && existing.IssueKey != issueKey:
		return rootReactionRow{}, fmt.Errorf("%w: root %s on %s already tracks issue %s",
			ErrConflict, binding.RootMessageID, binding.Bot, existing.IssueKey)
	case err == nil && existing.Seq >= seq:
		// Stale staging never overrides a more recent desired state.
	case err == nil:
		if _, err := tx.Exec(
			"UPDATE root_reactions SET desired_emoji=?, seq=?, updated_at=?"+
				" WHERE bot=? AND root_message_id=?",
			emoji, seq, ms(now), binding.Bot, binding.RootMessageID); err != nil {
			return rootReactionRow{}, err
		}
	case errors.Is(err, ErrNotFound):
		if _, err := tx.Exec(
			"INSERT INTO root_reactions (bot,root_message_id,issue_key,desired_emoji,applied_emoji,"+
				"reaction_id,state,operation,seq,created_at,updated_at)"+
				" VALUES (?,?,?,?,'','','idle','',?,?,?)",
			binding.Bot, binding.RootMessageID, issueKey, emoji, seq, ms(now), ms(now)); err != nil {
			return rootReactionRow{}, err
		}
	default:
		return rootReactionRow{}, err
	}
	// The staged state is now fully represented by the record (or was
	// stale): drop it either way.
	if _, err := tx.Exec("DELETE FROM root_reaction_staging WHERE issue_key=?", issueKey); err != nil {
		return rootReactionRow{}, err
	}
	return readRootReactionTx(tx, binding.Bot, binding.RootMessageID)
}

// claimRootReactionTx freezes the record's current desired and applied data
// into the returned item and marks the operation sending before the caller
// may touch the network.
func claimRootReactionTx(tx *Tx, row rootReactionRow, now time.Time) (RootReaction, error) {
	item := RootReaction{
		Bot:          row.Bot,
		MessageID:    row.RootMessageID,
		DesiredEmoji: row.DesiredEmoji,
		AppliedEmoji: row.AppliedEmoji,
		ReactionID:   row.ReactionID,
	}
	result, err := tx.Exec(
		"UPDATE root_reactions SET state=?, operation=?, updated_at=?"+
			" WHERE bot=? AND root_message_id=? AND state=?",
		RootReactionSending, rootReactionOperation(item.ReactionID), ms(now),
		row.Bot, row.RootMessageID, RootReactionIdle)
	if err != nil {
		return RootReaction{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return RootReaction{}, err
	}
	if affected != 1 {
		return RootReaction{}, fmt.Errorf("%w: root reaction on %s/%s changed concurrently",
			ErrConflict, row.Bot, row.RootMessageID)
	}
	return item, nil
}

// CompleteRootReaction records one finished remote operation for a claimed
// item. A create completes with the new Feishu reaction id and the emoji
// captured at claim time; a delete completes with an empty reaction id and
// clears the applied emoji and id. The latest desired emoji is preserved so
// a follow-up operation converges on it — including a cancellation during a
// create and a desired change during a delete. Only a row still in the
// sending state for the matching operation is mutated; anything else — a
// missing row, an already finished or uncertain row, or a completion that
// contradicts the claimed operation — fails safely with ErrNotFound or
// ErrConflict without changing any state.
func (s *Store) CompleteRootReaction(ctx context.Context, item RootReaction, reactionID string) error {
	if item.Bot == "" || item.MessageID == "" {
		return errors.New("root reaction completion requires bot and message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		row, err := readRootReactionTx(tx, item.Bot, item.MessageID)
		if err != nil {
			return err
		}
		if row.State != RootReactionSending {
			return fmt.Errorf("%w: root reaction on %s/%s is %s, not sending",
				ErrConflict, item.Bot, item.MessageID, row.State)
		}
		switch row.Operation {
		case RootReactionOpCreate:
			if rootReactionOperation(item.ReactionID) != RootReactionOpCreate {
				return fmt.Errorf("%w: claimed item for %s/%s carried reaction %s, the row records a create",
					ErrConflict, item.Bot, item.MessageID, item.ReactionID)
			}
			if strings.TrimSpace(reactionID) == "" {
				return fmt.Errorf("%w: create completion for %s/%s requires the new feishu reaction id",
					ErrConflict, item.Bot, item.MessageID)
			}
			// The applied emoji is the one captured by the claim, never a
			// later desired change; the latest desired stays stored.
			_, err = tx.Exec(
				"UPDATE root_reactions SET applied_emoji=?, reaction_id=?, state=?, operation='', updated_at=?"+
					" WHERE bot=? AND root_message_id=?",
				item.DesiredEmoji, strings.TrimSpace(reactionID), RootReactionIdle, ms(s.now()),
				item.Bot, item.MessageID)
			return err
		case RootReactionOpDelete:
			if rootReactionOperation(item.ReactionID) != RootReactionOpDelete {
				return fmt.Errorf("%w: claimed item for %s/%s carried no reaction, the row records a delete",
					ErrConflict, item.Bot, item.MessageID)
			}
			if reactionID != "" {
				return fmt.Errorf("%w: delete completion for %s/%s must not carry a reaction id",
					ErrConflict, item.Bot, item.MessageID)
			}
			_, err = tx.Exec(
				"UPDATE root_reactions SET applied_emoji='', reaction_id='', state=?, operation='', updated_at=?"+
					" WHERE bot=? AND root_message_id=?",
				RootReactionIdle, ms(s.now()), item.Bot, item.MessageID)
			return err
		default:
			return fmt.Errorf("%w: root reaction on %s/%s records unknown operation %q",
				ErrConflict, item.Bot, item.MessageID, row.Operation)
		}
	})
}

// MarkRootReactionUncertain parks a failed or ambiguous remote attempt: the
// matching sending record becomes uncertain, keeping its stored applied
// data, and automatic claiming never picks it up again — the Feishu state
// must be reconciled by a human first. Repeating the mark for the exact
// record that is already uncertain with the same claimed operation and
// applied data is idempotent, so a caller retrying after a transient store
// error cannot corrupt anything; every other mismatch fails safely with
// ErrNotFound or ErrConflict.
func (s *Store) MarkRootReactionUncertain(ctx context.Context, item RootReaction) error {
	if item.Bot == "" || item.MessageID == "" {
		return errors.New("root reaction uncertainty requires bot and message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		row, err := readRootReactionTx(tx, item.Bot, item.MessageID)
		if err != nil {
			return err
		}
		if row.State == RootReactionUncertain &&
			row.Operation == rootReactionOperation(item.ReactionID) &&
			row.ReactionID == item.ReactionID &&
			row.AppliedEmoji == item.AppliedEmoji {
			return nil
		}
		if row.State != RootReactionSending {
			return fmt.Errorf("%w: root reaction on %s/%s is %s, not sending",
				ErrConflict, item.Bot, item.MessageID, row.State)
		}
		if row.Operation != rootReactionOperation(item.ReactionID) {
			return fmt.Errorf("%w: claimed item for %s/%s implies operation %s, the row records %s",
				ErrConflict, item.Bot, item.MessageID, rootReactionOperation(item.ReactionID), row.Operation)
		}
		_, err = tx.Exec(
			"UPDATE root_reactions SET state=?, updated_at=?"+
				" WHERE bot=? AND root_message_id=? AND state=?",
			RootReactionUncertain, ms(s.now()), item.Bot, item.MessageID, RootReactionSending)
		return err
	})
}
