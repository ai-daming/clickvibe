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
	"sync"
	"sync/atomic"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	WaitingDeps  = "waiting_deps"
	Queued       = "queued"
	Running      = "running"
	NeedsInput   = "needs_input"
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

	ErrBaseBranchRequired = errors.New("base branch is required")
	ErrBaseBranchMetadata = errors.New("task base branch metadata is invalid")
	ErrBaseBranchMismatch = errors.New("base branch candidate differs from the declared override")
)

type Store struct {
	db                  *sql.DB
	workerHomes         string
	lock                *os.File
	retention           int
	watchMu             sync.Mutex
	watches             map[string]map[chan struct{}]struct{}
	unattachedRunners   atomic.Pointer[unattachedRunnerCounts]
	holdsMu             sync.Mutex
	holds               map[string]string
	failedFinalizations map[string]int64
	// clock overrides the wall clock used by the admission due gate and
	// wait scheduling for deterministic tests; nil keeps time.Now.
	clock func() time.Time
}

// SetClock installs a deterministic wall clock for the durable admission
// due gate (including hosted-CI waits, issue #515). Nil restores time.Now.
func (s *Store) SetClock(clock func() time.Time) { s.clock = clock }

func (s *Store) nowUTC() time.Time {
	if s.clock != nil {
		return s.clock().UTC()
	}
	return time.Now().UTC()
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
	if err := sysproc.TryLock(lock); err != nil {
		_ = lock.Close()
		if errors.Is(err, sysproc.ErrLockBusy) {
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
	if err := prepareMigration(context.Background(), s.db, path); err != nil {
		_ = s.Close()
		return nil, err
	}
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
	if _, err := s.db.Exec(`UPDATE task_specs SET status='pending',generation=generation+1 WHERE status='analyzing'`); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("recover interrupted spec analysis: %w", err)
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
	return &Store{db: db, workerHomes: abs + ".workers"}, nil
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
		return changeError(ctx, err)
	}
	defer tx.Rollback()
	change := &Tx{Tx: tx, context: ctx, retention: s.retention}
	if err := fn(change); err != nil {
		return changeError(ctx, err)
	}
	if err := tx.Commit(); err != nil {
		return changeError(ctx, err)
	}
	if len(change.changedTasks) > 0 {
		s.signalTasks(change.changedTasks)
	}
	return nil
}

func changeError(ctx context.Context, err error) error {
	ctxErr := ctx.Err()
	if ctxErr == nil {
		return err
	}
	// database/sql can roll back a canceled transaction before the next
	// operation observes cancellation, causing it to return ErrTxDone.
	if err == sql.ErrTxDone {
		return ctxErr
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_INTERRUPT {
		return errors.Join(ctxErr, err)
	}
	return err
}

type Tx struct {
	*sql.Tx
	context      context.Context
	retention    int
	changedTasks map[string]struct{}
}

func (t *Tx) signalTask(id string) {
	if t.changedTasks == nil {
		t.changedTasks = make(map[string]struct{})
	}
	t.changedTasks[id] = struct{}{}
}

// WatchTask returns coalesced hints to reread committed task state and mailbox
// entries. Register before the initial read and unsubscribe when done.
func (s *Store) WatchTask(taskID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.watchMu.Lock()
	if s.watches == nil {
		s.watches = make(map[string]map[chan struct{}]struct{})
	}
	if s.watches[taskID] == nil {
		s.watches[taskID] = make(map[chan struct{}]struct{})
	}
	s.watches[taskID][ch] = struct{}{}
	s.watchMu.Unlock()
	return ch, func() {
		s.watchMu.Lock()
		defer s.watchMu.Unlock()
		delete(s.watches[taskID], ch)
		if len(s.watches[taskID]) == 0 {
			delete(s.watches, taskID)
		}
	}
}

func (s *Store) signalTasks(tasks map[string]struct{}) {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	for taskID := range tasks {
		for watcher := range s.watches[taskID] {
			select {
			case watcher <- struct{}{}:
			default:
			}
		}
	}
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
