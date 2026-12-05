package store

// Permanent dispatch claims for the scheduled attention digest (issue #242).
// The model is deliberately minimal: one insert-once row per
// (bot, chat_id, canonical repo, window identity). The row's existence —
// never its state — is the suppression rule: exactly the caller that created
// it may attempt the window's single card POST; a confirmed Feishu card
// refusal alone permits that same caller to follow up with the distinct-UUID
// text fallback inside the same call. Every other outcome (crash before or
// after the POST, transport failure, ambiguous acknowledgement, throttle)
// leaves the claim in place and therefore suppresses all future posts for
// that window. There are no resume states and no persisted render bodies:
// dispatch never resumes across passes.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// DigestKey identifies one deterministic digest dispatch window: the route
// group (bot/chat), the canonical repository, and the window identity.
//
// WindowStart is identity only: the window's civil local date and trigger
// wall-clock time encoded as a UTC wall-clock time (e.g.
// 2026-06-08T00:01:00Z stands for the local 00:01 trigger on that civil
// day). It is deliberately NOT a physical instant — DST must never
// normalize it — and window length is never derived from it. Encoding as
// UTC keeps the identity deterministic across restarts, timezone database
// updates and repeated (fall-back) wall-clock windows, and its Unix
// rendering stays decimal digits, which keeps UUID preimages collision-free
// (see app.digestUUIDKey): bot names carry no ':' (identifier grammar),
// canonical repos carry no ':', and the trailing identity is digits, so the
// preimage parses uniquely right-to-left.
type DigestKey struct {
	Bot         string
	ChatID      string
	Repo        string // canonical lower-case owner/repo
	WindowStart time.Time
}

// ClaimDigest inserts the permanent claim for a window and reports whether
// this call created it. Only a first=true caller may attempt the window's
// single card POST; first=false means the window is already claimed (this
// or a previous process) and must never be dispatched again.
func (s *Store) ClaimDigest(ctx context.Context, key DigestKey) (bool, error) {
	if key.Bot == "" || key.ChatID == "" || key.Repo == "" || key.WindowStart.IsZero() {
		return false, fmt.Errorf("%w: digest claim requires bot, chat, repo and window identity", ErrConflict)
	}
	claimed := false
	err := s.Change(ctx, func(tx *Tx) error {
		res, err := tx.Exec(
			"INSERT INTO digest_claims (bot, chat_id, repo, window_start_ms, created_at) VALUES (?,?,?,?,?) ON CONFLICT (bot, chat_id, repo, window_start_ms) DO NOTHING",
			key.Bot, key.ChatID, key.Repo, ms(key.WindowStart), ms(s.now()))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n == 1
		return nil
	})
	return claimed, err
}

// DigestClaimExists reports whether a window is permanently claimed. A
// claimed window is never dispatched again by any later pass.
func (s *Store) DigestClaimExists(ctx context.Context, key DigestKey) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		"SELECT 1 FROM digest_claims WHERE bot=? AND chat_id=? AND repo=? AND window_start_ms=?",
		key.Bot, key.ChatID, key.Repo, ms(key.WindowStart)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
