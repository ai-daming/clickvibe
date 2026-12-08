package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"
)

// ErrAlreadyInitialized reports that at least one web user already exists.
var ErrAlreadyInitialized = errors.New("web auth already initialized")

// WebSessionTTL is the lifetime granted at creation or sliding renewal.
const WebSessionTTL = 30 * 24 * time.Hour

const webSessionRenewAfter = 24 * time.Hour

// WebUser is the public projection of a web account.
type WebUser struct {
	ID        int64
	Username  string
	Role      string
	Disabled  bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// WebCredentials is a verifier snapshot. Its password hash is sensitive.
type WebCredentials struct {
	UserID       int64
	PasswordHash string
	Disabled     bool
}

// WebSession is a session and its current public account projection.
type WebSession struct {
	User       WebUser
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
}

// NeedsRenewal reports whether this session has passed the 24-hour sliding
// renewal threshold. Call RenewWebSession after any required CSRF validation.
func (s WebSession) NeedsRenewal(now time.Time) bool {
	return now.Sub(s.LastSeenAt) > webSessionRenewAfter
}

const webSessionSelect = `SELECT u.id,u.username,u.role,u.disabled,u.created_at,u.updated_at,
	s.created_at,s.last_seen_at,s.expires_at
	FROM web_sessions s JOIN web_users u ON u.id=s.user_id
	WHERE s.token_hash=? AND s.expires_at>? AND u.disabled=0`

func readWebSession(row rowScanner) (WebSession, error) {
	var session WebSession
	var userCreated, userUpdated, sessionCreated, lastSeen, expires int64
	user := &session.User
	if err := row.Scan(&user.ID, &user.Username, &user.Role, &user.Disabled,
		&userCreated, &userUpdated, &sessionCreated, &lastSeen, &expires); err != nil {
		return WebSession{}, err
	}
	user.CreatedAt, user.UpdatedAt = fromNS(userCreated), fromNS(userUpdated)
	session.CreatedAt, session.LastSeenAt, session.ExpiresAt = fromNS(sessionCreated), fromNS(lastSeen), fromNS(expires)
	return session, nil
}

// SQLite diagnostics and scan failures can contain data from statements or
// rows. Keep the operation and SQLite result code, without the diagnostic text.
func webAuthError(operation string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, ErrNotFound):
		return ErrNotFound
	case errors.Is(err, ErrAlreadyInitialized):
		return ErrAlreadyInitialized
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: %w", operation, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: %w", operation, context.DeadlineExceeded)
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return fmt.Errorf("%s: sqlite error code %d", operation, sqliteErr.Code())
	}
	return fmt.Errorf("%s: database operation failed", operation)
}

// WebAuthInitialized checks whether any account exists, including disabled users.
func (s *Store) WebAuthInitialized(ctx context.Context) (bool, error) {
	var initialized bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM web_users)").Scan(&initialized)
	return initialized, webAuthError("check web auth initialization", err)
}

// SetupWebAuth atomically creates the first admin and its session. Pass an
// already normalized username, a password hash, and the SHA-256 token digest.
func (s *Store) SetupWebAuth(ctx context.Context, username, passwordHash string, digest [32]byte, now time.Time) (WebSession, error) {
	var session WebSession
	err := s.Change(ctx, func(tx *Tx) error {
		var id int64
		err := tx.QueryRow(`INSERT INTO web_users(username,password_hash,created_at,updated_at)
			SELECT ?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM web_users)
			RETURNING id`, username, passwordHash, ns(now), ns(now)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAlreadyInitialized
		}
		if err != nil {
			return err
		}
		session, err = insertWebSession(tx, id, passwordHash, digest, now)
		return err
	})
	if err != nil {
		return WebSession{}, webAuthError("set up web auth", err)
	}
	return session, nil
}

// LookupWebCredentials returns the verifier and disabled status for a
// normalized username. A missing account returns ErrNotFound.
func (s *Store) LookupWebCredentials(ctx context.Context, username string) (WebCredentials, error) {
	var credentials WebCredentials
	err := s.db.QueryRowContext(ctx, `SELECT id,password_hash,disabled FROM web_users WHERE username=?`, username).
		Scan(&credentials.UserID, &credentials.PasswordHash, &credentials.Disabled)
	if err != nil {
		return WebCredentials{}, webAuthError("look up web credentials", err)
	}
	return credentials, nil
}

// CreateWebSession issues a session only while the account is enabled and its
// hash still matches the snapshot used for password verification.
func (s *Store) CreateWebSession(ctx context.Context, userID int64, verifiedHash string, digest [32]byte, now time.Time) (WebSession, error) {
	var session WebSession
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		session, err = insertWebSession(tx, userID, verifiedHash, digest, now)
		return err
	})
	if err != nil {
		return WebSession{}, webAuthError("create web session", err)
	}
	return session, nil
}

func insertWebSession(tx *Tx, userID int64, verifiedHash string, digest [32]byte, now time.Time) (WebSession, error) {
	var insertedID int64
	if err := tx.QueryRow(`INSERT INTO web_sessions(token_hash,user_id,created_at,last_seen_at,expires_at)
		SELECT ?,id,?,?,? FROM web_users WHERE id=? AND password_hash=? AND disabled=0
		RETURNING user_id`,
		digest[:], ns(now), ns(now), ns(now.Add(WebSessionTTL)), userID, verifiedHash).Scan(&insertedID); err != nil {
		return WebSession{}, err
	}
	return readWebSession(tx.QueryRow(webSessionSelect, digest[:], ns(now)))
}

