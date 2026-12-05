package store

// Durable attention dashboard card state (issue #243). One row per enabled
// (bot, chat) route guards exactly one Schema 2.0 card per chat: its
// lifecycle state, the Feishu message id, the acknowledged content plus its
// fingerprint, the intended content of an in-flight or quarantined write,
// and the one-shot pin marker.
//
// Every transition is a compare-and-set on (state, generation): a caller
// acquires the in-flight state only from the exact pre-state, and only the
// acquirer's generation token may finalize it. Because the whole database is
// additionally guarded by the single-instance flock, this rules out
// cross-process double dispatch, and — more importantly — a row observed in
// an in-flight state is always a previous run's crash leftover: its POST may
// or may not have been sent, so the outcome is unknown and the row is
// quarantined before any new dispatch. Quarantines persist across restarts
// and also block replacement creates; an uncertain PATCH may later be
// released only by the app's read-only GET reconciliation with proven
// remote equality.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Dashboard card lifecycle states (dashboard_cards.state).
const (
	// DashboardAbsent: no card exists (never created, definitively refused,
	// or authorized-replacement released). Creating is allowed again.
	DashboardAbsent = "absent"
	// DashboardLive: the card exists and message_id/content/content_hash are
	// the last acknowledged view.
	DashboardLive = "live"
	// DashboardCreating: a create POST is (or was) in flight.
	DashboardCreating = "creating"
	// DashboardPatching: a PATCH is (or was) in flight.
	DashboardPatching = "patching"
	// DashboardQuarantined: an uncertain outcome (unknown create, ambiguous
	// PATCH, or failed receipt persistence). Never dispatched again until
	// the documented reconciliation or a human action releases it.
	DashboardQuarantined = "quarantined"
	// DashboardRetiring: the exact card message was proven missing/recalled
	// (or is otherwise being retired); the unpin-or-fast-path release decides
	// between a clean replacement release and an unpin round trip.
	DashboardRetiring = "retiring"
	// DashboardUnpinning: the one-shot unpin DELETE for the retired card's
	// old pin is (or was) in flight; the strict receipt or the proven GET
	// disappearance releases the replacement.
	DashboardUnpinning = "unpinning"
)

// Dashboard pin marker states (dashboard_cards.pin_state). The pin is
// one-shot best-effort: only pending may attempt the POST, and once the
// state leaves pending it is never attempted again — a leftover pinning
// state from a crashed process stays terminal (no retry of the same pin).
const (
	DashboardPinPending = "pending"
	DashboardPinPinning = "pinning"
	DashboardPinPinned  = "pinned"
	DashboardPinFailed  = "failed"
	// DashboardPinRefused records a Feishu-confirmed pin permission refusal
	// (structured 400/403 business codes): terminal for the pin, and one of
	// the pin states the retiring fast path may release from.
	DashboardPinRefused = "refused"
)

// DashboardReplacedCausePrefix marks the replacement lineage stored in
// cause by ReleaseDashboardReplacement. The next create derives its
// Feishu idempotency UUID from that lineage so a replacement card can never
// collide with the recalled card's create UUID (Feishu deduplicates create
// UUIDs for about one hour — replaying the original key could hand back the
// dead message id and loop).
const DashboardReplacedCausePrefix = "replaced "

// maxDashboardContentBytes bounds one persisted card content body. The
// renderer enforces the Feishu wire budget (~27 KB); this guard only keeps
// pathological values out of the database.
const maxDashboardContentBytes = 32 << 10

// maxDashboardCauseRunes bounds the redacted one-line cause marker.
const maxDashboardCauseRunes = 200

// DashboardCard is one durable dashboard card row. State carries the
// lifecycle; the zero-value semantics of missing rows is DashboardAbsent
// (DashboardCard reports nil, nil).
type DashboardCard struct {
	Bot, ChatID    string
	State          string
	Generation     string
	MessageID      string
	ContentHash    string
	Content        string
	PendingHash    string
	PendingContent string
	PinState       string
	Cause          string
	UpdatedAt      time.Time
}

