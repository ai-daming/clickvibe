package scheduler

// The durable hosted-CI wait (issue #515) rides the shared admission: the
// dispatch loop claims a due parked wait through the ordinary claim path,
// releases its slot while parked, and keeps a not-yet-due wait out without
// blocking other repos.

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// dispatchCIFixture seeds one repo with one claimed task and returns the
// store.
func dispatchCIFixture(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func seedClaimed(t *testing.T, db *store.Store, repo string, number int) store.Task {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{IssueKey: repo + "#" + strconv.Itoa(number),
		Repo: repo, IssueNumber: number, Title: "fixture", State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	if _, err := db.UpdateTask(ctx, claimed.ID, store.Running, func(current *store.Task) error {
		current.State = store.Reviewing
		current.PRNumber = 40 * number
		current.ReviewedSHA = strings.Repeat("a", 40)
		current.ReviewedBaseSHA = strings.Repeat("b", 40)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	return current
}

func seedQueued(t *testing.T, db *store.Store, repo string, number int) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Add(time.Duration(number) * time.Second)
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{IssueKey: repo + "#" + strconv.Itoa(number),
		Repo: repo, IssueNumber: number, Title: "second", State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
}

func parkCIWait(t *testing.T, db *store.Store, task store.Task, due time.Time) store.Task {
	t.Helper()
	record := &store.CIWait{
		Phase: store.CIWaitReviewing, PRNumber: task.PRNumber, HeadSHA: task.ReviewedSHA,
		BaseSHA: task.ReviewedBaseSHA, BaseBranch: "main",
		Reason:   "托管 GitHub CI 等待中（阶段 reviewing，已等待 1s）",
		Attempts: 1, FirstPendingAt: due.Add(-time.Minute), LastProgressAt: due.Add(-time.Minute),
	}
	parked, err := db.ParkCIWait(context.Background(), task, store.CIWaitReviewing, nil, record, due)
	if err != nil {
		t.Fatalf("park: %v", err)
	}
	return parked
}

func TestDispatchClaimsDueHostedCIWait(t *testing.T) {
	db := dispatchCIFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// One repo, one task claimed and parked by the runner's wait policy.
	task := seedClaimed(t, db, "org/ci-dispatch", 1)
	parkCIWait(t, db, task, time.Now().UTC().Add(-time.Second))

	executed := make(chan store.Task, 1)
	claim := func(_ context.Context, exclude store.ClaimExclusion) (store.Task, bool, error) {
		return db.ClaimExcluding(ctx, 1, []string{"org/ci-dispatch"}, exclude)
	}
	go DispatchOwnedWithClaim(ctx, ctx, db, claim,
		func(_ context.Context, task store.Task) error {
			executed <- task
			return nil
		}, nil, nil, nil)
	select {
	case got := <-executed:
		if got.State != store.Reviewing || got.ResumeState != "" || got.CIWait == nil {
			t.Fatalf("dispatched CI wait task = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the due hosted-CI wait was never dispatched")
	}
}

func TestDispatchKeepsUndueHostedCIWaitParked(t *testing.T) {
	db := dispatchCIFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task := seedClaimed(t, db, "org/ci-undue", 1)
	parkCIWait(t, db, task, time.Now().UTC().Add(time.Hour))

	// A fresh queued task in the same repo must take the released slot.
	seedQueued(t, db, "org/ci-undue", 2)
	executed := make(chan store.Task, 1)
	claim := func(_ context.Context, exclude store.ClaimExclusion) (store.Task, bool, error) {
		return db.ClaimExcluding(ctx, 1, []string{"org/ci-undue"}, exclude)
	}
	go DispatchOwnedWithClaim(ctx, ctx, db, claim,
		func(_ context.Context, task store.Task) error {
			executed <- task
			return nil
		}, nil, nil, nil)
	select {
	case got := <-executed:
		if got.IssueKey != "org/ci-undue#2" {
			t.Fatalf("the undue CI wait blocked ordinary work: %s dispatched", got.IssueKey)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no ordinary work was dispatched beside the undue wait")
	}
}