// LookupWebSession reads a session and its account without renewal. Missing,
// expired and disabled sessions return ErrNotFound.
func (s *Store) LookupWebSession(ctx context.Context, digest [32]byte, now time.Time) (WebSession, error) {
	session, err := readWebSession(s.db.QueryRowContext(ctx, webSessionSelect, digest[:], ns(now)))
	return session, webAuthError("look up web session", err)
}

// RenewWebSession returns the effective live session. It extends the expiry to
// now+WebSessionTTL only after the last-seen time is more than 24 hours old.
// A concurrent renewal returns the updated session without another update.
func (s *Store) RenewWebSession(ctx context.Context, digest [32]byte, now time.Time) (WebSession, error) {
	var session WebSession
	err := s.Change(ctx, func(tx *Tx) error {
		current, err := readWebSession(tx.QueryRow(webSessionSelect, digest[:], ns(now)))
		if err != nil {
			return err
		}
		if !current.NeedsRenewal(now) {
			session = current
			return nil
		}
		if _, err := tx.Exec(`UPDATE web_sessions SET last_seen_at=?,expires_at=?
			WHERE token_hash=? AND expires_at>? AND last_seen_at<?
			AND user_id IN (SELECT id FROM web_users WHERE disabled=0)`,
			ns(now), ns(now.Add(WebSessionTTL)), digest[:], ns(now), ns(now.Add(-webSessionRenewAfter))); err != nil {
			return err
		}
		session, err = readWebSession(tx.QueryRow(webSessionSelect, digest[:], ns(now)))
		return err
	})
	if err != nil {
		return WebSession{}, webAuthError("renew web session", err)
	}
	return session, nil
}

// DeleteWebSession revokes one session. An absent digest is a no-op.
func (s *Store) DeleteWebSession(ctx context.Context, digest [32]byte) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM web_sessions WHERE token_hash=?", digest[:])
	return webAuthError("delete web session", err)
}

// ChangeWebPassword checks the presenting session, account and verified hash
// in the update and revokes the account's other sessions in the same transaction.
func (s *Store) ChangeWebPassword(ctx context.Context, digest [32]byte, verifiedHash, newHash string, now time.Time) error {
	err := s.Change(ctx, func(tx *Tx) error {
		var userID int64
		if err := tx.QueryRow(`UPDATE web_users SET password_hash=?,updated_at=?
			WHERE password_hash=? AND disabled=0 AND id=(
				SELECT user_id FROM web_sessions WHERE token_hash=? AND expires_at>?)
			RETURNING id`, newHash, ns(now), verifiedHash, digest[:], ns(now)).Scan(&userID); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM web_sessions WHERE user_id=? AND token_hash<>?", userID, digest[:])
		return err
	})
	return webAuthError("change web password", err)
}

// ResetWebPassword replaces the verifier for a normalized username and
// revokes all of its sessions atomically. A missing account returns ErrNotFound.
func (s *Store) ResetWebPassword(ctx context.Context, username, newHash string, now time.Time) error {
	err := s.Change(ctx, func(tx *Tx) error {
		var userID int64
		if err := tx.QueryRow(`UPDATE web_users SET password_hash=?,updated_at=?
			WHERE username=? RETURNING id`, newHash, ns(now), username).Scan(&userID); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM web_sessions WHERE user_id=?", userID)
		return err
	})
	return webAuthError("reset web password", err)
}

// ListWebUsers selects the public fields of each account in ID order.
func (s *Store) ListWebUsers(ctx context.Context) ([]WebUser, error) {
	const operation = "list web users"
	rows, err := s.db.QueryContext(ctx, `SELECT id,username,role,disabled,created_at,updated_at FROM web_users ORDER BY id`)
	if err != nil {
		return nil, webAuthError(operation, err)
	}
	defer rows.Close()
	users := []WebUser{}
	for rows.Next() {
		var user WebUser
		var created, updated int64
		if err := rows.Scan(&user.ID, &user.Username, &user.Role, &user.Disabled, &created, &updated); err != nil {
			return nil, webAuthError(operation, err)
		}
		user.CreatedAt, user.UpdatedAt = fromNS(created), fromNS(updated)
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, webAuthError(operation, err)
	}
	return users, nil
}

// DeleteExpiredWebSessions deletes sessions expiring at or before now.
func (s *Store) DeleteExpiredWebSessions(ctx context.Context, now time.Time) (int64, error) {
	var removed int64
	err := s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec("DELETE FROM web_sessions WHERE expires_at<=?", ns(now))
		if err != nil {
			return err
		}
		removed, err = result.RowsAffected()
		return err
	})
	if err != nil {
		return 0, webAuthError("delete expired web sessions", err)
	}
	return removed, nil
}

// IsWebAdmin checks current authorization within the action transaction.
func (tx *Tx) IsWebAdmin(id int64) (bool, error) {
	var allowed bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM web_users WHERE id=? AND role='admin' AND disabled=0)", id).Scan(&allowed)
	return allowed, err
}