// dashboardCardRe is the read-side projection of one dashboard_cards row.
func (s *Store) dashboardCard(ctx context.Context, row rowScanner) (*DashboardCard, error) {
	var c DashboardCard
	var updated int64
	err := row.Scan(&c.Bot, &c.ChatID, &c.State, &c.Generation, &c.MessageID,
		&c.ContentHash, &c.Content, &c.PendingHash, &c.PendingContent,
		&c.PinState, &c.Cause, &updated)
	if err != nil {
		return nil, err
	}
	c.UpdatedAt = fromMS(updated)
	return &c, nil
}

const dashboardCardColumns = `bot, chat_id, state, generation, message_id,
	content_hash, content, pending_hash, pending_content, pin_state, cause,
	updated_at`

// DashboardCard returns the durable row for one enabled route, or nil when
// no card row exists yet (semantically DashboardAbsent).
func (s *Store) DashboardCard(ctx context.Context, bot, chatID string) (*DashboardCard, error) {
	if bot == "" || chatID == "" {
		return nil, fmt.Errorf("%w: dashboard card lookup requires bot and chat", ErrConflict)
	}
	row := s.db.QueryRowContext(ctx,
		"SELECT "+dashboardCardColumns+" FROM dashboard_cards WHERE bot=? AND chat_id=?", bot, chatID)
	card, err := s.dashboardCard(ctx, row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil // no row yet: semantically DashboardAbsent
		}
		return nil, err
	}
	return card, nil
}

// newDashboardGeneration mints the CAS token for one in-flight dispatch.
func newDashboardGeneration() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// crypto/rand failure is unrecoverable for a safe CAS; surface a
		// stable marker that can never equal a real token.
		return "generation-unavailable"
	}
	return hex.EncodeToString(buf[:])
}

func dashboardCause(cause string) string {
	runes := []rune(cause)
	if len(runes) > maxDashboardCauseRunes {
		return string(runes[:maxDashboardCauseRunes-1]) + "…"
	}
	return cause
}

func dashboardContent(content string) (string, error) {
	if len(content) > maxDashboardContentBytes {
		return "", fmt.Errorf("%w: dashboard content exceeds the persisted budget (%d bytes)", ErrConflict, maxDashboardContentBytes)
	}
	return content, nil
}

// BeginDashboardCreate compare-and-sets absent → creating (inserting the
// row when this is the route's first card). It persists the intended
// content plus its fingerprint so an uncertain outcome can be reconciled
// by proven remote equality later. acquired=false means another writer
// owns the in-flight window; the caller must not POST.
func (s *Store) BeginDashboardCreate(ctx context.Context, bot, chatID, pendingHash, pendingContent string) (generation string, acquired bool, err error) {
	if bot == "" || chatID == "" {
		return "", false, fmt.Errorf("%w: dashboard create requires bot and chat", ErrConflict)
	}
	if pendingHash == "" {
		return "", false, fmt.Errorf("%w: dashboard create requires a content fingerprint", ErrConflict)
	}
	if _, err := dashboardContent(pendingContent); err != nil {
		return "", false, err
	}
	err = s.Change(ctx, func(tx *Tx) error {
		generation = newDashboardGeneration()
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='creating', generation=?, pending_hash=?, pending_content=?, updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='absent'",
			generation, pendingHash, pendingContent, ms(s.now()), bot, chatID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 1 {
			acquired = true
			return nil
		}
		// No row yet: this is the first card for the route; insert it
		// directly in the claimed state. ON CONFLICT keeps a racing
		// creator (a second process is impossible under the flock, but the
		// guard is cheap) from double-claiming.
		res, err = tx.Exec(
			"INSERT INTO dashboard_cards (bot, chat_id, state, generation, pending_hash, pending_content, pin_state, updated_at) "+
				"VALUES (?,?,?,?,?,?,?,?) ON CONFLICT (bot, chat_id) DO NOTHING",
			bot, chatID, DashboardCreating, generation, pendingHash, pendingContent, DashboardPinPending, ms(s.now()))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		acquired = n == 1
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return generation, acquired, nil
}

// CompleteDashboardCreate commits the acknowledged create receipt: the
// message id and the successful content fingerprint/body land atomically
// and the card becomes live. Rows affected 0 is a stale finalize
// (ErrConflict): only the acquiring generation may complete.
func (s *Store) CompleteDashboardCreate(ctx context.Context, bot, chatID, generation, messageID string) error {
	if messageID == "" {
		return fmt.Errorf("%w: dashboard create receipt requires a message id", ErrConflict)
	}
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='live', message_id=?, content_hash=pending_hash, content=pending_content, "+
				"pending_hash='', pending_content='', generation='', cause='', updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='creating' AND generation=?",
			messageID, ms(s.now()), bot, chatID, generation)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard create finalize raced or was superseded", ErrConflict)
		}
		return nil
	})
}

