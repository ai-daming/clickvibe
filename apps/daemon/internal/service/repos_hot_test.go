package service

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// hotTestStartup is the shared startup fixture: one queue-enabled repo with
// protection lists, one plain repo and one disabled repo with a queue.
const hotTestStartup = `{
	"node_id":"test","state_dir":"/tmp/clickvibe","git_merge_queue_max_checks":6,
	"defaults":{"protected_paths":["startup/**"],"protected_branches":["main"],"authorized_responders":["alice"]},
	"repos":[
		{"repo":"acme/queued","protected_paths":["core/**"],
			"git_merge_queue":{"remote":"/git/q.git","check_command":"go test ./...","batch_size":8,"parallel_checks":3}},
		{"repo":"acme/plain"},
		{"repo":"acme/off","enabled":false,"git_merge_queue":{"remote":"/git/off.git","check_command":"off-check","batch_size":2,"parallel_checks":1}}
	]}`

func newHotRepos(t *testing.T, startup string) (Repos, *store.Store) {
	t.Helper()
	cfg, err := config.Parse([]byte(startup))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewRepos(cfg, db), db
}

func writeReloadFile(t *testing.T, document string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "daemon.json")
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// applyHot parses document against the repos' current baseline and applies
// it, standing in for the daemon's reload path.
func applyHot(t *testing.T, repos Repos, document string) error {
	t.Helper()
	settings, err := config.ReloadSnapshot(writeReloadFile(t, document), repos.Baseline())
	if err != nil {
		t.Fatalf("ReloadSnapshot: %v", err)
	}
	return repos.ApplyHotSettings(context.Background(), settings)
}

// TestApplyHotSettingsPublishesAndKeepsPriorOnFailure covers the snapshot
// publication path, the repeated-reload list recompute (a member deleted
// from the file drops its stale rule), queue preservation across the chain,
// and the storage rollback: a failed persistence keeps the prior full
// in-memory effective configuration.
func TestApplyHotSettingsPublishesAndKeepsPriorOnFailure(t *testing.T) {
	ctx := t.Context()
	repos, db := newHotRepos(t, hotTestStartup)

	if err := applyHot(t, repos, `{"max_concurrent_tasks":5,"git_merge_queue_max_checks":9,
		"defaults":{"protected_paths":["one/**"],"authorized_responders":["bob"]},
		"repos":[{"repo":"acme/queued","git_merge_queue":{"check_command":"make check"}}]}`); err != nil {
		t.Fatal(err)
	}
	maxChecks, queue := repos.MergeQueueSettings("ACME/Queued")
	if maxChecks != 9 || queue == nil || queue.Remote != "/git/q.git" ||
		queue.CheckCommand != "make check" || queue.BatchSize != config.DefaultGitMergeQueueBatch ||
		queue.ParallelChecks != config.DefaultGitMergeQueueParallelChecks {
		t.Fatalf("first reload queue settings = %d, %+v", maxChecks, queue)
	}
	repo, err := repos.Resolve(ctx, "acme/queued")
	if err != nil || !slices.Equal(repo.ProtectedPaths, []string{"one/**"}) ||
		!slices.Equal(repo.AuthorizedResponders, []string{"bob"}) || repo.MaxActiveTasks != 0 {
		t.Fatalf("first reload effective repo = %+v, %v", repo, err)
	}
	if settings, err := db.NodeSettings(ctx, 1); err != nil || settings.Capacity != 5 {
		t.Fatalf("persisted capacity = %+v, %v, want 5", settings, err)
	}

	// The second reload omits the node budget: it resets to the shared
	// startup default instead of keeping the custom 9, while the queue keeps
	// its live tuning, remote and enablement.
	if err := applyHot(t, repos, `{"max_concurrent_tasks":5,
		"repos":[{"repo":"acme/queued","max_active_tasks":4}]}`); err != nil {
		t.Fatal(err)
	}
	repo, err = repos.Resolve(ctx, "acme/queued")
	if err != nil || repo.ProtectedPaths != nil || repo.ProtectedBranches != nil ||
		repo.AuthorizedResponders == nil || len(repo.AuthorizedResponders) != 0 || repo.MaxActiveTasks != 4 {
		t.Fatalf("second reload kept stale lists: %+v, %v", repo, err)
	}
	maxChecks, queue = repos.MergeQueueSettings("acme/queued")
	if maxChecks != config.DefaultGitMergeQueueMaxChecks || queue == nil || queue.CheckCommand != "make check" || queue.BatchSize != 4 {
		t.Fatalf("second reload queue settings = %d, %+v", maxChecks, queue)
	}

	// A persistence failure publishes nothing: the prior full effective
	// configuration, including queue settings and protection lists, survives.
	prior := repos.Baseline()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := applyHot(t, repos, `{"max_concurrent_tasks":3,
		"repos":[{"repo":"acme/queued","protected_paths":["rolled/**"],"max_active_tasks":7}]}`); err == nil {
		t.Fatal("apply against a closed store must fail")
	}
	after := repos.Baseline()
	if len(after.Repos) != len(prior.Repos) || after.MaxConcurrentTasks != 5 || after.GitMergeQueueMaxChecks != config.DefaultGitMergeQueueMaxChecks {
		t.Fatalf("failed apply changed the baseline envelope: %+v", after)
	}
	rolled, ok := after.FindRepo("acme/queued")
	if !ok || rolled.MaxActiveTasks != 4 || rolled.ProtectedPaths != nil ||
		!slices.Equal(rolled.AuthorizedResponders, []string{}) {
		t.Fatalf("failed apply changed repo state: %+v", rolled)
	}
	maxChecks, queue = repos.MergeQueueSettings("acme/queued")
	if maxChecks != config.DefaultGitMergeQueueMaxChecks || queue == nil || queue.CheckCommand != "make check" {
		t.Fatalf("failed apply changed queue settings: %d, %+v", maxChecks, queue)
	}
}

