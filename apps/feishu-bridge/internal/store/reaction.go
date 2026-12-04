package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Root-topic reactions keep a durable desired/applied emoji state per bound
// issue: a record per confirmed binding root, plus staging by issue key for
// Daemon-linked bindings whose root is not confirmed yet. Claim, complete
// and mark serialize every remote Feishu reaction write into single
// independent transactions — never joined into the notification
// acknowledgement flow, never touching the network.

// Lifecycle states of a root reaction record. idle records are claimable;
// sending records have one operation in flight; uncertain records parked
// after a failed or ambiguous remote write keep their applied data and are
// never automatically retried.
const (
	RootReactionIdle      = "idle"
	RootReactionSending   = "sending"
	RootReactionUncertain = "uncertain"
)

// maxRootReactionEmojiLen bounds the stored Feishu emoji type so garbage
// input cannot bloat the durable record.
const maxRootReactionEmojiLen = 64

// RootReaction is one durable root-topic reaction operation. Claim returns
// a snapshot frozen at claim time; Complete and Mark must receive that
// snapshot unchanged. ReactionID is the Feishu reaction id: non-empty means
// the claimed operation deletes that reaction, empty means it creates the
// desired emoji, and a completed create fills it.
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
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

const rootReactionColumns = "bot,root_message_id,issue_key,desired_emoji,applied_emoji," +
	"reaction_id,state,created_at,updated_at"

func scanRootReaction(row rowScanner) (rootReactionRow, error) {
	var r rootReactionRow
	var created, updated int64
	if err := row.Scan(&r.Bot, &r.RootMessageID, &r.IssueKey, &r.DesiredEmoji, &r.AppliedEmoji,
		&r.ReactionID, &r.State, &created, &updated); err != nil {
		return rootReactionRow{}, ifMissing(err)
	}
	r.CreatedAt = fromMS(created)
	r.UpdatedAt = fromMS(updated)
	return r, nil
}

func readRootReactionTx(tx *Tx, bot, root string) (rootReactionRow, error) {
	return scanRootReaction(tx.QueryRow(
		"SELECT "+rootReactionColumns+" FROM root_reactions WHERE bot=? AND root_message_id=?",
		bot, root))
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

// upsertRootReactionSQL creates the record for a confirmed binding root or
// rewrites only a differing desired emoji, so a same-emoji update writes
// nothing and the applied data, state and reaction id of an in-flight
// record stay untouched.
const upsertRootReactionSQL = "INSERT INTO root_reactions (bot,root_message_id,issue_key," +
	"desired_emoji,applied_emoji,reaction_id,state,created_at,updated_at)" +
	" VALUES (?,?,?,?,'','','idle',?,?)" +
	" ON CONFLICT (bot, root_message_id) DO UPDATE SET" +
	" desired_emoji=excluded.desired_emoji, updated_at=excluded.updated_at" +
	" WHERE root_reactions.desired_emoji<>excluded.desired_emoji"

// SetRootReactionDesired records the desired root-topic reaction for an
// issue: a non-empty emoji must be applied to the binding's root message,
// an empty emoji removes our own reaction (never anyone else's). The issue
// key is canonicalized and must reference an existing thread_bindings row;
// a missing binding is ErrNotFound.
//
// The authoritative binding read and the whole update share one serialized
// transaction. With a confirmed root the desired emoji is written directly
// onto the (bot, root_message_id) record and the staging row is deleted in
// the same transaction, so a staged intent either materializes before the
// next direct write or is removed by it — no separate sequencing is needed.
// While the Daemon-linked root is still unconfirmed (the external root
// outbox item has not been delivered yet) the desired emoji is staged by
// issue key and ClaimRootReaction materializes it.
//
// Refinements: blank-but-nonempty emoji and emoji longer than 64 bytes are
// rejected, and whitespace is trimmed before storing.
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
		if binding.RootMessageID == "" {
			// Unconfirmed root: stage by issue key; a same-emoji restage
			// writes nothing.
			_, err = tx.Exec(
				"INSERT INTO root_reaction_staging (issue_key,desired_emoji,created_at,updated_at)"+
					" VALUES (?,?,?,?)"+
					" ON CONFLICT (issue_key) DO UPDATE SET"+
					" desired_emoji=excluded.desired_emoji, updated_at=excluded.updated_at"+
					" WHERE root_reaction_staging.desired_emoji<>excluded.desired_emoji",
				canonical, emoji, ms(s.now()), ms(s.now()))
			return err
		}
		if binding.Bot == "" {
			return fmt.Errorf("binding for %s confirms root %s without a bot", canonical, binding.RootMessageID)
		}
		if _, err := tx.Exec(upsertRootReactionSQL,
			binding.Bot, binding.RootMessageID, canonical, emoji, ms(s.now()), ms(s.now())); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM root_reaction_staging WHERE issue_key=?", canonical)
		return err
	})
}