// ReleaseDashboardCreate rolls an in-flight create back to absent after a
// definite, non-created outcome (confirmed refusal / throttle / a gate
// failure that provably sent nothing). The attempt's intended content is
// dropped — a definite refusal is never reconciled — while the replacement
// lineage in cause is preserved so a refused replacement create retries
// with the same UUID.
func (s *Store) ReleaseDashboardCreate(ctx context.Context, bot, chatID, generation string) error {
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='absent', pending_hash='', pending_content='', generation='', updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='creating' AND generation=?",
			ms(s.now()), bot, chatID, generation)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard create release raced or was superseded", ErrConflict)
		}
		return nil
	})
}

// BeginDashboardPatch compare-and-sets live+known fingerprint+exact
// message id → patching (the guarded fingerprint update) and persists the
// intended new content plus fingerprint for reconciliation. acquired=false
// means the stored fingerprint moved, the card is not live, or the message
// id no longer matches (e.g. a replacement landed first); the caller must
// not PATCH.
func (s *Store) BeginDashboardPatch(ctx context.Context, bot, chatID, messageID, fromHash, toHash, content string) (generation string, acquired bool, err error) {
	if bot == "" || chatID == "" || messageID == "" || fromHash == "" || toHash == "" {
		return "", false, fmt.Errorf("%w: dashboard patch requires bot, chat, message id and both fingerprints", ErrConflict)
	}
	if _, err := dashboardContent(content); err != nil {
		return "", false, err
	}
	err = s.Change(ctx, func(tx *Tx) error {
		generation = newDashboardGeneration()
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='patching', generation=?, pending_hash=?, pending_content=?, updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='live' AND message_id=? AND content_hash=?",
			generation, toHash, content, ms(s.now()), bot, chatID, messageID, fromHash)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		acquired = n == 1
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return generation, acquired, nil
}

// CompleteDashboardPatch promotes the pending content to the acknowledged
// view: the guarded fingerprint update commits only from the acquiring
// generation.
func (s *Store) CompleteDashboardPatch(ctx context.Context, bot, chatID, generation string) error {
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='live', content_hash=pending_hash, content=pending_content, "+
				"pending_hash='', pending_content='', generation='', cause='', updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='patching' AND generation=?",
			ms(s.now()), bot, chatID, generation)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard patch finalize raced or was superseded", ErrConflict)
		}
		return nil
	})
}

// ReleaseDashboardPatch rolls an in-flight patch back to the live card
// with its previous acknowledged view after a definite, not-applied
// refusal: the next refresh simply retries from the same fingerprint.
func (s *Store) ReleaseDashboardPatch(ctx context.Context, bot, chatID, generation string) error {
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='live', pending_hash='', pending_content='', generation='', updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='patching' AND generation=?",
			ms(s.now()), bot, chatID, generation)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard patch release raced or was superseded", ErrConflict)
		}
		return nil
	})
}

