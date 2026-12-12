// Package store persists all feishu-bridge durable state: inbound event
// dedup, intake sessions, collected messages, attachments, thread bindings,
// deferred daemon work, the Feishu send outbox and SSE cursors.
//
// The database is guarded by an exclusive non-blocking flock on
// "<database>.lock" so exactly one bridge process can own it, the data file
// is forced to mode 0600, and SQLite runs in WAL mode with a busy timeout
// and foreign keys enabled.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/sqlitebackup"
	_ "modernc.org/sqlite"
)

// schemaVersion is the authoritative schema version this binary migrates to.
// Databases written before version stamping existed (user_version 0) cover
// both brand-new files and every historical bridge database; migrate()
// stamps schemaVersion after its idempotent DDL commits, and Open rejects
// databases stamped by a newer binary. Bump it together with a new additive
// migration step.
//
// Version 2 (issue #242) adds the digest_claims table backing the scheduled
// attention digest. Issue #417's topic_messages table rides on baseSchema
// (fresh and migrated databases) and is re-applied idempotently by
// ensureTopicTimelineSchema on writable opens of databases already stamped
// at version 2 by an earlier binary — the same pattern as dashboard_cards
// and the Intake outbox indexes — so no snapshot-bearing migration is
// needed for this additive table.
const schemaVersion = 2

// Intake lifecycle states. Transitions are explicit and restricted; see
// TransitionIntake and CompletePromotion.
const (
	IntakeCollecting       = "collecting"
	IntakePromoting        = "promoting"
	IntakePromoted         = "promoted"
	IntakePromotionUnknown = "promotion_unknown"
	IntakeCancelled        = "cancelled"
)

// Exported state aliases; callers may use the shorter names.
const (
	Collecting       = IntakeCollecting
	Promoting        = IntakePromoting
	Promoted         = IntakePromoted
	PromotionUnknown = IntakePromotionUnknown
	Cancelled        = IntakeCancelled
)

// Row statuses for inbound events and outbox items.
const (
	InboundPending  = "pending"
	InboundComplete = "complete"

	OutboxPending = "pending"
	OutboxSent    = "sent"
	OutboxParked  = "parked"
)

// Chat message roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Sentinel errors. Missing records return ErrNotFound, ownership/state
// collisions return ErrConflict, and a deferred external binding reservation
// returns ErrPromotionPending.
var (
	ErrLocked           = errors.New("feishu-bridge database is locked by another process")
	ErrNotFound         = errors.New("record not found")
	ErrConflict         = errors.New("record state conflict")
	ErrPromotionPending = errors.New("promotion still in flight for repository")
)

// outboxRetryDeadline bounds how long a pending outbox item may stay
// unacknowledged. Feishu deduplicates client-generated UUIDs for about one
// hour, so past 55 minutes a retry could double-send and the item is parked
// for manual inspection instead.
const outboxRetryDeadline = 55 * time.Minute

type rowScanner interface {
	Scan(dest ...any) error
}

// Store owns the exclusive SQLite handle for one database file. The lock
// file handle is never inherited and is released together with the database
// handle by Close.
type Store struct {
	db   *sql.DB
	lock *os.File
	now  func() time.Time
}

// Open creates (or reopens) the SQLite database at path, acquires the
// single-instance flock, applies pragmas and migrates the schema without
// disturbing existing records. A second concurrent process receives
// ErrLocked.
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrLocked
		}
		return nil, err
	}
	if err := os.Chmod(lock.Name(), 0600); err != nil {
		_ = lock.Close()
		return nil, err
	}
	db, err := openDB(path)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	s := &Store{db: db, lock: lock, now: func() time.Time { return time.Now().UTC() }}
	needMigrate, err := prepareMigration(context.Background(), db, path)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = s.Close()
		return nil, err
	}
	if needMigrate {
		if err := s.migrate(); err != nil {
			_ = s.Close()
			return nil, err
		}
	} else if err := s.Change(context.Background(), func(tx *Tx) error {
		if err := installIntakeOutboxIndexes(tx); err != nil {
			return fmt.Errorf("install Intake outbox indexes: %s", RootReactionPersistenceCause(err))
		}
		if err := ensureTopicTimelineSchema(tx); err != nil {
			return fmt.Errorf("install topic timeline schema: %s", RootReactionPersistenceCause(err))
		}
		if err := ensureNoticeReceiptIndex(tx); err != nil {
			return fmt.Errorf("install notice receipt index: %s", RootReactionPersistenceCause(err))
		}
		if err := ensureWaitCauseGroupsSchema(tx); err != nil {
			return fmt.Errorf("install wait cause group schema: %s", RootReactionPersistenceCause(err))
		}
		return nil
	}); err != nil {
		_ = s.Close()
		return nil, err
	}
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		_ = s.Close()
		return nil, err
	}
	if mode != "wal" {
		_ = s.Close()
		return nil, fmt.Errorf("sqlite did not enter WAL mode: %s", mode)
	}
	if err := s.recoverRootReactionSends(context.Background()); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func openDB(path string) (*sql.DB, error) {
	return openDBDSN(path, "rwc")
}