// ClaimRootReaction atomically claims the next deliverable root reaction
// operation and freezes its send state before the caller performs the
// remote Feishu write. The returned snapshot carries the desired and
// applied data captured at claim time, so later desired changes cannot
// corrupt the in-flight operation. At most one operation is claimed per
// call, in insertion order, and only for idle records whose desired emoji
// differs from the applied one: an existing reaction id claims a delete, an
// empty one a create with the claimed emoji. Sending records stay in
// flight and uncertain records are never retried automatically — not even
// after the desired emoji changes.
//
// Staged desired states are materialized through a single join against
// thread_bindings, one candidate per call: a materialized no-op is consumed
// and the next call advances. Materialization is durable even when this
// call claims nothing; ErrNotFound then reports that nothing is
// deliverable.
func (s *Store) ClaimRootReaction(ctx context.Context) (RootReaction, error) {
	var claimed RootReaction
	var found bool
	err := s.Change(ctx, func(tx *Tx) error {
		// The oldest materialized record with work to do; the LIMIT 1 poll
		// stops at the first match in insertion order.
		row, err := scanRootReaction(tx.QueryRow(
			"SELECT "+rootReactionColumns+" FROM root_reactions"+
				" WHERE state=? AND desired_emoji<>applied_emoji ORDER BY rowid LIMIT 1",
			RootReactionIdle))
		switch {
		case err == nil:
			claimed, err = claimRootReactionTx(tx, row, s.now())
			found = err == nil
			return err
		case !errors.Is(err, ErrNotFound):
			return err
		}

		// Then the oldest staged intent whose binding root has since been
		// confirmed, resolved with one join instead of per-row reads.
		staged, err := scanStagedRootReaction(tx.QueryRow(
			"SELECT s.issue_key, s.desired_emoji, b.bot, b.root_message_id" +
				" FROM root_reaction_staging s JOIN thread_bindings b ON b.issue_key=s.issue_key" +
				" WHERE b.bot!='' AND b.root_message_id!=''" +
				" ORDER BY s.rowid LIMIT 1"))
		if errors.Is(err, ErrNotFound) {
			// Nothing deliverable: the transaction still commits, persisting
			// any materialization performed above.
			return nil
		}
		if err != nil {
			return err
		}
		materialized, err := materializeRootReactionTx(tx, staged, s.now())
		if err != nil {
			return err
		}
		if materialized.State == RootReactionIdle &&
			materialized.DesiredEmoji != materialized.AppliedEmoji {
			claimed, err = claimRootReactionTx(tx, materialized, s.now())
			found = err == nil
			return err
		}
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

// stagedRootReaction is one staged desired emoji plus its now-confirmed
// binding root.
type stagedRootReaction struct {
	IssueKey      string
	DesiredEmoji  string
	Bot           string
	RootMessageID string
}

func scanStagedRootReaction(row rowScanner) (stagedRootReaction, error) {
	var st stagedRootReaction
	if err := row.Scan(&st.IssueKey, &st.DesiredEmoji, &st.Bot, &st.RootMessageID); err != nil {
		return stagedRootReaction{}, ifMissing(err)
	}
	return st, nil
}

// materializeRootReactionTx moves the staged desired emoji onto the
// confirmed (bot, root_message_id) record and consumes the staging row. The
// setter's serialized direct write already removed superseded intents, so
// the staged emoji is always the latest intent for the issue.
func materializeRootReactionTx(tx *Tx, staged stagedRootReaction, now time.Time) (rootReactionRow, error) {
	if _, err := tx.Exec(upsertRootReactionSQL,
		staged.Bot, staged.RootMessageID, staged.IssueKey, staged.DesiredEmoji, ms(now), ms(now)); err != nil {
		return rootReactionRow{}, err
	}
	if _, err := tx.Exec("DELETE FROM root_reaction_staging WHERE issue_key=?", staged.IssueKey); err != nil {
		return rootReactionRow{}, err
	}
	return readRootReactionTx(tx, staged.Bot, staged.RootMessageID)
}

// claimRootReactionTx freezes the record's current desired and applied data
// into the returned item and marks it sending before the caller may touch
// the network.
func claimRootReactionTx(tx *Tx, row rootReactionRow, now time.Time) (RootReaction, error) {
	item := RootReaction{
		Bot:          row.Bot,
		MessageID:    row.RootMessageID,
		DesiredEmoji: row.DesiredEmoji,
		AppliedEmoji: row.AppliedEmoji,
		ReactionID:   row.ReactionID,
	}
	result, err := tx.Exec(
		"UPDATE root_reactions SET state=?, updated_at=?"+
			" WHERE bot=? AND root_message_id=? AND state=?",
		RootReactionSending, ms(now), row.Bot, row.RootMessageID, RootReactionIdle)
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
// create and a desired change during a delete. Only the exact claimed item
// can complete the still-sending record; anything else — a missing row, an
// already finished or uncertain row, a different reaction id, or a
// completion contradicting the claimed operation — fails safely with
// ErrNotFound or ErrConflict without changing any state.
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
		// Claim identity: the applied data is frozen during flight, so the
		// item's reaction id and applied emoji must match the record.
		if row.ReactionID != item.ReactionID || row.AppliedEmoji != item.AppliedEmoji {
			return fmt.Errorf("%w: claimed item for %s/%s does not match the sending record",
				ErrConflict, item.Bot, item.MessageID)
		}
		if item.ReactionID == "" {
			if strings.TrimSpace(reactionID) == "" {
				return fmt.Errorf("%w: create completion for %s/%s requires the new feishu reaction id",
					ErrConflict, item.Bot, item.MessageID)
			}
			// The applied emoji is the one captured by the claim, never a
			// later desired change; the latest desired stays stored.
			_, err = tx.Exec(
				"UPDATE root_reactions SET applied_emoji=?, reaction_id=?, state=?, updated_at=?"+
					" WHERE bot=? AND root_message_id=?",
				item.DesiredEmoji, strings.TrimSpace(reactionID), RootReactionIdle, ms(s.now()),
				item.Bot, item.MessageID)
			return err
		}
		if reactionID != "" {
			return fmt.Errorf("%w: delete completion for %s/%s must not carry a reaction id",
				ErrConflict, item.Bot, item.MessageID)
		}
		_, err = tx.Exec(
			"UPDATE root_reactions SET applied_emoji='', reaction_id='', state=?, updated_at=?"+
				" WHERE bot=? AND root_message_id=?",
			RootReactionIdle, ms(s.now()), item.Bot, item.MessageID)
		return err
	})
}

// MarkRootReactionUncertain parks a failed or ambiguous remote attempt: the
// sending record becomes uncertain, keeping its stored applied data, and
// automatic claiming never picks it up again — the Feishu state must be
// reconciled by a human first. Repeating the mark for the exact record that
// is already uncertain with the same claimed data is idempotent, so a
// caller retrying after a transient store error cannot corrupt anything;
// every other mismatch fails safely with ErrNotFound or ErrConflict.
func (s *Store) MarkRootReactionUncertain(ctx context.Context, item RootReaction) error {
	if item.Bot == "" || item.MessageID == "" {
		return errors.New("root reaction uncertainty requires bot and message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		row, err := readRootReactionTx(tx, item.Bot, item.MessageID)
		if err != nil {
			return err
		}
		if row.ReactionID != item.ReactionID || row.AppliedEmoji != item.AppliedEmoji {
			return fmt.Errorf("%w: claimed item for %s/%s does not match the stored reaction",
				ErrConflict, item.Bot, item.MessageID)
		}
		if row.State == RootReactionUncertain {
			return nil
		}
		if row.State != RootReactionSending {
			return fmt.Errorf("%w: root reaction on %s/%s is %s, not sending",
				ErrConflict, item.Bot, item.MessageID, row.State)
		}
		_, err = tx.Exec(
			"UPDATE root_reactions SET state=?, updated_at=?"+
				" WHERE bot=? AND root_message_id=? AND state=?",
			RootReactionUncertain, ms(s.now()), item.Bot, item.MessageID, RootReactionSending)
		return err
	})
}

// recoverRootReactionSends parks interrupted writes on every writable open.
// A previous process may have changed Feishu before it recorded the result.
func (s *Store) recoverRootReactionSends(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE root_reactions SET state=?, updated_at=? WHERE state=?",
		RootReactionUncertain, ms(s.now()), RootReactionSending)
	if err != nil {
		return fmt.Errorf("recover pending root reaction sends: %w", err)
	}
	return nil
}
