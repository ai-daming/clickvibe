package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// logsControl serves the current Worker status for the logs handler without a
// live controller.
type logsControl struct {
	workerControl
	status runner.WorkerStatus
}

func (c logsControl) Status(context.Context, string) (runner.WorkerStatus, error) {
	return c.status, nil
}

// newLogsFixture builds one task with two worker actors and a real log root.
func newLogsFixture(t *testing.T) (*Manager, *store.Store, store.Task, string) {
	t.Helper()
	manager := newTestManager(t, "")
	ctx := t.Context()
	db := manager.opts.Store
	root := manager.opts.LogRoot
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "org/repo", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "org/repo", now, []store.Task{
		{IssueKey: "org/repo#1", Repo: "org/repo", IssueNumber: 1, State: store.Running, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks = %+v, err = %v", tasks, err)
	}
	return manager, db, tasks[0], root
}

// startFixtureTurn records one managed run with real log files, exactly like
// the controller's begin/finish path, and appends the given NDJSON records.
func startFixtureTurn(t *testing.T, db *store.Store, root string, task store.Task, actor store.Actor, records ...string) store.ActorTurn {
	t.Helper()
	ctx := t.Context()
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.StartActorTurn(&turn, func(prepared *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(root, task, actor, prepared, "assignment")
			if err != nil {
				return err
			}
			return log.Close()
		})
	}); err != nil {
		t.Fatal(err)
	}
	turns, err := db.ActorTurns(ctx, task.ID, actor.ID)
	if err != nil {
		t.Fatal(err)
	}
	persisted := turns[len(turns)-1]
	if len(records) > 0 {
		appendFixtureRecords(t, persisted.LogPath, records...)
	}
	persisted.Status = store.TurnDone
	persisted.Summary = "fixture turn finished"
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.FinishActorTurn(&persisted, actor)
	}); err != nil {
		t.Fatal(err)
	}
	return persisted
}

