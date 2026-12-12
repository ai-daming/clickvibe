package board

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestBoardReadHistoryFailureDoesNotChangeHTTP(t *testing.T) {
	db := openStore(t)
	seedTask(t, db, "task", "team/project", 7)
	createActor(t, db, "task:lead", "task", "lead")
	service := New(db, nil)
	token, release, err := service.Register(t.Context(), Identity{TaskID: "task", Role: "lead", ActorID: "task:lead"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	get := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/board/posts?q=empty", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		service.ServeHTTP(response, req)
		return response
	}
	baseline := get()
	if baseline.Code != http.StatusOK {
		t.Fatal(baseline.Body.String())
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`DROP TABLE board_reads`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	recorder := newReadRecorder(2, db.InsertBoardRead)
	defer recorder.close()
	service.onRead = recorder.record
	for range 2 {
		response := get()
		if response.Code != baseline.Code || response.Body.String() != baseline.Body.String() {
			t.Fatalf("response changed: %d %s", response.Code, response.Body)
		}
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`DROP TABLE board_posts`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if response := get(); response.Code != http.StatusInternalServerError {
		t.Fatalf("query failure: %d", response.Code)
	}
	recorder.close()
	if recorder.failed.Load() != 2 || recorder.dropped.Load() != 0 {
		t.Fatalf("expected two empty reads and no failed query in history: failed=%d dropped=%d", recorder.failed.Load(), recorder.dropped.Load())
	}
}

func TestBoardReadRecorderBackpressure(t *testing.T) {
	started := make(chan struct{})
	unblock := make(chan struct{})
	var saved []store.BoardRead
	recorder := newReadRecorder(1, func(ctx context.Context, read store.BoardRead) error {
		saved = append(saved, read)
		if len(saved) == 1 {
			close(started)
			select {
			case <-unblock:
			case <-ctx.Done():
				t.Error("enqueue waited for storage")
			}
			return errors.New("sensitive database error")
		}
		return nil
	})
	defer recorder.close()
	origin := store.BoardOrigin{Repo: "team/project", Issue: 17}
	before := time.Now()
	recorder.record(Identity{TaskID: "task", Role: "lead", ActorID: "lead-1"}, origin, origin.Repo, 0, "", nil)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not start")
	}
	reviewer := Identity{TaskID: "task", Role: "reviewer", RunID: 42}
	recorder.record(reviewer, origin, "team/other", 8, "线索", []int64{10, 7})
	recorder.record(reviewer, origin, "team/other", 8, "线索", []int64{10, 7})
	after := time.Now()
	close(unblock)
	recorder.close()
	if len(saved) != 2 || recorder.dropped.Load() != 1 || recorder.failed.Load() != 1 {
		t.Fatalf("attempts=%d dropped=%d failed=%d", len(saved), recorder.dropped.Load(), recorder.failed.Load())
	}
	if saved[0].ReaderID != "lead-1" || len(saved[0].PostIDs) != 0 {
		t.Fatalf("lead: %+v", saved[0])
	}
	read := saved[1]
	if read.ReadAt.Before(before) || read.ReadAt.After(after) || read.ReaderID != "42" || read.ReaderRole != "reviewer" ||
		read.TaskID != "task" || read.Repo != origin.Repo || read.Issue != 17 || read.TargetRepo != "team/other" ||
		read.TargetIssue != 8 || read.Query != "线索" || !slices.Equal(read.PostIDs, []int64{10, 7}) {
		t.Fatalf("reviewer: %+v", read)
	}
	recorder.record(reviewer, origin, origin.Repo, 0, "", nil)
}
