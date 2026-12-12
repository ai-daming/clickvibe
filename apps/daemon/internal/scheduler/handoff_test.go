package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDispatchOwnedAccountsForAdoptionAndStopsClaimsBeforeExecution(t *testing.T) {
	runCtx, stopRun := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopRun()
	claimCtx, stopClaim := context.WithCancel(runCtx)
	defer stopClaim()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 50)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const repo = "fixture/handoff"
	now := time.Now()
	if _, err := db.GetOrStartCursor(runCtx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(runCtx, repo, now, []store.Task{
		{IssueKey: repo + "#1", IssueNumber: 1, Repo: repo, State: store.Queued, CreatedAt: now},
		{IssueKey: repo + "#2", IssueNumber: 2, Repo: repo, State: store.Queued, CreatedAt: now.Add(time.Second)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	task, claimed, err := db.Claim(runCtx, 1, []string{repo})
	if err != nil || !claimed {
		t.Fatalf("initial claim: %v %v", claimed, err)
	}
	adoptedDone := make(chan error, 1)
	entered := make(chan context.Context, 1)
	checked := make(chan struct{}, 2)
	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		DispatchOwned(claimCtx, runCtx, db, 2, func(context.Context) ([]store.RepoAdmission, error) {
			select {
			case checked <- struct{}{}:
			default:
			}
			return []store.RepoAdmission{{Repo: repo, MaxActiveTasks: 1}}, nil
		}, func(ctx context.Context, _ store.Task) error {
			entered <- ctx
			<-ctx.Done()
			return ctx.Err()
		}, nil, []Adopted{{Task: task, Done: adoptedDone}}, nil)
	}()
	defer func() {
		stopRun()
		select {
		case adoptedDone <- nil:
		default:
		}
		<-dispatchDone
	}()
	select {
	case <-checked:
	case <-runCtx.Done():
		t.Fatal(runCtx.Err())
	}
	select {
	case <-checked:
	case <-runCtx.Done():
		t.Fatal(runCtx.Err())
	}
	// The second snapshot read guarantees the first claim pass completed.
	queued, _, err := db.Tasks(runCtx, store.Filter{Repo: repo, State: store.Queued})
	if err != nil || len(queued) != 1 || queued[0].IssueNumber != 2 {
		t.Fatalf("same-repo work must stay queued while adoption fills the repo cap: %+v (%v)", queued, err)
	}
	if _, err := db.UpdateTask(runCtx, task.ID, store.Running, func(t *store.Task) error {
		t.State = store.Merged
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	adoptedDone <- nil
	select {
	case current := <-entered:
		stopClaim()
		if err := current.Err(); err != nil {
			t.Fatalf("admission shutdown cancelled an active execution: %v", err)
		}
	case <-runCtx.Done():
		t.Fatal(runCtx.Err())
	}
}
