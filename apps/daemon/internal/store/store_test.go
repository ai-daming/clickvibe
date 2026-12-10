package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func openTestStore(t *testing.T, retention int) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "daemon.sqlite"), retention)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func seedTasks(t *testing.T, db *Store, repo, firstState string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	tasks := []Task{
		{IssueKey: repo + "#2", Repo: repo, Title: "newer", IssueNumber: 2, State: Queued, CreatedAt: now.Add(time.Second)},
		{IssueKey: repo + "#1", Repo: repo, Title: "older", IssueNumber: 1, State: firstState, CreatedAt: now},
	}
	if err := db.CommitDiscovery(ctx, repo, now.Add(time.Second), tasks, nil); err != nil {
		t.Fatal(err)
	}
}

func TestChangeCanceledAfterSQLRollback(t *testing.T) {
	for _, stage := range []string{"query", "commit"} {
		t.Run(stage, func(t *testing.T) {
			db := openTestStore(t, 25)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			watch, unsubscribe := db.WatchTask("test-task")
			defer unsubscribe()

			err := db.Change(ctx, func(tx *Tx) error {
				if _, err := tx.Exec("CREATE TABLE rollback_test (id INTEGER)"); err != nil {
					t.Fatal(err)
				}
				tx.signalTask("test-task")
				cancel(errors.New("hot detach"))

				// The pool has one connection. Its release proves that
				// database/sql finished the automatic rollback.
				readCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
				defer stop()
				var tables int
				if err := db.db.QueryRowContext(readCtx, "SELECT count(*) FROM sqlite_schema WHERE name = 'rollback_test'").Scan(&tables); err != nil {
					t.Fatal(err)
				}
				if tables != 0 {
					t.Fatal("canceled transaction persisted its table")
				}
				if stage == "query" {
					// A live query context lets database/sql reach its
					// transaction state check after the rollback.
					var value int
					err := tx.QueryRowContext(readCtx, "SELECT 1").Scan(&value)
					if err != sql.ErrTxDone {
						t.Fatalf("query after rollback = %v, want sql.ErrTxDone", err)
					}
					return err
				}
				return nil
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Change() = %v, want context.Canceled", err)
			}
			select {
			case <-watch:
				t.Fatal("canceled transaction notified task watcher")
			default:
			}
		})
	}
}

func TestChangePreservesErrors(t *testing.T) {
	db := openTestStore(t, 25)
	t.Run("database error during cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var queryErr error
		err := db.Change(ctx, func(tx *Tx) error {
			_, queryErr = tx.Exec("SELECT * FROM missing_table")
			cancel()
			return queryErr
		})
		if queryErr == nil || err != queryErr {
			t.Fatalf("Change() = %v, want SQLite error %v", err, queryErr)
		}
	})
	t.Run("wrapped cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		want := fmt.Errorf("callback stopped: %w", context.Canceled)
		err := db.Change(ctx, func(*Tx) error {
			cancel()
			return want
		})
		if err != want {
			t.Fatalf("Change() = %v, want %v", err, want)
		}
	})
	t.Run("explicit rollback with live context", func(t *testing.T) {
		err := db.Change(t.Context(), func(tx *Tx) error {
			return tx.Rollback()
		})
		if err != sql.ErrTxDone {
			t.Fatalf("Change() = %v, want sql.ErrTxDone", err)
		}
	})
}

func TestChangeErrorPreservesDeadlineIdentity(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if err := changeError(ctx, sql.ErrTxDone); err != context.DeadlineExceeded {
		t.Fatalf("changeError() = %v, want context.DeadlineExceeded", err)
	}
}

func TestChangeInterrupted(t *testing.T) {
	db := openTestStore(t, 25)
	var interrupted *sqlite.Error
	err := db.Change(t.Context(), func(tx *Tx) error {
		// Keep a read statement active on the same connection so SQLite's
		// interrupt remains pending after the canceled statement returns.
		rows, err := tx.Query("SELECT 1 UNION ALL SELECT 2")
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("expected first row: %v", rows.Err())
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err = tx.ExecContext(ctx, `WITH RECURSIVE count(n) AS (
			SELECT 1 UNION ALL SELECT n+1 FROM count WHERE n < 1000000000
		) SELECT sum(n) FROM count`)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("long statement = %v, want context.DeadlineExceeded", err)
		}
		if rows.Next() {
			t.Fatal("interrupted query returned a row")
		}
		return rows.Err()
	})
	if !errors.As(err, &interrupted) || interrupted.Code() != sqlite3.SQLITE_INTERRUPT {
		t.Fatalf("Change() with a live context = %v, want SQLite interrupt", err)
	}
	if err != interrupted {
		t.Fatalf("Change() with a live context returned %v, want original error %v", err, interrupted)
	}
	queryErr := fmt.Errorf("read interrupted: %w", interrupted)

	t.Run("canceled callback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := db.Change(ctx, func(*Tx) error {
			cancel()
			return queryErr
		})
		var diagnostic *sqlite.Error
		if !errors.Is(err, context.Canceled) || !errors.Is(err, queryErr) ||
			!errors.As(err, &diagnostic) || diagnostic != interrupted {
			t.Fatalf("Change() = %v, want context.Canceled and the original SQLite interrupt", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		err := changeError(ctx, queryErr)
		var diagnostic *sqlite.Error
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, queryErr) ||
			!errors.As(err, &diagnostic) || diagnostic != interrupted {
			t.Fatalf("changeError() = %v, want context.DeadlineExceeded and the original SQLite interrupt", err)
		}
	})
}