// prepareMigration snapshots a database before an ascending migration
// (hot-upgrade.md §3.7, §9.1). Called from Open with the instance flock held
// and before the source database is chmodded or any DDL runs. It reports
// whether migrate() must run. A brand-new empty database (user_version 0,
// no schema) migrates fresh without a snapshot; user_version 0 with the
// expected legacy intakes table is every database written before version
// stamping existed: it is snapshotted, then migrated. Anything else — an
// unknown nonempty schema or a version beyond this binary — is rejected
// outright before anything is written or backed up.
func prepareMigration(ctx context.Context, db *sql.DB, path string) (bool, error) {
	version, err := sqlitebackup.UserVersion(ctx, db)
	if err != nil {
		return false, err
	}
	if version < 0 {
		return false, fmt.Errorf("invalid database schema version %d", version)
	}
	if version > schemaVersion {
		return false, fmt.Errorf("database schema version %d is newer than this bridge supports (%d); run a newer bridge before opening it", version, schemaVersion)
	}
	hasIntakes, err := hasLegacyIntakes(ctx, db)
	if err != nil {
		return false, err
	}
	if version == schemaVersion {
		if !hasIntakes {
			return false, fmt.Errorf("database claims the current schema version %d but lacks the expected tables; configure a separate Go bridge database file", schemaVersion)
		}
		return false, nil // current database: no migration, no snapshot
	}
	empty, err := sqlitebackup.IsEmpty(ctx, db)
	if err != nil {
		return false, err
	}
	if empty {
		return true, nil // brand-new database: migrate fresh, nothing to back up
	}
	if !hasIntakes {
		return false, fmt.Errorf("database contains another application's schema; configure a separate Go bridge database file")
	}
	if _, err := sqlitebackup.Backup(ctx, db, path); err != nil {
		return false, fmt.Errorf("pre-migration snapshot: %w", err)
	}
	return true, nil
}

// hasLegacyIntakes reports whether the intakes table — present in every
// historical bridge schema and in the current one — exists.
func hasLegacyIntakes(ctx context.Context, db *sql.DB) (bool, error) {
	var present bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='intakes')`).Scan(&present); err != nil {
		return false, fmt.Errorf("sqlitebackup: inspect intakes table: %w", err)
	}
	return present, nil
}

// OpenReadOnly opens an existing database through a mode=ro URI without
// creating directories or lock files, without chmod and without any schema
// write, so a CLI can inspect unknown/parked records from the WAL while a
// bridge process owns the database.
func OpenReadOnly(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path is required")
	}
	db, err := openDBDSN(path, "ro")
	if err != nil {
		return nil, err
	}
	return &Store{db: db, now: func() time.Time { return time.Now().UTC() }}, nil
}

func openDBDSN(path, mode string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: abs}
	query := dsn.Query()
	query.Set("mode", mode)
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "foreign_keys(ON)")
	dsn.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	// One connection serializes transactional writes and reads on the same
	// handle; nothing else shares it.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// Close releases the database handle and the instance lock.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	err := s.db.Close()
	if s.lock != nil {
		err = errors.Join(err, s.lock.Close())
	}
	return err
}

// Change runs fn inside a single write transaction, committing on success
// and rolling back on any error.
func (s *Store) Change(ctx context.Context, fn func(tx *Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&Tx{Tx: tx, ctx: ctx}); err != nil {
		return err
	}
	return tx.Commit()
}

// Tx is an in-flight transaction with context-bound helpers.
type Tx struct {
	*sql.Tx
	ctx context.Context
}

func (t *Tx) Exec(query string, args ...any) (sql.Result, error) {
	return t.ExecContext(t.ctx, query, args...)
}

func (t *Tx) Query(query string, args ...any) (*sql.Rows, error) {
	return t.QueryContext(t.ctx, query, args...)
}

func (t *Tx) QueryRow(query string, args ...any) *sql.Row {
	return t.QueryRowContext(t.ctx, query, args...)
}

// ms encodes an instant as unix milliseconds; the zero time encodes as 0.
func ms(instant time.Time) int64 {
	if instant.IsZero() {
		return 0
	}
	return instant.UnixMilli()
}

// fromMS decodes unix milliseconds; 0 decodes as the zero time.
func fromMS(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}

func ifMissing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
