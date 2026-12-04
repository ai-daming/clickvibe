package scheduler

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// TestDispatchWithWakeAdmitsImmediately verifies that a queued task is
// admitted promptly once a wake fires: the dispatcher is started first and
// the wake is re-armed after the task is queued, so only a wake pass (not the
// startup pass) can admit it within the test deadline.
func TestDispatchWithWakeAdmitsImmediately(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	repo := "org/repo"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	wake := make(chan struct{}, 1)
	var executions atomic.Int32

	go DispatchWithWake(ctx, db, 2, func(context.Context) ([]string, error) {
		return []string{repo}, nil
	}, func(context.Context, store.Task) error {
		if executions.Add(1) == 1 {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		return nil
	}, wake)

	// Arm a wake only after the startup pass has certainly finished (it found
	// nothing), then queue the task and re-arm the wake each round.
	time.Sleep(400 * time.Millisecond)
	for {
		if err := db.CommitDiscovery(ctx, repo, time.Now().UTC(), []store.Task{
			{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: time.Now().UTC()},
		}, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case wake <- struct{}{}:
		default:
		}
		select {
		case <-started:
			return
		case <-ctx.Done():
			t.Fatal("wake did not trigger admission")
		case <-time.After(150 * time.Millisecond):
			// re-arm and retry
		}
	}
}
