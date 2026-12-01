package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

const (
	WaitingDeps  = "waiting_deps"
	Queued       = "queued"
	Evaluating   = "evaluating"
	NeedsInput   = "needs_input"
	Executing    = "executing"
	Reviewing    = "reviewing"
	ReadyToMerge = "ready_to_merge"
	Merging      = "merging"
	Merged       = "merged"
	Reconcile    = "reconcile"
	Cancelled    = "cancelled"
)

var (
	ErrLocked   = errors.New("state database is locked by a running daemon")
	ErrNotFound = errors.New("record not found")
	ErrConflict = errors.New("record state changed")
)

type Store struct {
	db        *sql.DB
	lock      *os.File
	retention int
}

func Open(path string, retention int) (*Store, error) {
	if retention < 1 {
		return nil, errors.New("event retention must be positive")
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
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	s, err := open(path, false)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	s.lock = lock
	s.retention = retention
	if err := s.migrate(); err != nil {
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
	return s, nil
}

func OpenReadOnly(path string) (*Store, error) {
	return open(path, true)
}

func open(path string, readOnly bool) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	mode := "rwc"
	if readOnly {
		mode = "ro"
	}
	url := url.URL{Scheme: "file", Path: abs}
	query := url.Query()
	query.Set("mode", mode)
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "foreign_keys(ON)")
	url.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", url.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	err := s.db.Close()
	if s.lock != nil {
		err = errors.Join(err, s.lock.Close())
	}
	return err
}

func (s *Store) Change(ctx context.Context, fn func(*Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&Tx{Tx: tx, context: ctx, retention: s.retention}); err != nil {
		return err
	}
	return tx.Commit()
}

type Tx struct {
	*sql.Tx
	context   context.Context
	retention int
}

func (t *Tx) Exec(query string, args ...any) (sql.Result, error) {
	return t.ExecContext(t.context, query, args...)
}

func (t *Tx) Query(query string, args ...any) (*sql.Rows, error) {
	return t.QueryContext(t.context, query, args...)
}

func (t *Tx) QueryRow(query string, args ...any) *sql.Row {
	return t.QueryRowContext(t.context, query, args...)
}

func ns(instant time.Time) int64 {
	if instant.IsZero() {
		return 0
	}
	return instant.UnixNano()
}

func fromNS(timestamp int64) time.Time {
	if timestamp == 0 {
		return time.Time{}
	}
	return time.Unix(0, timestamp).UTC()
}

func encode(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}

func decode(name, data string, destination any) error {
	if err := json.Unmarshal([]byte(data), destination); err != nil {
		return fmt.Errorf("invalid persisted %s: %w", name, err)
	}
	return nil
}

func ifMissing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
