package service

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// runtimeStartup is the minimal startup configuration for the runtime wiring
// tests: one managed repo the scheduler and the notice loop can serve.
const runtimeStartup = `{"node_id":"test","state_dir":"/tmp/clickvibe","repos":[{"repo":"acme/one"}]}`

func newRuntimeFixture(t *testing.T) (config.Config, string, *store.Store, *Runtime) {
	t.Helper()
	cfg, err := config.Parse([]byte(runtimeStartup))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "runtime.sqlite")
	db, err := store.Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repos := NewRepos(cfg, db)
	rt := NewRuntime(repos)
	rt.Interval = time.Hour // the observe loop's own ticker never fires in tests
	rt.noticeHorizon = 30 * time.Millisecond
	rt.Discover = func(context.Context, config.Repo) error { return nil }
	return cfg, path, db, rt
}

// parkExternalWaitFixture queues one task through discovery and parks it on
// an external failure whose first failure instant lies in the past, so a
// short notice horizon makes it due immediately.
func parkExternalWaitFixture(t *testing.T, db *store.Store, class, causeKey, reason string, failedAt time.Time) store.Task {
	t.Helper()
	ctx := t.Context()
	const repo = "acme/one"
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{
		Repo: repo, IssueKey: repo + "#9", IssueNumber: 9, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	queued, _, err := db.Tasks(ctx, store.Filter{Repo: repo, State: store.Queued})
	if err != nil || len(queued) != 1 {
		t.Fatalf("queued fixture task: %v (%d)", err, len(queued))
	}
	// A park interrupts an active attempt: claim the fresh task first.
	claimed, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok {
		t.Fatalf("claim fixture task: %t %v", ok, err)
	}
	parked, err := db.ParkExternalWait(ctx, claimed, store.ExternalWaitPark{
		Class: class, CauseKey: causeKey, Reason: reason,
		FailedAt: failedAt, NextAttempt: now.Add(time.Hour),
		ResumePhase: store.Running, ResumeAction: "resume",
	})
	if err != nil {
		t.Fatalf("park external wait: %v", err)
	}
	return parked
}

func waitNoticeEvents(t *testing.T, db *store.Store) []store.Event {
	t.Helper()
	events, _, _, err := db.Events(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var noticed []store.Event
	for _, event := range events {
		if event.Type == store.EventWaitNotice {
			noticed = append(noticed, event)
		}
	}
	return noticed
}

// TestRuntimeWaitNoticesFireOncePerEpisode pins the runtime's notice trigger:
// one informational notice per wait episode once its horizon accumulated,
// never a second one while the wait continues — across repeated triggers and
// across a restart that reopens the same database.
func TestRuntimeWaitNoticesFireOncePerEpisode(t *testing.T) {
	cfg, path, db, rt := newRuntimeFixture(t)
	parkExternalWaitFixture(t, db, store.WaitClassWaitable, "waitable",
		"fetch: connection timed out", time.Now().UTC().Add(-2*time.Hour))

	rt.waitNotices(t.Context())
	noticed := waitNoticeEvents(t, db)
	if len(noticed) != 1 {
		t.Fatalf("first trigger produced %d notices, want one", len(noticed))
	}
	var payload struct {
		TaskID   string `json:"task_id"`
		Phase    string `json:"phase"`
		Reason   string `json:"reason"`
		Attempts int    `json:"attempts"`
	}
	if err := json.Unmarshal(noticed[0].Payload, &payload); err != nil {
		t.Fatalf("notice payload: %v", err)
	}
	if payload.Phase != store.Running || payload.Reason != "fetch: connection timed out" || payload.Attempts != 1 {
		t.Fatalf("notice payload = %+v", payload)
	}

	// The wait continues (no admission): repeating the trigger is silent.
	rt.waitNotices(t.Context())
	rt.waitNotices(t.Context())
	if got := waitNoticeEvents(t, db); len(got) != 1 {
		t.Fatalf("repeated triggers produced %d notices, want one", len(got))
	}

	// A restart reads the same persisted stamp: reopening the database and
	// triggering again never repeats the notice.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restarted := NewRuntime(NewRepos(cfg, reopened))
	restarted.noticeHorizon = 30 * time.Millisecond
	restarted.waitNotices(t.Context())
	if got := waitNoticeEvents(t, reopened); len(got) != 1 {
		t.Fatalf("restart repeated the notice: %d notices after reopen", len(got))
	}
}

// TestRuntimeObserveTriggersNoticesWhileDraining pins the wiring point and
// its independence: the observe loop triggers the notice with the node fully
// draining, a state in which admission hands out nothing — the parked wait is
// still noticed, exactly once.
func TestRuntimeObserveTriggersNoticesWhileDraining(t *testing.T) {
	_, _, db, rt := newRuntimeFixture(t)
	parkExternalWaitFixture(t, db, store.WaitClassNeedsHuman, "credential",
		"remote: HTTP 401: authentication required", time.Now().UTC().Add(-2*time.Hour))

	// Drain the node completely: admission stops handing out work.
	if err := db.Change(t.Context(), func(tx *store.Tx) error { return tx.SetNodeDrain("stage") }); err != nil {
		t.Fatal(err)
	}
	settings, err := db.NodeOverride(t.Context())
	if err != nil || !settings.Draining {
		t.Fatalf("drain fixture: %+v %v", settings, err)
	}

	rt.Interval = 5 * time.Millisecond
	observeCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.observe(observeCtx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for len(waitNoticeEvents(t, db)) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := waitNoticeEvents(t, db); len(got) != 1 {
		t.Fatalf("observe produced %d notices while draining, want exactly one", len(got))
	}
}

// TestRuntimeExternalBackoffFollowsHotBaseline pins the schedule accessor the
// scheduler parking and the runner parks resolve through: the committed hot
// baseline, so a reload moves the schedule for both gates alike.
func TestRuntimeExternalBackoffFollowsHotBaseline(t *testing.T) {
	_, _, _, rt := newRuntimeFixture(t)
	if got := rt.ExternalBackoff(1); got != time.Minute {
		t.Fatalf("default first interval = %s, want 1m", got)
	}
	if got := rt.ExternalBackoff(9); got != 30*time.Minute {
		t.Fatalf("default capped interval = %s, want the 30m cap", got)
	}
	if err := applyHot(t, rt.Repos, `{"external_retry_backoff":["7m","11m"]}`); err != nil {
		t.Fatal(err)
	}
	if got := rt.ExternalBackoff(1); got != 7*time.Minute {
		t.Fatalf("reloaded first interval = %s, want 7m", got)
	}
	if got := rt.ExternalBackoff(2); got != 11*time.Minute {
		t.Fatalf("reloaded second interval = %s, want 11m", got)
	}
	if got := rt.ExternalBackoff(5); got != 11*time.Minute {
		t.Fatalf("reloaded capped interval = %s, want the 11m cap", got)
	}
}