// ReleaseDashboardReplacement performs the authorized replacement release:
// an exact disappearance of THIS card message was proven — either by the
// official missing/recalled PATCH response, or by the strict read-only GET
// (deleted marker / exact deletion code) — so the row returns to absent
// from any of the card-holding states (patching, quarantined, retiring,
// unpinning). The release must present the nonempty owning generation and
// the exact replaced message id; the pin marker is reset to pending so the
// fresh card is pinned anew, and the replaced message id is recorded as the
// replacement lineage in cause so the replacement create's UUID stays
// distinct from the dead card's.
func (s *Store) ReleaseDashboardReplacement(ctx context.Context, bot, chatID, generation, oldMessageID string) error {
	if generation == "" {
		return fmt.Errorf("%w: dashboard replacement requires the owning generation", ErrConflict)
	}
	if oldMessageID == "" {
		return fmt.Errorf("%w: dashboard replacement requires the replaced message id", ErrConflict)
	}
	cause := DashboardReplacedCausePrefix + oldMessageID
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='absent', message_id='', content_hash='', content='', "+
				"pending_hash='', pending_content='', generation='', pin_state=?, cause=?, updated_at=? "+
				"WHERE bot=? AND chat_id=? AND message_id=? AND generation=? "+
				"AND state IN ('patching','quarantined','retiring','unpinning')",
			DashboardPinPending, dashboardCause(cause), ms(s.now()), bot, chatID, oldMessageID, generation)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard replacement raced or was superseded", ErrConflict)
		}
		return nil
	})
}

// QuarantineDashboard durably parks an uncertain outcome. It accepts only
// an in-flight row (creating | patching) owned by the given generation and
// keeps message_id, the owning generation (the attempt identity a later
// reconciliation release must present) and the pending reconciliation
// content; quarantine survives restarts and blocks both re-dispatch and
// replacement.
func (s *Store) QuarantineDashboard(ctx context.Context, bot, chatID, generation, cause string) error {
	if cause == "" {
		cause = "unknown outcome"
	}
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='quarantined', cause=?, updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state IN ('creating','patching') AND generation=?",
			dashboardCause(cause), ms(s.now()), bot, chatID, generation)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard quarantine raced or was superseded", ErrConflict)
		}
		return nil
	})
}

// ReleaseDashboardQuarantine publishes a proven-equality reconciliation
// result. The release must present the quarantined attempt's identity —
// the owning generation and the pending fingerprint the read-only GET
// proved on the remote card — so a stale reconciler can never publish a
// foreign or outdated view: the row returns to live with that exact
// acknowledged view and the pending reconciliation content is dropped.
func (s *Store) ReleaseDashboardQuarantine(ctx context.Context, bot, chatID, generation, toHash, toContent string) error {
	if generation == "" || toHash == "" {
		return fmt.Errorf("%w: dashboard quarantine release requires the attempt generation and the proven fingerprint", ErrConflict)
	}
	if _, err := dashboardContent(toContent); err != nil {
		return err
	}
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='live', content_hash=pending_hash, content=pending_content, "+
				"pending_hash='', pending_content='', cause='', generation='', updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='quarantined' AND generation=? AND pending_hash=?",
			ms(s.now()), bot, chatID, generation, toHash)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard quarantine release raced or the row is not quarantined", ErrConflict)
		}
		return nil
	})
}

// RefuseDashboardPin records a Feishu-confirmed pin permission refusal
// (structured 400/403 business codes surfaced by the transport as
// ErrDashboardPinRefused) with the same CAS shape as FinishDashboardPin:
// only an in-flight pinning marker for the exact message id transitions,
// to the terminal DashboardPinRefused. Like every post-pending pin state it
// is never retried.
func (s *Store) RefuseDashboardPin(ctx context.Context, bot, chatID, messageID string) error {
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET pin_state=?, updated_at=? "+
				"WHERE bot=? AND chat_id=? AND message_id=? AND pin_state='pinning'",
			DashboardPinRefused, ms(s.now()), bot, chatID, messageID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard pin refusal raced or was already terminal", ErrConflict)
		}
		return nil
	})
}

// BeginDashboardPin compare-and-sets the one-shot pin marker
// pending → pinning for the exact card message id. acquired=false (or a
// stale pinning left by a crashed process) means the pin was already
// attempted: never retried.
func (s *Store) BeginDashboardPin(ctx context.Context, bot, chatID, messageID string) (bool, error) {
	var acquired bool
	err := s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET pin_state='pinning', updated_at=? "+
				"WHERE bot=? AND chat_id=? AND message_id=? AND state='live' AND pin_state='pending'",
			ms(s.now()), bot, chatID, messageID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		acquired = n == 1
		return nil
	})
	return acquired, err
}

