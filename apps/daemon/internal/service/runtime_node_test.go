package service

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func newTestRuntime(t *testing.T, cfg config.Config) (*Runtime, *store.Store) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewRuntime(NewRepos(cfg, db)), db
}

func configForTest() config.Config {
	return config.Config{NodeID: "node-test", MaxConcurrentTasks: 3}
}

func TestRuntimeDispatchUsesEffectiveRepoCaps(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const capped, other = "org/capped", "org/other"
	cfg, err := config.Parse([]byte(`{
		"node_id":"node-test","state_dir":"state","max_concurrent_tasks":4,
		"repos":[{"repo":"org/capped","max_active_tasks":1},{"repo":"org/other","enabled":false}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	rt, db := newTestRuntime(t, cfg)
	repos := rt.Repos
	update := func(repo, payload string) {
		t.Helper()
		_, etag, err := repos.Get(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			_, _, err := repos.Update(ctx, tx, repo, etag, []byte(payload))
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	queue := func(repo string, count int) {
		t.Helper()
		now := time.Now()
		if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
			t.Fatal(err)
		}
		tasks := make([]store.Task, 0, count)
		for issue := 1; issue <= count; issue++ {
			tasks = append(tasks, store.Task{Repo: repo, IssueKey: fmt.Sprintf("%s#%d", repo, issue),
				IssueNumber: issue, State: store.Queued, CreatedAt: now})
		}
		if err := db.CommitDiscovery(ctx, repo, now, tasks, nil); err != nil {
			t.Fatal(err)
		}
	}
	update(capped, `{"max_active_tasks":2}`)
	update(other, `{"enabled":true}`)
	queue(capped, 3)

	started := make(chan store.Task, 5)
	finished := make(chan error, 1)
	release := map[string]chan struct{}{
		capped + "#1": make(chan struct{}),
		capped + "#2": make(chan struct{}),
	}
	rt.Discover = func(context.Context, config.Repo) error { return nil }
	rt.Execute = func(ctx context.Context, task store.Task) error {
		started <- task
		select {
		case <-release[task.IssueKey]:
			_, err := db.UpdateTask(ctx, task.ID, store.Running, func(current *store.Task) error {
				current.State = store.Merged
				return nil
			})
			finished <- err
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := rt.Start(ctx)
	defer func() {
		cancel()
		<-done
	}()
	nextStarted := func() store.Task {
		t.Helper()
		select {
		case task := <-started:
			return task
		case <-ctx.Done():
			t.Fatal("timed out waiting for an admitted task")
			return store.Task{}
		}
	}
	finish := func(key string) {
		t.Helper()
		close(release[key])
		select {
		case err := <-finished:
			if err != nil {
				t.Fatalf("finish %s: %v", key, err)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s to finish", key)
		}
	}
	first, second := nextStarted(), nextStarted()
	if first.Repo != capped || second.Repo != capped || first.IssueNumber+second.IssueNumber != 3 {
		t.Fatalf("SQLite's cap of 2 should admit %s #1 and #2, got %s and %s", capped, first.IssueKey, second.IssueKey)
	}

	update(capped, `{"max_active_tasks":1}`)
	repos.PublishFileCaps(map[string]int{other: 1})
	queue(other, 2)
	rt.RequestWake()
	if got := nextStarted().IssueKey; got != other+"#1" {
		t.Fatalf("a free global slot should admit the other repo, got %s", got)
	}
	if active, err := db.ActiveCount(ctx); err != nil || active != 3 {
		t.Fatalf("active slots after shrink = %d (%v), want both existing tasks and one cross-repo claim under global capacity 4", active, err)
	}
	finish(capped + "#1")
	rt.RequestWake()
	select {
	case task := <-started:
		t.Fatalf("unexpected admission while both repos are at cap: %s", task.IssueKey)
	case <-time.After(400 * time.Millisecond): // Allow the scheduler's 250 ms poll as well as its explicit wake.
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	finish(capped + "#2")
	if got := nextStarted().IssueKey; got != capped+"#3" {
		t.Fatalf("admission should resume below the reduced cap, got %s", got)
	}
}

// TestDrainModeResolvesPersistedSettings covers the runner-facing hook.
func TestDrainModeResolvesPersistedSettings(t *testing.T) {
	ctx := t.Context()
	rt, db := newTestRuntime(t, configForTest())

	mode, err := rt.DrainMode(ctx)
	if err != nil || mode != "" {
		t.Fatalf("initial drain mode = %q, err = %v, want empty", mode, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeDrain(store.DrainTask) }); err != nil {
		t.Fatal(err)
	}
	mode, err = rt.DrainMode(ctx)
	if err != nil || mode != store.DrainTask {
		t.Fatalf("drain mode = %q, err = %v, want task", mode, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.ClearNodeDrain() }); err != nil {
		t.Fatal(err)
	}
	if mode, _ = rt.DrainMode(ctx); mode != "" {
		t.Fatalf("drain mode after undrain = %q, want empty", mode)
	}
}

func TestRequestWakeIsBufferedAndNonBlocking(t *testing.T) {
	rt, _ := newTestRuntime(t, configForTest())
	for i := 0; i < 10; i++ {
		rt.RequestWake() // must never block even though the buffer holds one
	}
	select {
	case <-rt.wake:
	default:
		t.Fatal("wake signal missing")
	}
}

// TestActiveRunnersUsesClaimedState verifies the claimed-state leg of the
// max(claimed, live) computation using a real running task fixture.
func TestActiveRunnersUsesClaimedState(t *testing.T) {
	ctx := t.Context()
	rt, db := newTestRuntime(t, configForTest())

	active, err := rt.ActiveRunners(ctx)
	if err != nil || active != 0 {
		t.Fatalf("initial active runners = %d, err = %v, want 0", active, err)
	}

	repo := "org/repo"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Running, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	active, err = rt.ActiveRunners(ctx)
	if err != nil || active != 1 {
		t.Fatalf("active runners with a claimed task = %d, err = %v, want 1", active, err)
	}
}

// TestHeartbeatUsesResolvedSlotSettings verifies the heartbeat reports the
// persisted override and zero effective capacity while draining.
func TestHeartbeatUsesResolvedSlotSettings(t *testing.T) {
	ctx := t.Context()
	rt, db := newTestRuntime(t, configForTest())

	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeCapacity(5) }); err != nil {
		t.Fatal(err)
	}
	if err := rt.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeDrain(store.DrainStage) }); err != nil {
		t.Fatal(err)
	}
	if err := rt.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}

	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var capacities []any
	var drainings []any
	for _, event := range events {
		if event.Type != "node.heartbeat" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(event.Payload, &data); err != nil {
			t.Fatal(err)
		}
		slots, _ := data["slots"].(map[string]any)
		capacities = append(capacities, slots["capacity"])
		drainings = append(drainings, data["draining"])
	}
	if len(capacities) != 2 {
		t.Fatalf("heartbeats recorded = %d, want 2", len(capacities))
	}
	if capacities[0] != float64(5) {
		t.Fatalf("heartbeat capacity with override = %v, want 5", capacities[0])
	}
	if capacities[1] != float64(0) || drainings[1] != true {
		t.Fatalf("heartbeat while draining = capacity %v draining %v, want 0/true", capacities[1], drainings[1])
	}
}

func TestRuntimeClaimHonorsOverlappingRepoCapUpdate(t *testing.T) {
	ctx := t.Context()
	const repoName = "org/capped"
	cfg, err := config.Parse([]byte(`{
		"node_id":"node-test","state_dir":"state","max_concurrent_tasks":4,
		"repos":[{"repo":"org/capped","max_active_tasks":2}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	rt, db := newTestRuntime(t, cfg)
	repos := rt.Repos

	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repoName, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repoName, now, []store.Task{
		{Repo: repoName, IssueKey: repoName + "#1", IssueNumber: 1, State: store.Running, CreatedAt: now},
		{Repo: repoName, IssueKey: repoName + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	initial, etag, err := repos.Get(ctx, repoName)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		type claimResult struct {
			task store.Task
			ok   bool
			err  error
		}
		staged := make(chan struct{})
		release := make(chan struct{})
		committed := make(chan error, 1)
		go func() {
			committed <- db.Change(ctx, func(tx *store.Tx) error {
				if _, _, err := repos.Update(ctx, tx, repoName, etag, []byte(`{"max_active_tasks":1}`)); err != nil {
					return err
				}
				close(staged)
				<-release
				return nil
			})
		}()
		select {
		case <-staged:
		case err := <-committed:
			t.Fatalf("cap update finished without staging: %v", err)
		}
		claimed := make(chan claimResult, 1)
		go func() {
			task, ok, err := rt.claim(ctx, store.ClaimExclusion{})
			claimed <- claimResult{task: task, ok: ok, err: err}
		}()
		// The staged update holds the pool's only SQLite connection.
		synctest.Wait()
		select {
		case result := <-claimed:
			close(release)
			t.Fatalf("claim returned while the cap update transaction was open: %+v", result)
		default:
		}
		close(release)
		if err := <-committed; err != nil {
			t.Fatalf("cap update commit: %v", err)
		}
		result := <-claimed
		if result.err != nil || result.ok {
			t.Fatalf("claim after committed cap-1 update = (%+v, %v, %v), want unclaimed without error", result.task, result.ok, result.err)
		}
		effective, _, err := repos.Get(ctx, repoName)
		if err != nil || effective.MaxActiveTasks != 1 {
			t.Fatalf("effective cap after commit = %d, err = %v; want 1", effective.MaxActiveTasks, err)
		}
		tasks, _, err := db.Tasks(ctx, store.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		states := make(map[string]string, len(tasks))
		for _, task := range tasks {
			states[task.IssueKey] = task.State
		}
		if states[repoName+"#1"] != store.Running || states[repoName+"#2"] != store.Queued {
			t.Fatalf("task states after the claim = %v, want #1 running and #2 queued", states)
		}
	})

	// Replay the old ordering: read cap 2, commit cap 1, then claim using cap 2.
	snapshot := []store.RepoAdmission{{Repo: initial.Repo, MaxActiveTasks: initial.MaxActiveTasks}}
	task, ok, err := db.ClaimReposExcluding(ctx, rt.MaxConcurrentTasks, snapshot, store.ClaimExclusion{})
	if err != nil || !ok || task.IssueKey != repoName+"#2" {
		t.Fatalf("stale cap-2 snapshot claim = (%s, %v, %v), want queued task admitted", task.IssueKey, ok, err)
	}
}
