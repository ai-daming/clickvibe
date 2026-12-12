package board

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func NewWithReadHistory(db *store.Store, managed func(string) bool) (*Service, func()) {
	service := New(db, managed)
	recorder := newReadRecorder(128, db.InsertBoardRead)
	service.onRead = recorder.record
	return service, recorder.close
}

type readRecorder struct {
	mu      sync.Mutex
	closed  bool
	queue   chan store.BoardRead
	done    chan struct{}
	cancel  context.CancelFunc
	dropped atomic.Uint64
	failed  atomic.Uint64
}

func newReadRecorder(capacity int, insert func(context.Context, store.BoardRead) error) *readRecorder {
	ctx, cancel := context.WithCancel(context.Background())
	recorder := &readRecorder{queue: make(chan store.BoardRead, capacity), done: make(chan struct{}), cancel: cancel}
	go recorder.run(ctx, insert)
	return recorder
}

func (rec *readRecorder) record(id Identity, origin store.BoardOrigin, repo string, issue int, query string, posts []int64) {
	read := store.BoardRead{
		ReadAt: time.Now().UTC(), ReaderRole: id.Role, ReaderID: id.boardID(), ReaderLabel: origin.AuthorLabel,
		TaskID: id.TaskID, Repo: origin.Repo, Issue: origin.Issue,
		TargetRepo: repo, TargetIssue: issue, Query: query, PostIDs: posts,
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.closed {
		return
	}
	select {
	case rec.queue <- read:
	default:
		rec.dropped.Add(1)
	}
}

func (rec *readRecorder) run(ctx context.Context, insert func(context.Context, store.BoardRead) error) {
	defer close(rec.done)
	var reported uint64
	report := func() {
		dropped, failed := rec.dropped.Load(), rec.failed.Load()
		if dropped+failed != reported {
			slog.Warn("board read history: records lost", "queue_full", dropped, "sqlite_write_failed", failed)
			reported = dropped + failed
		}
	}
	defer report()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			report()
		case read, ok := <-rec.queue:
			if !ok {
				return
			}
			writeCtx, cancel := context.WithTimeout(ctx, time.Second)
			err := insert(writeCtx, read)
			cancel()
			if err != nil {
				rec.failed.Add(1)
			}
		}
	}
}

func (rec *readRecorder) close() {
	rec.mu.Lock()
	if !rec.closed {
		rec.closed = true
		close(rec.queue)
	}
	rec.mu.Unlock()
	timer := time.AfterFunc(2*time.Second, rec.cancel)
	<-rec.done
	timer.Stop()
	rec.cancel()
}