func appendFixtureRecords(t *testing.T, path string, records ...string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, record := range records {
		if _, err := file.WriteString(record + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func fixtureWorker(t *testing.T, task store.Task, id string) store.Actor {
	return store.Actor{ID: id, TaskID: task.ID, Role: "worker", Label: "logs", Backend: "pi",
		WorktreePath: filepath.Join(t.TempDir(), id), State: store.ActorIdle}
}

// TestWorkerLogsReadsExactRunAfterNewerRunsAndClose pins the issue #425 stable
// read: --run-id (Request.TurnID) selects one exact managed run for both the
// bounded summary and raw offsets, after the worker closed and after newer
// runs finished, while the no-flag behavior keeps reading the newest run.
func TestWorkerLogsReadsExactRunAfterNewerRunsAndClose(t *testing.T) {
	manager, db, task, root := newLogsFixture(t)
	ctx := t.Context()
	worker := fixtureWorker(t, task, "w-logs")
	peer := fixtureWorker(t, task, "w-peer")
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		return tx.CreateActor(&peer)
	}); err != nil {
		t.Fatal(err)
	}
	first := startFixtureTurn(t, db, root, task, worker, `{"type":"stderr","detail":"first run evidence"}`)
	second := startFixtureTurn(t, db, root, task, worker, `{"type":"stderr","detail":"newer run evidence"}`)
	if first.ID <= 0 || second.ID <= first.ID {
		t.Fatalf("fixture run ids are not ordered: %d then %d", first.ID, second.ID)
	}

	t.Run("no flag keeps the newest run", func(t *testing.T) {
		resp, err := manager.logs(ctx, task.ID, logsControl{status: runner.WorkerStatus{WorkerID: worker.ID, TurnID: second.ID}},
			Request{Op: "logs", WorkerID: worker.ID, Tail: defaultTail})
		if err != nil {
			t.Fatal(err)
		}
		if !containsAll(resp.Logs, "newer run evidence") || containsAll(resp.Logs, "first run evidence") {
			t.Fatalf("default read left the newest run: %+v", resp.Logs)
		}
	})

	t.Run("exact run after newer runs", func(t *testing.T) {
		resp, err := manager.logs(ctx, task.ID, logsControl{status: runner.WorkerStatus{WorkerID: worker.ID, TurnID: second.ID}},
			Request{Op: "logs", WorkerID: worker.ID, TurnID: first.ID, Tail: defaultTail})
		if err != nil {
			t.Fatal(err)
		}
		if !containsAll(resp.Logs, "first run evidence") || containsAll(resp.Logs, "newer run evidence") {
			t.Fatalf("exact read left the requested run: %+v", resp.Logs)
		}
	})

	t.Run("exact run after close and raw offsets", func(t *testing.T) {
		closed := runner.WorkerStatus{WorkerID: worker.ID, State: store.ActorClosed}
		resp, err := manager.logs(ctx, task.ID, logsControl{status: closed},
			Request{Op: "logs", WorkerID: worker.ID, TurnID: first.ID, Raw: true, Offset: 0})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(resp.RawLog, `"first run evidence"`) || resp.LogNotice != "" {
			t.Fatalf("raw exact read = %q (%q)", resp.RawLog, resp.LogNotice)
		}
		resp, err = manager.logs(ctx, task.ID, logsControl{status: closed},
			Request{Op: "logs", WorkerID: worker.ID, TurnID: first.ID, Raw: true, Offset: 16})
		if err != nil || !strings.HasPrefix(resp.RawLog, `,"detail":"first run evidence"}`) {
			t.Fatalf("raw offset read = %q (%v)", resp.RawLog, err)
		}
	})

	t.Run("unauthorized and unknown runs fail bounded", func(t *testing.T) {
		resp, err := manager.logs(ctx, task.ID, logsControl{status: runner.WorkerStatus{WorkerID: "w-peer"}},
			Request{Op: "logs", WorkerID: "w-peer", TurnID: first.ID, Tail: defaultTail})
		if err == nil {
			t.Fatalf("foreign run was readable: %+v", resp)
		}
		assertLogReadFailure(t, err, "worker w-peer run "+strconv.FormatInt(first.ID, 10), "run belongs to worker w-logs")
		resp, err = manager.logs(ctx, task.ID, logsControl{status: runner.WorkerStatus{WorkerID: worker.ID}},
			Request{Op: "logs", WorkerID: worker.ID, TurnID: 424242, Tail: defaultTail})
		if err == nil {
			t.Fatalf("unknown run was readable: %+v", resp)
		}
		assertLogReadFailure(t, err, "worker "+worker.ID+" run 424242", "run is not part of this task")
	})

	t.Run("missing log file reports phase and recovery", func(t *testing.T) {
		if err := os.Remove(first.LogPath); err != nil {
			t.Fatal(err)
		}
		resp, err := manager.logs(ctx, task.ID, logsControl{status: runner.WorkerStatus{WorkerID: worker.ID}},
			Request{Op: "logs", WorkerID: worker.ID, TurnID: first.ID, Tail: defaultTail})
		if err == nil {
			t.Fatalf("missing log was readable: %+v", resp)
		}
		assertLogReadFailure(t, err, "worker "+worker.ID+" run "+strconv.FormatInt(first.ID, 10),
			"no managed log file exists for this run", "Recovery: continue with")
	})
}

// TestWorkerLogReadDiagnosticStaysBoundedAndRedacted pins the diagnostic
// contract for every failed log read: one bounded, secret-redacted line with
// the phase, the exact run reference, the concrete cause and usable recovery.
func TestWorkerLogReadDiagnosticStaysBoundedAndRedacted(t *testing.T) {
	const token = "opaque-fixture-context-token"
	cause := errors.New("read failed\nBearer " + token + "\n" + strings.Repeat("x", 2000))
	err := logReadDiagnostic("w-logs", 7, cause, "retry the bounded read once, or continue without this log evidence")
	message := err.Error()
	if strings.Contains(message, token) {
		t.Fatalf("diagnostic leaked the bearer token: %q", message)
	}
	if strings.ContainsAny(message, "\n\r") || !utf8.ValidString(message) {
		t.Fatalf("diagnostic is not one valid line: %q", message)
	}
	// 240-rune cause bound plus the fixed phase, reference and recovery text.
	if runes := len([]rune(message)); runes > 400 {
		t.Fatalf("diagnostic exceeded the bound with %d runes", runes)
	}
	for _, want := range []string{
		"Worker log read failed (worker w-logs run 7)",
		"Bearer [REDACTED]",
		"Recovery: retry the bounded read once, or continue without this log evidence",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("diagnostic lost %q: %q", want, message)
		}
	}
}

// assertLogReadFailure checks one failed logs request against the phase,
// reference, cause and recovery contract.
func assertLogReadFailure(t *testing.T, err error, reference string, wants ...string) {
	t.Helper()
	message := err.Error()
	if !strings.Contains(message, "Worker log read failed") || !strings.Contains(message, reference) {
		t.Fatalf("diagnostic lost the phase or reference %q: %q", reference, message)
	}
	if strings.ContainsAny(message, "\n\r") || len([]rune(message)) > 400 {
		t.Fatalf("diagnostic is not bounded to one line: %q", message)
	}
	for _, want := range wants {
		if !strings.Contains(message, want) {
			t.Fatalf("diagnostic lost %q: %q", want, message)
		}
	}
}

func containsAll(lines []string, wants ...string) bool {
	joined := strings.Join(lines, "\n")
	for _, want := range wants {
		if !strings.Contains(joined, want) {
			return false
		}
	}
	return true
}