// TestMergeQueueSettingsReadsImmutableBaseline verifies the no-DB read path,
// the private queue copy and the nil result for unmanaged or queue-less
// repos, before and after a snapshot publication.
func TestMergeQueueSettingsReadsImmutableBaseline(t *testing.T) {
	cfg, err := config.Parse([]byte(hotTestStartup))
	if err != nil {
		t.Fatal(err)
	}
	repos := Repos{Config: cfg} // No store, no reload state: reads stay file-only.
	maxChecks, queue := repos.MergeQueueSettings("acme/queued")
	if maxChecks != 6 || queue == nil ||
		queue.BatchSize != 8 || queue.ParallelChecks != 3 || queue.CheckCommand != "go test ./..." {
		t.Fatalf("static queue settings = %d, %+v", maxChecks, queue)
	}
	_, queue = repos.MergeQueueSettings(" ACME/QUEUED ")
	if queue == nil {
		t.Fatal("canonical lookup failed")
	}
	queue.CheckCommand = "mutated"
	if again := cfg.Repos[0].GitMergeQueue; again.CheckCommand != "go test ./..." {
		t.Fatalf("returned queue aliases the baseline: %+v", again)
	}
	if _, queue := repos.MergeQueueSettings("acme/plain"); queue != nil {
		t.Fatalf("queue-less repo = %+v, want nil", queue)
	}
	if _, queue := repos.MergeQueueSettings("acme/stranger"); queue != nil {
		t.Fatalf("unknown repo = %+v, want nil", queue)
	}

	// After a snapshot publication the same read reports the new tuning.
	repos2, _ := newHotRepos(t, hotTestStartup)
	if err := applyHot(t, repos2, `{"max_concurrent_tasks":4,"git_merge_queue_max_checks":2,
		"repos":[{"repo":"acme/queued","git_merge_queue":{"check_command":"make check","batch_size":12,"parallel_checks":5}}]}`); err != nil {
		t.Fatal(err)
	}
	if maxChecks, queue := repos2.MergeQueueSettings("acme/queued"); maxChecks != 2 || queue == nil ||
		queue.CheckCommand != "make check" || queue.BatchSize != 12 || queue.ParallelChecks != 5 {
		t.Fatalf("published queue settings = %d, %+v", maxChecks, queue)
	}
	if _, queue := repos2.MergeQueueSettings("acme/off"); queue == nil || queue.CheckCommand != "off-check" {
		t.Fatalf("disabled repo queue = %+v, want pinned live tuning", queue)
	}
}

// TestPublishFileCapsPreservesHotSnapshotFields verifies a later caps-only
// publication builds on the current baseline instead of rolling the snapshot
// back, keeping the refresh-order contract.
func TestPublishFileCapsPreservesHotSnapshotFields(t *testing.T) {
	repos, _ := newHotRepos(t, hotTestStartup)
	if err := applyHot(t, repos, `{"max_concurrent_tasks":4,"git_merge_queue_max_checks":9,
		"defaults":{"protected_paths":["one/**"]},
		"repos":[{"repo":"acme/queued","git_merge_queue":{"check_command":"make check"}}]}`); err != nil {
		t.Fatal(err)
	}
	repos.PublishFileCaps(map[string]int{"acme/queued": 3})
	cfg := repos.Baseline()
	queued, ok := cfg.FindRepo("acme/queued")
	if !ok || queued.MaxActiveTasks != 3 || !slices.Equal(queued.ProtectedPaths, []string{"one/**"}) {
		t.Fatalf("caps publication lost snapshot fields: %+v", queued)
	}
	if maxChecks, queue := repos.MergeQueueSettings("acme/queued"); maxChecks != 9 || queue == nil || queue.CheckCommand != "make check" {
		t.Fatalf("caps publication rolled hot fields back: %d, %+v", maxChecks, queue)
	}
	plain, ok := cfg.FindRepo("acme/plain")
	if !ok || plain.MaxActiveTasks != 0 {
		t.Fatalf("caps replacement semantics changed: %+v", plain)
	}
}