func TestIsTaskMergedUsesCanonicalIssueKey(t *testing.T) {
	db := openTestStore(t, 25)
	seedTasks(t, db, "test/project", Merged)
	for _, tc := range []struct {
		key  string
		want bool
	}{
		{" Test/Project#1 ", true},
		{"test/project#2", false},
		{"test/project#3", false},
		{"other/project#1", false},
	} {
		if got, err := db.IsTaskMerged(t.Context(), tc.key); err != nil || got != tc.want {
			t.Errorf("IsTaskMerged(%q) = %t, %v; want %t", tc.key, got, err, tc.want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := db.IsTaskMerged(ctx, "test/project#1"); got || !errors.Is(err, context.Canceled) {
		t.Fatalf("failed SQLite lookup = %t, %v", got, err)
	}
}

func TestIsTaskMergedSurfacesDatabaseErrors(t *testing.T) {
	db := openTestStore(t, 25)
	if err := db.Change(t.Context(), func(tx *Tx) error {
		_, err := tx.Exec("DROP TABLE tasks")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.IsTaskMerged(t.Context(), "test/project#1"); got || err == nil || !strings.Contains(err.Error(), "no such table: tasks") {
		t.Fatalf("IsTaskMerged without tasks table = %t, %v; want false with the underlying SQLite error", got, err)
	}
}

func TestInstanceLockAcrossProcesses(t *testing.T) {
	const pathEnv = "CLICKVIBE_TEST_LOCK_PATH"
	if path := os.Getenv(pathEnv); path != "" {
		db, err := Open(path, 10)
		if db != nil {
			_ = db.Close()
		}
		if !errors.Is(err, ErrLocked) {
			t.Fatalf("second process: got %v, want exclusive-lock rejection", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInstanceLockAcrossProcesses$")
	child.Env = append(os.Environ(), pathEnv+"="+path)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("second instance did not reject the lock: %v\n%s", err, out)
	}
	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("open read-only diagnostics while writer holds the lock: %v", err)
	}
	defer reader.Close()
	if _, _, err := reader.Tasks(ctx, Filter{}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRefusesExistingUnversionedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.sqlite")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if _, err := legacy.Exec("CREATE TABLE tasks(legacy_state TEXT); INSERT INTO tasks VALUES ('running')"); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(path, 10); err == nil {
		_ = db.Close()
		t.Fatal("Go Daemon accepted the previous application's SQLite schema")
	}
	var value, journal string
	var version int
	if err := legacy.QueryRow("SELECT legacy_state FROM tasks").Scan(&value); err != nil {
		t.Fatal(err)
	}
	if err := legacy.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := legacy.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if value != "running" || version != 0 || journal != "delete" {
		t.Fatalf("legacy storage changed: row=%q version=%d journal=%q", value, version, journal)
	}
}

func TestClaimsRespectRepoFairnessAndWaitingTasks(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	seedTasks(t, db, "test/large", Queued)
	seedTasks(t, db, "test/small", Queued)
	seedTasks(t, db, "test/dependent", WaitingDeps)
	limits := []string{"test/large", "test/small", "test/dependent"}
	for _, expected := range []string{"test/large#1", "test/small#1", "test/dependent#2"} {
		task, ok, err := db.Claim(ctx, 3, limits)
		if err != nil || !ok || task.IssueKey != expected || task.State != Running {
			t.Fatalf("claim %s: got %+v, claimed=%t, err=%v", expected, task, ok, err)
		}
	}
	if _, ok, err := db.Claim(ctx, 3, limits); err != nil || ok {
		t.Fatalf("saturated claim: claimed=%t err=%v", ok, err)
	}
	running, _, err := db.Tasks(ctx, Filter{Repo: "test/small", State: Running})
	if err != nil || len(running) != 1 {
		t.Fatalf("find running task: %v, %v", running, err)
	}
	if err := db.SetAttention(ctx, running[0].ID, Running, NeedsInput, NeedsInput, "Which option?"); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 3, limits)
	if err != nil || !ok || task.IssueKey != "test/small#2" {
		t.Fatalf("returned human wait slot was not reclaimed: %+v, %t, %v", task, ok, err)
	}
}

func parkResume(t *testing.T, db *Store, issueKey, resume string) {
	t.Helper()
	ctx := context.Background()
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.IssueKey != issueKey {
			continue
		}
		if _, err := db.UpdateTask(ctx, task.ID, Queued, func(parked *Task) error {
			parked.ResumeState = resume
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("task %s not found", issueKey)
}

func TestClaimMergeHandoffObeysCapacityKeepsPriority(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	now := time.Now().UTC()
	const repo = "test/merge"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	tasks := []Task{
		{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, State: Queued, CreatedAt: now},
		{IssueKey: repo + "#2", Repo: repo, IssueNumber: 2, State: Queued, CreatedAt: now.Add(time.Second)},
		{IssueKey: repo + "#3", Repo: repo, IssueNumber: 3, State: Queued, CreatedAt: now.Add(2 * time.Second)},
	}
	if err := db.CommitDiscovery(ctx, repo, now.Add(2*time.Second), tasks, nil); err != nil {
		t.Fatal(err)
	}
	limits := []string{repo}

	// The coding session fills the only slot.
	task, ok, err := db.Claim(ctx, 1, limits)
	if err != nil || !ok || task.IssueKey != repo+"#1" || task.State != Running {
		t.Fatalf("coding claim: %+v claimed=%t err=%v", task, ok, err)
	}
	// approve_merge parks the second task; the executing merge now counts
	// against the effective limit, so nothing is admitted while slots are full.
	parkResume(t, db, repo+"#2", Merging)
	if _, ok, err := db.Claim(ctx, 1, limits); err != nil || ok {
		t.Fatalf("merge hand-off must obey full capacity: claimed=%t err=%v", ok, err)
	}
	// Free the slot; the queued merge hand-off still beats the coding candidate.
	running, _, err := db.Tasks(ctx, Filter{Repo: repo, State: Running})
	if err != nil || len(running) != 1 {
		t.Fatalf("find running task: %v, %v", running, err)
	}
	if err := db.SetAttention(ctx, running[0].ID, Running, NeedsInput, NeedsInput, "Which option?"); err != nil {
		t.Fatal(err)
	}
	task, ok, err = db.Claim(ctx, 1, limits)
	if err != nil || !ok || task.IssueKey != repo+"#2" || task.State != Merging || task.ResumeState != "" {
		t.Fatalf("merge hand-off lost the priority race: %+v claimed=%t err=%v", task, ok, err)
	}
}

func TestClaimMergeHandoffPriorityAcrossRepos(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	seedTasks(t, db, "test/busy", Queued)
	seedTasks(t, db, "test/idle", Queued)
	limits := []string{"test/busy", "test/idle"}

	if task, ok, err := db.Claim(ctx, 5, limits); err != nil || !ok || task.IssueKey != "test/busy#1" {
		t.Fatalf("first claim: %+v claimed=%t err=%v", task, ok, err)
	}
	// approve_merge parks test/busy#2 while test/busy holds one slot and
	// test/idle has none (the fairness-preferred coding candidate).
	parkResume(t, db, "test/busy#2", Merging)
	task, ok, err := db.Claim(ctx, 5, limits)
	if err != nil || !ok || task.IssueKey != "test/busy#2" || task.State != Merging {
		t.Fatalf("merge hand-off lost the priority race: %+v claimed=%t err=%v", task, ok, err)
	}
	// Coding fairness is untouched: the idle repo still wins the next slot.
	task, ok, err = db.Claim(ctx, 5, limits)
	if err != nil || !ok || task.IssueKey != "test/idle#1" || task.State != Running {
		t.Fatalf("coding fairness disturbed: %+v claimed=%t err=%v", task, ok, err)
	}
}

func TestClaimMergingConsumesCapacity(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	seedTasks(t, db, "test/merge", Queued)
	parkResume(t, db, "test/merge#1", Merging)
	limits := []string{"test/merge"}

	task, ok, err := db.Claim(ctx, 1, limits)
	if err != nil || !ok || task.IssueKey != "test/merge#1" || task.State != Merging {
		t.Fatalf("merge hand-off claim: %+v claimed=%t err=%v", task, ok, err)
	}
	// The executing merge now holds one slot of the effective limit.
	if _, ok, err := db.Claim(ctx, 1, limits); err != nil || ok {
		t.Fatalf("merging task must hold a slot: claimed=%t err=%v", ok, err)
	}
	task, ok, err = db.Claim(ctx, 2, limits)
	if err != nil || !ok || task.IssueKey != "test/merge#2" || task.State != Running {
		t.Fatalf("coding claim under raised limit: %+v claimed=%t err=%v", task, ok, err)
	}
}

func TestClaimParkedCodingResumeStillObeyCapacity(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	now := time.Now().UTC()
	const repo = "test/parked"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	tasks := []Task{
		{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, State: Queued, CreatedAt: now},
		{IssueKey: repo + "#2", Repo: repo, IssueNumber: 2, State: Queued, CreatedAt: now.Add(time.Second)},
		{IssueKey: repo + "#3", Repo: repo, IssueNumber: 3, State: Queued, CreatedAt: now.Add(2 * time.Second)},
	}
	if err := db.CommitDiscovery(ctx, repo, now.Add(2*time.Second), tasks, nil); err != nil {
		t.Fatal(err)
	}
	parkResume(t, db, repo+"#2", Running)
	parkResume(t, db, repo+"#3", Reviewing)
	limits := []string{repo}

	if task, ok, err := db.Claim(ctx, 1, limits); err != nil || !ok || task.IssueKey != repo+"#1" {
		t.Fatalf("coding claim: %+v claimed=%t err=%v", task, ok, err)
	}
	if _, ok, err := db.Claim(ctx, 1, limits); err != nil || ok {
		t.Fatalf("parked coding resume bypassed capacity: claimed=%t err=%v", ok, err)
	}
	task, ok, err := db.Claim(ctx, 2, limits)
	if err != nil || !ok || task.IssueKey != repo+"#2" || task.State != Running || task.ResumeState != "" {
		t.Fatalf("resume running: %+v claimed=%t err=%v", task, ok, err)
	}
	task, ok, err = db.Claim(ctx, 3, limits)
	if err != nil || !ok || task.IssueKey != repo+"#3" || task.State != Reviewing || task.ResumeState != "" {
		t.Fatalf("resume reviewing: %+v claimed=%t err=%v", task, ok, err)
	}
}

func TestMergeClaimLeavesCodingCursorUntouched(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	now := time.Now().UTC()
	for _, repo := range []string{"test/left", "test/right"} {
		if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
			t.Fatal(err)
		}
		tasks := []Task{
			{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, State: Queued, CreatedAt: now},
			{IssueKey: repo + "#2", Repo: repo, IssueNumber: 2, State: Queued, CreatedAt: now.Add(time.Second)},
			{IssueKey: repo + "#3", Repo: repo, IssueNumber: 3, State: Queued, CreatedAt: now.Add(2 * time.Second)},
		}
		if err := db.CommitDiscovery(ctx, repo, now.Add(2*time.Second), tasks, nil); err != nil {
			t.Fatal(err)
		}
	}
	limits := []string{"test/left", "test/right"}

	// Both repos reach one active slot each; test/left is dispatched first, so
	// test/right keeps the more recent coding cursor.
	if task, ok, err := db.Claim(ctx, 10, limits); err != nil || !ok || task.IssueKey != "test/left#1" {
		t.Fatalf("first coding claim: %+v claimed=%t err=%v", task, ok, err)
	}
	if task, ok, err := db.Claim(ctx, 10, limits); err != nil || !ok || task.IssueKey != "test/right#1" {
		t.Fatalf("second coding claim: %+v claimed=%t err=%v", task, ok, err)
	}

	// approve_merge parks test/left#2 while the repos stay equally loaded.
	parkResume(t, db, "test/left#2", Merging)
	task, ok, err := db.Claim(ctx, 10, limits)
	if err != nil || !ok || task.IssueKey != "test/left#2" || task.State != Merging {
		t.Fatalf("merge claim: %+v claimed=%t err=%v", task, ok, err)
	}

	// Equal slots: the coding tie-break must still see test/left as the least
	// recently dispatched repo, so a merge claim may not bump its cursor.
	task, ok, err = db.Claim(ctx, 10, limits)
	if err != nil || !ok || task.IssueKey != "test/left#3" || task.State != Running {
		t.Fatalf("merge claim disturbed the coding cursor: %+v claimed=%t err=%v", task, ok, err)
	}
}

func TestConcurrentClaimsAndDiscoveryDeduplicate(t *testing.T) {
	db := openTestStore(t, 50)
	seedTasks(t, db, "test/one", Queued)
	seedTasks(t, db, "TEST/ONE", Queued)
	var group sync.WaitGroup
	ctx := context.Background()
	claims := make(chan Task, 8)
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			task, ok, err := db.Claim(ctx, 2, []string{"test/one"})
			if err != nil {
				t.Errorf("claim: %v", err)
			}
			if ok {
				claims <- task
			}
		}()
	}
	group.Wait()
	if len(claims) != 2 {
		t.Fatalf("number of concurrent claims = %d, want 2", len(claims))
	}
	if first, second := <-claims, <-claims; first.ID == second.ID || first.Repo != "test/one" || second.Repo != "test/one" {
		t.Fatalf("one repo did not use both global slots: %+v, %+v", first, second)
	}
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil || len(tasks) != 2 {
		t.Fatalf("case-variant scan created duplicate tasks: count=%d err=%v", len(tasks), err)
	}
}

func TestEventWindowResyncAndMonotonicity(t *testing.T) {
	db := openTestStore(t, 2)
	ctx := context.Background()
	for i := range 3 {
		if err := db.AppendEvent(ctx, "wave.progress", "", map[string]string{"step": fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, latest, resync, err := db.Events(ctx, 0); err != nil || !resync || latest != 3 {
		t.Fatalf("expired cursor: latest=%d resync=%t err=%v", latest, resync, err)
	}
	events, latest, resync, err := db.Events(ctx, 1)
	if err != nil || resync || latest != 3 || len(events) != 2 || events[0].ID != 2 || events[1].ID != 3 {
		t.Fatalf("retained events: %+v latest=%d resync=%t err=%v", events, latest, resync, err)
	}
}

func TestExecutionGenerationMigrationPreservesOpenAttention(t *testing.T) {
	for _, version := range []int{17, 19, 21} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "state.sqlite")
			db, err := Open(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			const repo = "fixture/generation"
			seedTasks(t, db, repo, Running)
			tasks, _, err := db.Tasks(ctx, Filter{State: Running})
			if err != nil || len(tasks) != 1 {
				t.Fatalf("running fixture: %+v (%v)", tasks, err)
			}
			id := tasks[0].ID
			if err := db.SetAttention(ctx, id, Running, NeedsInput, NeedsInput, "Which route?"); err != nil {
				t.Fatal(err)
			}
			original, err := db.OpenAttention(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Change(ctx, func(tx *Tx) error {
				if _, err := tx.Exec("ALTER TABLE tasks DROP COLUMN execution_generation"); err != nil {
					return err
				}
				if version == 17 {
					if _, err := tx.Exec(`ALTER TABLE tasks DROP COLUMN external_merge_json;
						ALTER TABLE tasks DROP COLUMN reviewer_verification_json`); err != nil {
						return err
					}
				}
				_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", version))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			migrated, err := Open(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			db = migrated
			var schema int
			if err := db.db.QueryRow("PRAGMA user_version").Scan(&schema); err != nil || schema != schemaVersion {
				t.Fatalf("schema version = %d (%v)", schema, err)
			}
			open, err := db.OpenAttention(ctx, id)
			if err != nil || !reflect.DeepEqual(open, original) {
				t.Fatalf("stored attention changed: before=%+v after=%+v (%v)", original, open, err)
			}
			task, err := db.Task(ctx, id)
			if err != nil || task.State != NeedsInput || task.Revision != original.Revision || task.ExecutionGeneration != 0 {
				t.Fatalf("legacy task and generation: %+v (%v)", task, err)
			}
			err = db.Change(ctx, func(tx *Tx) error {
				_, err := tx.Exec(`INSERT INTO attentions(task_id,kind,revision,prompt_text,created_at)
					VALUES (?,?,?,?,?)`, id, NeedsInput, task.Revision+1, "duplicate", ns(time.Now()))
				return err
			})
			var constraint *sqlite.Error
			if !errors.As(err, &constraint) || constraint.Code() != sqlite3.SQLITE_CONSTRAINT_UNIQUE {
				t.Fatalf("single-open index accepted a duplicate: %v", err)
			}
			queued, err := db.UpdateTask(ctx, id, NeedsInput, func(task *Task) error {
				task.State, task.ResumeState = Queued, Running
				return nil
			})
			if err != nil || queued.ExecutionGeneration != 1 {
				t.Fatalf("first post-migration boundary: %+v (%v)", queued, err)
			}
			claimed, ok, err := db.Claim(ctx, 1, []string{repo})
			if err != nil || !ok || claimed.ID != id || claimed.ExecutionGeneration != 2 {
				t.Fatalf("first post-migration claim: %+v, %t (%v)", claimed, ok, err)
			}
		})
	}
}