// FinishDashboardPin records the terminal pin outcome for the exact card
// message id. A pinning marker left behind by a crashed process stays
// as-is: the pin is never retried.
func (s *Store) FinishDashboardPin(ctx context.Context, bot, chatID, messageID string, pinned bool) error {
	to := DashboardPinFailed
	if pinned {
		to = DashboardPinPinned
	}
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET pin_state=?, updated_at=? "+
				"WHERE bot=? AND chat_id=? AND message_id=? AND pin_state='pinning'",
			to, ms(s.now()), bot, chatID, messageID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard pin finalize raced or was already terminal", ErrConflict)
		}
		return nil
	})
}

// MarkDashboardRetiring compare-and-sets an in-flight PATCH row to
// retiring: the exact card message was proven missing/recalled (official
// PATCH disappearance response), so the row leaves the dispatching path and
// enters the unpin-or-fast-path release. Only the owning generation and the
// exact message id may mark it.
func (s *Store) MarkDashboardRetiring(ctx context.Context, bot, chatID, generation, messageID string) error {
	if generation == "" || messageID == "" {
		return fmt.Errorf("%w: dashboard retiring requires the owning generation and the exact message id", ErrConflict)
	}
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='retiring', updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='patching' AND generation=? AND message_id=?",
			ms(s.now()), bot, chatID, generation, messageID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard retiring raced or was superseded", ErrConflict)
		}
		return nil
	})
}

// BeginDashboardUnpin compare-and-sets retiring → unpinning, and only when
// the old card's pin might have landed. Older failed markers include
// uncertain outcomes. A pending or refused pin needs no unpin round trip
// — the guarded fast path (ReleaseDashboardUnpinned) releases directly.
func (s *Store) BeginDashboardUnpin(ctx context.Context, bot, chatID, generation, messageID string) error {
	if generation == "" || messageID == "" {
		return fmt.Errorf("%w: dashboard unpin requires the owning generation and the exact message id", ErrConflict)
	}
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='unpinning', updated_at=? "+
				"WHERE bot=? AND chat_id=? AND state='retiring' AND generation=? AND message_id=? "+
				"AND pin_state IN ('pinning','pinned','failed')",
			ms(s.now()), bot, chatID, generation, messageID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard unpin raced or the old pin was never dispatched", ErrConflict)
		}
		return nil
	})
}

// ReleaseDashboardUnpinned is the stronger-guarded no-pin fast path. It
// releases the replacement only from retiring while the pin was never
// dispatched (pending) or was definitively refused, or from unpinning after
// the affirmative unpin receipt the caller presents; the owning generation
// and the exact message id are mandatory. Any other state or pin marker is
// a conflict — the proven-disappearance release
// (ReleaseDashboardReplacement) owns those transitions.
func (s *Store) ReleaseDashboardUnpinned(ctx context.Context, bot, chatID, generation, messageID string) error {
	if generation == "" || messageID == "" {
		return fmt.Errorf("%w: dashboard unpinned release requires the owning generation and the exact message id", ErrConflict)
	}
	cause := DashboardReplacedCausePrefix + messageID
	return s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"UPDATE dashboard_cards SET state='absent', message_id='', content_hash='', content='', "+
				"pending_hash='', pending_content='', generation='', pin_state=?, cause=?, updated_at=? "+
				"WHERE bot=? AND chat_id=? AND generation=? AND message_id=? "+
				"AND ((state='retiring' AND pin_state IN ('pending','refused')) OR state='unpinning')",
			DashboardPinPending, dashboardCause(cause), ms(s.now()), bot, chatID, generation, messageID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("%w: dashboard unpinned release raced or is not eligible", ErrConflict)
		}
		return nil
	})
}

// EnsureDashboardSchema idempotently applies the dashboard DDL. Databases
// already stamped at the current schema version by an earlier binary never
// re-run migrate(), so the enabled dashboard worker calls this once at
// startup: existing stamped databases gain the table without touching any
// row; fresh and migrated databases (where baseSchema already created it)
// are untouched no-ops.
func (s *Store) EnsureDashboardSchema(ctx context.Context) error {
	return s.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(dashboardSchema); err != nil {
			return fmt.Errorf("dashboard schema: %w", err)
		}
		return nil
	})
}