// TestLockHotSettingsSerializesApply verifies the hot read guard: a held
// guard blocks the write path, single baseline reads stay available, and the
// scheduler's claim mutex proceeds without the guard.
func TestLockHotSettingsSerializesApply(t *testing.T) {
	ctx := t.Context()
	repos, _ := newHotRepos(t, hotTestStartup)

	unlock := repos.LockHotSettings()
	applied := make(chan error, 1)
	go func() {
		settings, err := config.ReloadSnapshot(writeReloadFile(t, `{"max_concurrent_tasks":4}`), repos.Baseline())
		if err != nil {
			applied <- err
			return
		}
		applied <- repos.ApplyHotSettings(ctx, settings)
	}()
	select {
	case err := <-applied:
		t.Fatalf("apply ran while the hot guard was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	// Lock-free reads stay available while the guard is held.
	if maxChecks, queue := repos.MergeQueueSettings("acme/queued"); maxChecks != 6 || queue == nil {
		t.Fatalf("guarded read = %d, %+v", maxChecks, queue)
	}
	unlock()
	select {
	case err := <-applied:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("apply did not run after the guard was released")
	}

	// The scheduler claim mutex is independent of the hot read guard: a
	// claim proceeds while a consumer holds LockHotSettings.
	rt := NewRuntime(repos)
	unlock = repos.LockHotSettings()
	claimed := make(chan error, 1)
	go func() {
		_, _, err := rt.claim(ctx, store.ClaimExclusion{})
		claimed <- err
	}()
	select {
	case err := <-claimed:
		if err != nil {
			t.Fatalf("claim under a held hot read guard: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("claim serialized behind the hot read guard")
	}
	unlock()

	// An active apply excludes guarded consumers and claims until published.
	reload := repos.reload
	reload.hotMu.Lock()
	reload.admissionMu.Lock()
	blocked := make(chan struct{})
	go func() {
		consumer := repos.LockHotSettings()
		consumer()
		close(blocked)
	}()
	select {
	case <-blocked:
		t.Fatal("consumer read guard acquired during a write")
	case <-time.After(100 * time.Millisecond):
	}
	reload.admissionMu.Unlock()
	reload.hotMu.Unlock()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not proceed after the write released")
	}
}

// TestLockHotSettingsStaticReposIsNoOp verifies literal Repos keep working.
func TestLockHotSettingsStaticReposIsNoOp(t *testing.T) {
	cfg, err := config.Parse([]byte(hotTestStartup))
	if err != nil {
		t.Fatal(err)
	}
	repos := Repos{Config: cfg}
	unlock := repos.LockHotSettings()
	if unlock == nil {
		t.Fatal("static repos must return a non-nil unlock")
	}
	unlock()
	if err := repos.ApplyHotSettings(t.Context(), config.HotSettings{}); err == nil ||
		err.Error() != "hot settings require Repos created by NewRepos" {
		t.Fatalf("static repos apply = %v", err)
	}
}

// TestSnapshotPublishPreservesSavedRepoOverrides verifies saved API override
// rows keep winning over the file baseline after a snapshot publication, and
// the file-backed lists flow through to the effective read.
func TestSnapshotPublishPreservesSavedRepoOverrides(t *testing.T) {
	ctx := t.Context()
	repos, db := newHotRepos(t, hotTestStartup)
	_, tag, err := repos.Get(ctx, "acme/queued")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, _, err := repos.Update(ctx, tx, "acme/queued", tag, []byte(`{"required_label":"ship","max_active_tasks":2}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := applyHot(t, repos, `{"max_concurrent_tasks":4,"git_merge_queue_max_checks":9,
		"defaults":{"protected_paths":["fresh/**"]},
		"repos":[{"repo":"acme/queued","max_active_tasks":7,"git_merge_queue":{"check_command":"make check"}}]}`); err != nil {
		t.Fatal(err)
	}
	repo, _, err := repos.Get(ctx, "acme/queued")
	if err != nil || repo.MaxActiveTasks != 2 || repo.RequiredLabel != "ship" {
		t.Fatalf("saved override lost after publication: %+v, %v", repo, err)
	}
	// The current file recomputes the file-backed lists: members the startup
	// config set but the reload file omits drop to the empty default, while
	// members the file sets flow through the saved override read.
	if !slices.Equal(repo.ProtectedPaths, []string{"fresh/**"}) {
		t.Fatalf("file-backed lists did not flow through overrides: %#v", repo.ProtectedPaths)
	}
}
