package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// expectCleanNotice receives the next cleanup notice and requires it to name
// the wanted detail on a single bounded line.
func expectCleanNotice(t *testing.T, logs <-chan string, want string) {
	t.Helper()
	select {
	case msg := <-logs:
		if !strings.HasPrefix(msg, cleanNoticePrefix) || !strings.Contains(msg, want) ||
			strings.ContainsAny(msg, "\r\n") || len(msg) > 600 {
			t.Fatalf("cleanup notice %q misses %q or is unbounded", msg, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no cleanup notice containing %q", want)
	}
}

// assertCleanQuiet proves no cleanup notice was reported since the last check.
func assertCleanQuiet(t *testing.T, logs <-chan string) {
	t.Helper()
	select {
	case msg := <-logs:
		t.Fatalf("unexpected cleanup notice: %q", msg)
	default:
	}
}

// TestCleanFailureReportRemembersRecovery drives the reporting rule directly:
// an unchanged failure is reported once, a changed failure is reported, the
// recovery notice is reported once, and recovery clears the memory so the
// same failure is reported again. Shutdown reports nothing.
func TestCleanFailureReportRemembersRecovery(t *testing.T) {
	var logged []string
	m := Maintenance{logFailure: func(msg string) { logged = append(logged, msg) }}
	var state cleanFailureState
	denied := errors.New("fixture/one#1: runner: remove managed agent temp: permission denied")
	missing := errors.New("fixture/one#1: runner: resolve agent state directory: no such file or directory")

	m.reportCleanFailure(context.Background(), &state, denied)
	m.reportCleanFailure(context.Background(), &state, denied)
	m.reportCleanFailure(context.Background(), &state, missing)
	m.reportCleanFailure(context.Background(), &state, missing)
	m.reportCleanFailure(context.Background(), &state, nil)
	m.reportCleanFailure(context.Background(), &state, nil)
	m.reportCleanFailure(context.Background(), &state, denied)
	// Two tasks failing in one tick arrive joined with a line break: the
	// notice stays one line and names both.
	joined := errors.New("fixture/one#1: runner: remove managed agent temp: permission denied\n" +
		"fixture/one#2: runner: remove managed agent temp: permission denied")
	m.reportCleanFailure(context.Background(), &state, joined)
	m.reportCleanFailure(context.Background(), &state, joined)
	done, cancel := context.WithCancel(context.Background())
	cancel()
	m.reportCleanFailure(done, &state, denied)

	want := []string{
		cleanNoticePrefix + denied.Error(),
		cleanNoticePrefix + missing.Error(),
		cleanNoticePrefix + "recovered",
		cleanNoticePrefix + denied.Error(),
		cleanNoticePrefix + "fixture/one#1: runner: remove managed agent temp: permission denied; " +
			"fixture/one#2: runner: remove managed agent temp: permission denied",
	}
	if len(logged) != len(want) {
		t.Fatalf("cleanup notices %q, want %q", logged, want)
	}
	for i, message := range want {
		if logged[i] != message {
			t.Fatalf("cleanup notice %d %q, want %q", i, logged[i], message)
		}
	}
}

// TestMaintenanceRunReportsCleanFailuresOnce drives the real maintenance loop
// tick by tick: a terminal cleanup failure is reported when it first appears,
// stays quiet while it repeats unchanged, is reported again when its text
// changes, and a recovery is reported exactly once.
func TestMaintenanceRunReportsCleanFailuresOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	const repo = "fixture/loop"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	task, claimed, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !claimed {
		t.Fatalf("claim: %v %t", err, claimed)
	}
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.State = store.NeedsInput
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateTask(ctx, task.ID, store.NeedsInput, func(task *store.Task) error {
		task.State = store.Cancelled
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(root, "state")
	workRoot := filepath.Join(root, "work")
	logRoot := filepath.Join(root, "logs")
	arrivals, gate := make(chan struct{}), make(chan struct{})
	logs := make(chan string, 16)
	m := Maintenance{
		Repos:     Repos{Config: config.Config{LogRoot: logRoot}, Store: db},
		Worktrees: &runner.Worktrees{StateDir: stateDir, Root: workRoot},
		// Every tick stops at the gate before its cleanup runs. The test
		// changes the filesystem, and reads what a tick reported, only while
		// the next tick is parked there: the tick before it has then
		// finished, and no cleanup observes a half-changed state directory.
		RefreshSlots: func(ctx context.Context) {
			select {
			case arrivals <- struct{}{}:
			case <-ctx.Done():
			}
			select {
			case <-gate:
			case <-ctx.Done():
			}
		},
		logFailure: func(msg string) { logs <- msg },
		tickEvery:  time.Millisecond,
	}
	loopDone := make(chan struct{})
	go func() { m.Run(ctx); close(loopDone) }()
	// park waits until the next tick reaches the gate. The tick before it has
	// then finished its cleanup and its reporting.
	park := func() {
		t.Helper()
		select {
		case <-arrivals:
		case <-time.After(10 * time.Second):
			t.Fatal("maintenance loop stopped ticking")
		}
	}
	// resume releases the parked tick.
	resume := func() {
		t.Helper()
		select {
		case gate <- struct{}{}:
		case <-time.After(10 * time.Second):
			t.Fatal("maintenance loop did not wait at the gate")
		}
	}

	// Tick 1: the missing state directory fails cleanup for the first time.
	park()
	resume()
	expectCleanNotice(t, logs, repo+"#1: runner: resolve agent state directory")
	// Ticks 2 and 3: the unchanged failure is not reported again. Each quiet
	// check is made while the next tick is parked, so the tick before it has
	// finished reporting.
	park()
	assertCleanQuiet(t, logs)
	resume()
	park()
	assertCleanQuiet(t, logs)
	resume()
	// Tick 4: a file where the state directory belongs changes the failure.
	// It is written while tick 4 is parked.
	park()
	assertCleanQuiet(t, logs)
	if err := os.WriteFile(stateDir, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	resume()
	expectCleanNotice(t, logs, "runner: open agent state directory")
	// Tick 5: a real state directory lets the task clean up; one recovery.
	// It replaces the file while tick 5 is parked, so no cleanup runs between
	// the removal and the rename.
	park()
	assertCleanQuiet(t, logs)
	replacement := filepath.Join(root, "replacement-state")
	if err := os.Mkdir(replacement, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, stateDir); err != nil {
		t.Fatal(err)
	}
	resume()
	expectCleanNotice(t, logs, cleanNoticePrefix+"recovered")
	// Tick 6: the recovery is reported once, then the loop stays quiet.
	park()
	assertCleanQuiet(t, logs)
	resume()

	cancel()
	select {
	case <-loopDone:
	case <-time.After(10 * time.Second):
		t.Fatal("maintenance loop did not stop")
	}
	assertCleanQuiet(t, logs)
}
