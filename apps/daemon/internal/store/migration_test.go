package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
)

func TestActorMigrationRemovesRetiredRepoLimits(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	seedV1(t, path)
	v2, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := v2.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(migrationV2); err != nil {
			return err
		}
		const previous = `{"max_worker_calls_per_task":15,"enabled":false,"max_lead_resumes":5,"max_workers_per_task":4}`
		return tx.PutOverride("org/repo", "", Override{Payload: []byte(previous), ETag: `"previous"`})
	}); err != nil {
		_ = v2.Close()
		t.Fatal(err)
	}
	if err := v2.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	retained, err := db.Override(ctx, "org/repo")
	const remaining = `{"enabled":false,"max_workers_per_task":4}`
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(remaining)))
	if err != nil || string(retained.Payload) != remaining || retained.ETag != etag {
		t.Fatalf("migrated override: %s (%s), %v", retained.Payload, retained.ETag, err)
	}
}

// seedV1 creates a database file with the exact version-1 schema plus legacy
// rows, bypassing migrate() via internal access, so Open migrates the old database.
func seedV1(t *testing.T, path string) {
	t.Helper()
	s, err := open(path, false)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := s.db.Exec(baseSchema); err != nil {
		t.Fatalf("create v1 schema: %v", err)
	}
	if _, err := s.db.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatalf("set version: %v", err)
	}
	now := ns(time.Now().UTC())
	seed := []string{
		`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at,resume_state,session_id)
		 VALUES ('t1','k1','org/repo',1,'legacy','evaluating',` + strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `,'executing','sess-old')`,
		`INSERT INTO task_runs(task_id,stage,session_id,backend,model,status,summary,started_at)
		 VALUES ('t1','evaluate','sess-old','claude','opus','running','did lead stuff',` + strconv.FormatInt(now, 10) + `)`,
		`INSERT INTO task_runs(task_id,stage,session_id,backend,model,status,summary,started_at,finished_at,tokens_in,tokens_out,duration_ms)
		 VALUES ('t1','wave','w1','codex','gpt','finished','worker output',` + strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now+1e9, 10) + `,10,20,1000)`,
		`INSERT INTO api_events(type,task_id,payload_json,created_at)
		 VALUES ('task.started','t1','{"task":"t1"}',` + strconv.FormatInt(now, 10) + `)`,
	}
	for _, stmt := range seed {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
	if err := s.db.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}
}

func TestMigrateFromV1PreservesAndNormalizes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	seedV1(t, path)
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open migrated: %v", err)
	}
	defer s.Close()

	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}

	ctx := context.Background()
	runs, err := s.Runs(ctx, "t1", false)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	if runs[0].Stage != "evaluate" || runs[0].Role != "lead" || runs[0].Summary != "did lead stuff" {
		t.Fatalf("legacy evaluate run not mapped: %+v", runs[0])
	}
	if runs[1].Stage != "wave" || runs[1].Role != "worker" || runs[1].Summary != "worker output" {
		t.Fatalf("legacy wave run not mapped: %+v", runs[1])
	}
	if runs[1].LogPath != "" {
		t.Fatalf("legacy runs must keep empty log_path: %+v", runs[1])
	}

	var state, resume, leadSession string
	if err := s.db.QueryRow(`SELECT state, resume_state, lead_session_id FROM tasks WHERE id='t1'`).
		Scan(&state, &resume, &leadSession); err != nil {
		t.Fatalf("task: %v", err)
	}
	if state != "running" || resume != "running" {
		t.Fatalf("state normalization failed: state=%s resume=%s", state, resume)
	}
	if leadSession != "" {
		t.Fatalf("lead_session_id should default empty, got %q", leadSession)
	}

	// Legacy summary values survive in the raw column while Run reads result_summary.
	var legacySummary string
	if err := s.db.QueryRow(`SELECT summary FROM task_runs WHERE stage='wave'`).Scan(&legacySummary); err != nil {
		t.Fatalf("raw summary: %v", err)
	}
	if legacySummary != "worker output" {
		t.Fatalf("raw legacy summary lost: %q", legacySummary)
	}

	// Pre-migration event keeps null run_id and stays readable.
	events, _, _, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].RunID != nil {
		t.Fatalf("legacy event mishandled: %+v", events)
	}
}

func TestMigrateFreshV0(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	defer s.Close()
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != schemaVersion {
		t.Fatalf("fresh schema version = %d, want %d", version, schemaVersion)
	}
	// Fresh v0 path creates the v1 schema first, then migrates; verify the
	// tasks table gained lead_session_id without any destructive step.
	ctx := context.Background()
	if _, err := s.Runs(ctx, "none", false); err != nil {
		t.Fatalf("runs query: %v", err)
	}
	for _, column := range []string{"active_since", "active_ms", "budget_started_at", "budget_base_ms", "budget_exceeded"} {
		var count int
		err := s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name=?", column).Scan(&count)
		if err != nil || count != 0 {
			t.Errorf("fresh schema column %s: count=%d (%v)", column, count, err)
		}
	}
	// The audit enforcement boundary exists on every fresh database: the
	// shared journal and the outbox, but no legacy pending archive.
	for _, table := range []string{"audit_comments", "audit_events"} {
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 1 {
			t.Errorf("fresh schema table %s: count=%d (%v)", table, count, err)
		}
	}
	var pending int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='audit_pending'`).Scan(&pending); err != nil || pending != 0 {
		t.Errorf("fresh schema audit_pending: count=%d (%v)", pending, err)
	}
}

func TestOpenV4WithRetiredTaskClockColumns(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous-v4.sqlite")
	old, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	seedTasks(t, old, "example/repo", Queued)
	if _, err := old.db.Exec(`
		ALTER TABLE tasks ADD COLUMN active_since INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE tasks ADD COLUMN active_ms INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE tasks ADD COLUMN budget_started_at INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE tasks ADD COLUMN budget_base_ms INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE tasks ADD COLUMN budget_exceeded TEXT NOT NULL DEFAULT '';
		UPDATE tasks SET active_since=1, active_ms=86400000, budget_started_at=1,
			budget_base_ms=42, budget_exceeded='previous budget exhausted';
	`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, ok, err := db.Claim(ctx, 1, []string{"example/repo"})
	if err != nil || !ok || task.State != Running {
		t.Fatalf("legacy clock prevented normal claim: %+v (%v)", task, err)
	}
	wire, err := json.Marshal(task)
	if err != nil || strings.Contains(string(wire), "active_ms") || strings.Contains(string(wire), "budget_exceeded") {
		t.Fatalf("legacy clock leaked into API task: %s (%v)", wire, err)
	}
}

func TestMigrateV4PreservesTasksAndMailboxAcrossReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous-v4.db")
	seedV4(t, path)

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate v4: %v", err)
	}
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	legacy, err := db.Task(ctx, "t-old")
	if err != nil {
		t.Fatal(err)
	}
	if legacy.ReviewRounds != 1 || legacy.ReviewedBaseSHA != "frozen-base" || legacy.PRBody != "old body" {
		t.Fatalf("legacy review columns lost: %+v", legacy)
	}
	// The drift counter defaults to a zero streak for pre-migration tasks.
	if legacy.BaseDriftRounds != 0 {
		t.Fatalf("legacy base_drift_rounds = %d, want 0", legacy.BaseDriftRounds)
	}
	lead := LeadActorID("t-old")
	pending, err := db.PendingActorMessages(ctx, "t-old", lead)
	if err != nil || len(pending) != 2 || pending[0].Kind != "worker_finished" || pending[1].Kind != "system_nudge" {
		t.Fatalf("legacy pending mailbox: %+v, %v", pending, err)
	}

	// The strict-baseline contract kind rides the existing pending mailbox:
	// repeated drift events coalesce in id order ahead of the Lead's next turn.
	for _, kind := range []string{MailboxBaseBranchStale, "human_reply", MailboxBaseBranchStale} {
		if _, err := db.EnqueueActorMessage(ctx, ActorMessage{TaskID: "t-old", ToActorID: lead,
			Kind: kind, Payload: json.RawMessage(`{"base":"origin/dev"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if MailboxBaseBranchStale != "base_branch_stale" {
		t.Fatalf("contract kind drifted: %q", MailboxBaseBranchStale)
	}
	pending, err = reopened.PendingActorMessages(ctx, "t-old", lead)
	if err != nil || len(pending) != 5 || pending[0].Kind != "worker_finished" ||
		pending[1].Kind != "system_nudge" || pending[2].Kind != MailboxBaseBranchStale ||
		pending[3].Kind != "human_reply" || pending[4].Kind != MailboxBaseBranchStale {
		t.Fatalf("coalesced pending order across reopen: %+v, %v", pending, err)
	}
	ids := make([]int64, 0, len(pending))
	for _, message := range pending {
		ids = append(ids, message.ID)
	}
	if err := reopened.MarkActorMessagesDelivered(ctx, "t-old", lead, ids); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	final, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer final.Close()
	if pending, err = final.PendingActorMessages(ctx, "t-old", lead); err != nil || len(pending) != 0 {
		t.Fatalf("delivery did not persist across reopen: %+v, %v", pending, err)
	}
	// The migrated counter round-trips through SaveTask.
	if _, err := final.UpdateTask(ctx, "t-old", legacy.State, func(task *Task) error {
		task.BaseDriftRounds = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := final.Task(ctx, "t-old")
	if err != nil || got.BaseDriftRounds != 2 || got.Revision != legacy.Revision+1 {
		t.Fatalf("base_drift_rounds update: %+v, %v", got, err)
	}
}

func TestMigrateV5AddsConsecutiveDesignTripsAcrossReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous-v5.db")
	seedV5(t, path)

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate v5: %v", err)
	}
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	legacy, err := db.Task(ctx, "t-old")
	if err != nil {
		t.Fatal(err)
	}
	// Pre-migration tasks start with a zero design-trip streak while every
	// other task column survives the additive migration untouched.
	if legacy.ConsecutiveDesignTrips != 0 {
		t.Fatalf("legacy consecutive_design_trips = %d, want 0", legacy.ConsecutiveDesignTrips)
	}
	if legacy.ReviewRounds != 1 || legacy.ReviewedBaseSHA != "frozen-base" || legacy.PRBody != "old body" || legacy.BaseDriftRounds != 0 {
		t.Fatalf("legacy task columns lost: %+v", legacy)
	}

	// The migrated counter round-trips through SaveTask and the task JSON wire name.
	updated, err := db.UpdateTask(ctx, "t-old", legacy.State, func(task *Task) error {
		task.ConsecutiveDesignTrips = 2
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(updated)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), `"consecutive_design_trips":2`) {
		t.Fatalf("task JSON is missing consecutive_design_trips: %s", wire)
	}
	got, err := db.Task(ctx, "t-old")
	if err != nil || got.ConsecutiveDesignTrips != 2 || got.Revision != legacy.Revision+1 {
		t.Fatalf("consecutive_design_trips update: %+v, %v", got, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening reruns migrate() harmlessly and the persisted streak survives.
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatalf("reopen after migration: %v", err)
	}
	defer reopened.Close()
	if err := reopened.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	got, err = reopened.Task(ctx, "t-old")
	if err != nil || got.ConsecutiveDesignTrips != 2 {
		t.Fatalf("streak did not persist across reopen: %+v, %v", got, err)
	}
}

func TestMigrateV8AddsCIRepairRoundsAcrossReopens(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous-v8.db")
	seedV5(t, path)
	legacy, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	err = legacy.Change(ctx, func(tx *Tx) error {
		for _, migration := range []string{migrationV6, migrationV7, migrationV8} {
			if _, err := tx.Exec(migration); err != nil {
				return err
			}
		}
		return nil
	})
	if closeErr := legacy.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed v8: %v, close: %v", err, closeErr)
	}

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate v8: %v", err)
	}
	task, err := db.Task(ctx, "t-old")
	if err != nil {
		t.Fatal(err)
	}
	if task.CIRepairRounds != 0 || task.State != Reviewing || task.ReviewRounds != 1 ||
		task.ReviewedBaseSHA != "frozen-base" || task.PRBody != "old body" || task.Revision != 1 {
		t.Fatalf("unexpected migrated task: %+v", task)
	}
	updated, err := db.UpdateTask(ctx, task.ID, Reviewing, func(task *Task) error {
		task.CIRepairRounds = 2
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(updated)
	if err != nil || !strings.Contains(string(wire), `"ci_repair_rounds":2`) {
		t.Fatalf("task JSON lacks saved CI repair rounds: %s (%v)", wire, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for reopen := 1; reopen <= 2; reopen++ {
		db, err := Open(path, 100)
		if err != nil {
			t.Fatalf("reopen %d: %v", reopen, err)
		}
		var version int
		versionErr := db.db.QueryRow("PRAGMA user_version").Scan(&version)
		saved, taskErr := db.Task(ctx, task.ID)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if versionErr != nil || version != schemaVersion {
			t.Fatalf("reopen %d schema version = %d (%v), want %d", reopen, version, versionErr, schemaVersion)
		}
		if taskErr != nil || saved.CIRepairRounds != 2 || saved.State != Reviewing ||
			saved.Revision != task.Revision+1 {
			t.Fatalf("reopen %d lost saved task state: %+v (%v)", reopen, saved, taskErr)
		}
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 1 {
		t.Fatalf("expected one pre-migration snapshot, got %v", snapshots)
	}
}

func TestSaveTaskCIRepairRoundsByState(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 100)
	const repo = "test/project"
	const rounds = 3
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []Task{
		{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, State: Queued, CIRepairRounds: rounds, CreatedAt: now},
		{IssueKey: repo + "#2", Repo: repo, IssueNumber: 2, State: Queued, CIRepairRounds: rounds, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, lastEvent, err := db.Tasks(ctx, Filter{Repo: repo})
	if err != nil || len(tasks) != 2 {
		t.Fatalf("load discovered tasks: %+v (%v)", tasks, err)
	}
	for _, task := range tasks {
		if task.CIRepairRounds != rounds {
			t.Fatalf("discovered task %s has %d CI repair rounds, want %d", task.ID, task.CIRepairRounds, rounds)
		}
	}
	for _, state := range []string{WaitingDeps, Queued, Running, NeedsInput, Reviewing, ReadyToMerge, Merging, Reconcile} {
		if err := db.Change(ctx, func(tx *Tx) error {
			task, err := tx.Task(tasks[0].ID)
			if err != nil {
				return err
			}
			task.State = state
			return tx.SaveTask(&task)
		}); err != nil {
			t.Fatalf("save %s: %v", state, err)
		}
		saved, err := db.Task(ctx, tasks[0].ID)
		if err != nil || saved.State != state || saved.CIRepairRounds != rounds {
			t.Fatalf("save %s lost CI repair rounds: %+v (%v)", state, saved, err)
		}
	}
	for i, state := range []string{Merged, Cancelled} {
		if err := db.Change(ctx, func(tx *Tx) error {
			task, err := tx.Task(tasks[i].ID)
			if err != nil {
				return err
			}
			task.State = state
			if err := tx.SaveTask(&task); err != nil {
				return err
			}
			if task.CIRepairRounds != 0 {
				return fmt.Errorf("saved task still has %d CI repair rounds", task.CIRepairRounds)
			}
			return nil
		}); err != nil {
			t.Fatalf("save %s: %v", state, err)
		}
		saved, err := db.Task(ctx, tasks[i].ID)
		if err != nil || saved.State != state || saved.CIRepairRounds != 0 {
			t.Fatalf("save %s did not clear CI repair rounds: %+v (%v)", state, saved, err)
		}
	}
	events, _, _, err := db.Events(ctx, lastEvent)
	if err != nil || len(events) < 2 {
		t.Fatalf("load task events: %+v (%v)", events, err)
	}
	for i, event := range events[len(events)-2:] {
		if event.Type != "task.updated" || event.TaskID != tasks[i].ID ||
			!strings.Contains(string(event.Payload), `"ci_repair_rounds":0`) {
			t.Fatalf("terminal update event has unexpected payload: %+v", event)
		}
	}
}

func TestMigrateFromV2BranchSchemaPreservesDesignTrips(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous-v6.db")
	seedV5(t, path)
	legacy, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	err = legacy.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(migrationV6); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE tasks SET consecutive_design_trips=2 WHERE id='t-old'")
		return err
	})
	if closeErr := legacy.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed v6: %v, close: %v", err, closeErr)
	}
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(ctx, "t-old")
	if err != nil || task.ConsecutiveDesignTrips != 2 {
		t.Fatalf("design trips after migration: %+v, %v", task, err)
	}
	if _, err := db.NodeSettings(ctx, 2); err != nil {
		t.Fatalf("node settings after migration: %v", err)
	}
	if err := db.recordProgressAt(ctx, 7, 1, 0, func(*Tx) error { return nil }); err != nil {
		t.Fatalf("Shim progress after migration: %v", err)
	}
	snapshots := snapshotPaths(t, path)
	if len(snapshots) != 1 {
		t.Fatalf("want a single v6 snapshot, got %v", snapshots)
	}
}

// seedV5 replays the v1..v5 migrations on a raw database and inserts legacy
// rows, bypassing migrate() so Open performs the v6 migration on real data.
func seedV5(t *testing.T, path string) {
	t.Helper()
	s, err := open(path, false)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer s.db.Close()
	if _, err := s.db.Exec(baseSchema); err != nil {
		t.Fatalf("create v1 schema: %v", err)
	}
	for _, schema := range []string{migrationV2, migrationV3, migrationV4, migrationV5} {
		if _, err := s.db.Exec(schema); err != nil {
			t.Fatalf("apply migration: %v", err)
		}
	}
	now := ns(time.Now().UTC())
	stmt := `INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at,
		review_rounds,reviewed_base_sha,pr_body) VALUES
		('t-old','legacy/repo#7','legacy/repo',7,'design trip survivor','reviewing',` +
		strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `,1,'frozen-base','old body')`
	if _, err := s.db.Exec(stmt); err != nil {
		t.Fatalf("seed: %v\n%s", err, stmt)
	}
}

// seedV4 replays the v1..v4 migrations on a raw database and inserts legacy
// rows, bypassing migrate() so Open performs the current migration on real data.
func seedV4(t *testing.T, path string) {
	t.Helper()
	s, err := open(path, false)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer s.db.Close()
	if _, err := s.db.Exec(baseSchema); err != nil {
		t.Fatalf("create v1 schema: %v", err)
	}
	for _, schema := range []string{migrationV2, migrationV3, migrationV4} {
		if _, err := s.db.Exec(schema); err != nil {
			t.Fatalf("apply migration: %v", err)
		}
	}
	now := ns(time.Now().UTC())
	seed := []string{
		`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at,
			review_rounds,reviewed_base_sha,pr_body) VALUES
			('t-old','legacy/repo#7','legacy/repo',7,'drift survivor','reviewing',` +
			strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `,1,'frozen-base','old body')`,
		`INSERT INTO task_actors(id,task_id,role,backend,state,created_at,updated_at)
			VALUES ('t-old:lead','t-old','lead','pi','idle',` +
			strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `)`,
		`INSERT INTO actor_mailbox(task_id,to_actor_id,kind,payload_json,status,created_at,delivered_at)
			VALUES ('t-old','t-old:lead','worker_finished','{}','delivered',` +
			strconv.FormatInt(now-1, 10) + `,` + strconv.FormatInt(now, 10) + `)`,
		`INSERT INTO actor_mailbox(task_id,to_actor_id,kind,payload_json,created_at)
			VALUES ('t-old','t-old:lead','worker_finished','{"summary":"done"}',` + strconv.FormatInt(now+1, 10) + `)`,
		`INSERT INTO actor_mailbox(task_id,to_actor_id,kind,payload_json,created_at)
			VALUES ('t-old','t-old:lead','system_nudge','{"text":"wake"}',` + strconv.FormatInt(now+2, 10) + `)`,
	}
	for _, stmt := range seed {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
}

// Legacy #224-lineage audit shapes, kept verbatim from the removed design:
// migration_test replays them to build upgrade fixtures, and migrateV10
// re-ensures the journal with the same columns so claims made by earlier
// binaries still gate delivery.
const legacyAuditV6 = `
CREATE TABLE IF NOT EXISTS audit_comments (
	task_id TEXT NOT NULL REFERENCES tasks(id),
	marker_key TEXT NOT NULL,
	claimed_at INTEGER NOT NULL,
	PRIMARY KEY (task_id, marker_key)
);
`

const legacyAuditV7 = `
CREATE TABLE IF NOT EXISTS audit_pending (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	repo TEXT NOT NULL COLLATE NOCASE,
	issue_number INTEGER NOT NULL,
	kind TEXT NOT NULL,
	marker_key TEXT NOT NULL,
	body TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	UNIQUE (task_id, marker_key)
);
`

// f16LegacyBody is the original F16 fixture shape: a fully rendered legacy
// review body — carrying a synthetic credential, a private path, and a raw
// verdict — persisted by the removed pre-reset renderer. Its provenance is
// untrusted, so migration must keep it in the local archive and never copy
// any fragment into a sendable outbox row.
const f16LegacyBody = "🤖 ClickVibe — review round 1\n\n" +
	"Reviewed HEAD: f16f16f16f16f16f16f16f16f16f16f16f16f16f16f16\n\n" +
	"Reviewer notes: leaked credential GITHUB_TOKEN=ghp_F16SyntheticCredentialToken123456 " +
	"while reading /home/f16/.config/clickvibe.\n\n" +
	"Verdict: APPROVE — the fix looks good to me.\n"

const f16MergedBody = "🤖 ClickVibe — merged, awaiting acceptance\n\n" +
	"token ghp_F16SyntheticCredentialToken123456\n"

// f16Credential is the distinctive fragment no sendable row may carry.
const f16Credential = "ghp_F16SyntheticCredentialToken123456"

// seedLegacy224Audit applies the #224-lineage audit tables plus fixture
// statements on top of a seedV5 database and closes at the given version,
// so Open performs the real converge on legacy data.
func seedLegacy224Audit(t *testing.T, path string, version int, stmts []string) {
	t.Helper()
	s, err := open(path, false)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	failed := true
	defer func() {
		if err := s.db.Close(); failed && err != nil {
			t.Errorf("close raw: %v", err)
		}
	}()
	for _, schema := range []string{legacyAuditV6, legacyAuditV7} {
		if _, err := s.db.Exec(schema); err != nil {
			t.Fatalf("apply legacy audit schema: %v", err)
		}
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("seed legacy audit row: %v\n%s", err, stmt)
		}
	}
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		t.Fatalf("set version: %v", err)
	}
	failed = false
}

// dumpTable reads every column of every row into one string for leak and
// archive assertions.
func dumpTable(t *testing.T, db *Store, table string) string {
	t.Helper()
	rows, err := db.db.Query("SELECT * FROM " + table)
	if err != nil {
		t.Fatalf("dump %s: %v", table, err)
	}
	names, err := rows.Columns()
	if err != nil {
		t.Fatalf("dump %s columns: %v", table, err)
	}
	values := make([]any, len(names))
	pointers := make([]any, len(names))
	for i := range values {
		pointers[i] = &values[i]
	}
	var b strings.Builder
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			t.Fatalf("dump %s scan: %v", table, err)
		}
		for i, value := range values {
			fmt.Fprintf(&b, "%s=%v;\n", names[i], value)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("dump %s: %v", table, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("dump %s close: %v", table, err)
	}
	return b.String()
}

func TestMigrateLegacy224V7ArchivesBodiesWithoutSendableCopy(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous-v7.db")
	seedV5(t, path)
	now := ns(time.Now().UTC())
	seedLegacy224Audit(t, path, 7, []string{
		// Keep the legacy reconcile milestone eligible for FIFO delivery.
		`UPDATE tasks SET state='reconcile',resume_state='reviewing',revision=4 WHERE id='t-old'`,
		`INSERT INTO attentions(task_id,kind,revision,prompt_text,created_at) VALUES
			('t-old','reconcile_required',4,'legacy pause',` + strconv.FormatInt(now, 10) + `)`,
		// A legacy-claimed identity: the removed dispatcher journaled this
		// attempt before stopping, so migration must not re-enqueue it.
		`INSERT INTO audit_comments(task_id,marker_key,claimed_at) VALUES ('t-old','review/run=2',` + strconv.FormatInt(now, 10) + `)`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'review','review/run=1','` + f16LegacyBody + `',` + strconv.FormatInt(now-1, 10) + `)`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'merged','merge/pr=7:head=abcdef0123456789abcdef0123456789abcdef01','` + f16MergedBody + `',` + strconv.FormatInt(now, 10) + `)`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'review','review/run=2','claimed before stop',` + strconv.FormatInt(now+1, 10) + `)`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'report','review/run=3','unknown milestone kind',` + strconv.FormatInt(now+2, 10) + `)`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'review','junk-marker','malformed identity',` + strconv.FormatInt(now+3, 10) + `)`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'reconcile','reconcile/rev=4','reconcile pause',` + strconv.FormatInt(now+4, 10) + `)`,
	})

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate legacy v7: %v", err)
	}
	defer db.Close()

	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	// The upstream pieces the #224 lineage never built are ensured, and the
	// missing design-trip column was detected and added.
	if _, err := db.NodeSettings(ctx, 2); err != nil {
		t.Fatalf("node_overrides after migration: %v", err)
	}
	if err := db.recordProgressAt(ctx, 77, 1, 0, func(*Tx) error { return nil }); err != nil {
		t.Fatalf("shim_progress after migration: %v", err)
	}
	task, err := db.Task(ctx, "t-old")
	if err != nil || task.ConsecutiveDesignTrips != 0 {
		t.Fatalf("design-trip column after migration: %+v, %v", task, err)
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 1 {
		t.Fatalf("want one v7 pre-migration snapshot, got %v", snapshots)
	}

	// Sendable rows are metadata-only: bounded identity and safe numeric
	// metadata derived from the marker, no evidence, no decision, no body.
	events, err := db.AuditEvents(ctx, 10)
	if err != nil {
		t.Fatalf("outbox after migration: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("sendable rows = %d, want 3 (claimed and untrustworthy rows skipped): %+v", len(events), events)
	}
	want := []AuditEvent{
		{Key: "review/run=1", Kind: AuditReview, Round: 1},
		{Key: "merge/pr=7:head=abcdef0123456789abcdef0123456789abcdef01", Kind: AuditMerge, PRNumber: 7,
			HeadSHA: "abcdef0123456789abcdef0123456789abcdef01"},
		{Key: "reconcile/rev=4", Kind: AuditReconcile, Round: 4},
	}
	for i, event := range events {
		if event.TaskID != "t-old" || event.Key != want[i].Key || event.Kind != want[i].Kind ||
			event.PRNumber != want[i].PRNumber || event.HeadSHA != want[i].HeadSHA ||
			event.Round != want[i].Round || event.Decision != "" || event.Evidence != "" || event.Version != 0 {
			t.Fatalf("migrated ref %d = %+v, want metadata-only %+v", i, event, want[i])
		}
	}

	// The frozen invariant, over every column of every sendable row: no
	// fragment of the legacy rendered bodies — credential, path, verdict —
	// reached the outbox.
	dump := dumpTable(t, db, "audit_events")
	for _, fragment := range []string{f16Credential, "GITHUB_TOKEN", "Verdict", "/home/f16", "leaked credential", "awaiting acceptance"} {
		if strings.Contains(dump, fragment) {
			t.Fatalf("legacy body fragment %q reached a sendable row:\n%s", fragment, dump)
		}
	}

	// The archive keeps the legacy rows locally, exactly as persisted.
	archive := dumpTable(t, db, "audit_pending")
	var archiveRows int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM audit_pending`).Scan(&archiveRows); err != nil {
		t.Fatal(err)
	}
	if archiveRows != 6 || !strings.Contains(archive, f16Credential) || !strings.Contains(archive, "Verdict") {
		t.Fatalf("legacy archive must keep all %d rows with bodies intact:\n%s", archiveRows, archive)
	}

	// The legacy journal gates delivery: the previously attempted identity
	// is honored, FIFO claim serves the three refs in id order, and every
	// claim is journaled and retired so a restart cannot re-deliver it.
	if err := db.Change(ctx, func(tx *Tx) error {
		got, err := tx.AuditAttempted("t-old", "review/run=2")
		if !got {
			t.Fatal("legacy claimed identity lost")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	order := []string{"review/run=1", "merge/pr=7:head=abcdef0123456789abcdef0123456789abcdef01", "reconcile/rev=4"}
	for i, key := range order {
		event, ok, err := db.ClaimAuditEvent(ctx)
		if err != nil || !ok || event.Key != key {
			t.Fatalf("FIFO claim %d = %+v, ok=%v, %v; want %s", i, event, ok, err, key)
		}
	}
	if _, ok, err := db.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("empty queue claim = ok=%v, %v", ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if _, ok, err := reopened.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("claimed events re-delivered after restart: ok=%v, %v", ok, err)
	}
	if err := reopened.Change(ctx, func(tx *Tx) error {
		for _, key := range append(order, "review/run=2") {
			attempted, err := tx.AuditAttempted("t-old", key)
			if err != nil {
				return err
			}
			if !attempted {
				t.Fatalf("journal lost identity %s across restart", key)
			}
		}
		// Migration/reopen cannot enqueue a stale attempted key: the enqueue
		// of a journaled identity is silently skipped.
		return tx.EnqueueAuditEvent(AuditEvent{TaskID: "t-old", Key: "review/run=2", Kind: AuditReview, Round: 2})
	}); err != nil {
		t.Fatal(err)
	}
	if events, err = reopened.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("stale attempted key re-enqueued: %+v, %v", events, err)
	}
}

func TestMigrate224V8ConvergesUpstreamPiecesAndOutbox(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous-v8.db")
	seedV5(t, path)
	now := ns(time.Now().UTC())
	seedLegacy224Audit(t, path, 8, []string{
		`ALTER TABLE tasks ADD COLUMN consecutive_design_trips INTEGER NOT NULL DEFAULT 0`,
		`UPDATE tasks SET consecutive_design_trips=2 WHERE id='t-old'`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'merged','merge/pr=9:head=0123456789abcdef0123456789abcdef01234567','` + f16MergedBody + `',` + strconv.FormatInt(now, 10) + `)`,
	})

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate draft v8: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema version = %d, %v; want %d", version, err, schemaVersion)
	}
	// The upstream v8 pieces the draft lineage lacked are ensured without
	// touching stored state.
	if _, err := db.NodeSettings(ctx, 2); err != nil {
		t.Fatalf("node_overrides after migration: %v", err)
	}
	if err := db.recordProgressAt(ctx, 88, 1, 0, func(*Tx) error { return nil }); err != nil {
		t.Fatalf("shim_progress after migration: %v", err)
	}
	task, err := db.Task(ctx, "t-old")
	if err != nil || task.ConsecutiveDesignTrips != 2 {
		t.Fatalf("stored streak must survive convergence: %+v, %v", task, err)
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 1 {
		t.Fatalf("want one v8 pre-migration snapshot, got %v", snapshots)
	}

	// The unclaimed legacy merged row became a metadata-only ref; the body
	// stayed behind in the archive.
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("outbox after draft v8 migration: %+v, %v", events, err)
	}
	event := events[0]
	if event.Key != "merge/pr=9:head=0123456789abcdef0123456789abcdef01234567" || event.Kind != AuditMerge ||
		event.PRNumber != 9 || event.HeadSHA != "0123456789abcdef0123456789abcdef01234567" ||
		event.Version != 0 || event.Evidence != "" {
		t.Fatalf("migrated ref wrong: %+v", event)
	}
	if dump := dumpTable(t, db, "audit_events"); strings.Contains(dump, f16Credential) {
		t.Fatalf("legacy body fragment reached a sendable row:\n%s", dump)
	}
	if archive := dumpTable(t, db, "audit_pending"); !strings.Contains(archive, f16Credential) {
		t.Fatalf("legacy archive lost:\n%s", archive)
	}
	if _, ok, err := db.ClaimAuditEvent(ctx); err != nil || !ok || events[0].Key == "" {
		t.Fatalf("claim migrated ref: ok=%v, %v", ok, err)
	}
}

func TestMigrateUpstreamV8AddsAuditOutbox(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upstream-v8.db")
	func() {
		s, err := open(path, false)
		if err != nil {
			t.Fatalf("open raw: %v", err)
		}
		defer s.db.Close()
		if _, err := s.db.Exec(baseSchema); err != nil {
			t.Fatalf("create v1 schema: %v", err)
		}
		for _, schema := range []string{migrationV2, migrationV3, migrationV4, migrationV5, migrationV6, migrationV7, migrationV8} {
			if _, err := s.db.Exec(schema); err != nil {
				t.Fatalf("apply migration: %v", err)
			}
		}
		// migrationV8 left the database at version 8; seed one task for the
		// outbox foreign key.
		now := ns(time.Now().UTC())
		if _, err := s.db.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES ('t-up','upstream/repo#3','upstream/repo',3,'upstream v8','reviewing',` +
			strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `)`); err != nil {
			t.Fatalf("seed task: %v", err)
		}
	}()

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate upstream v8: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema version = %d, %v; want %d", version, err, schemaVersion)
	}
	var pending int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='audit_pending'`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("upstream lineage must not grow a legacy archive: %d (%v)", pending, err)
	}
	// Design trips survive untouched and the outbox is usable immediately.
	task, err := db.Task(ctx, "t-up")
	if err != nil || task.ConsecutiveDesignTrips != 0 {
		t.Fatalf("upstream task after migration: %+v, %v", task, err)
	}
	evidence := `{"summary":"sanitized bounded evidence","paths":["pkg/x.go"]}`
	fixtures := []AuditEvent{
		{TaskID: "t-up", Key: "review/run=1", Kind: AuditReview, Round: 1, Decision: AuditApprove,
			Evidence: evidence, Version: AuditEventVersion},
		{TaskID: "t-up", Key: "merge/pr=11:head=0123456789abcdef0123456789abcdef01234567", Kind: AuditMerge,
			PRNumber: 11, HeadSHA: "0123456789abcdef0123456789abcdef01234567"},
	}
	for _, event := range fixtures {
		if err := db.EnqueueAuditEvent(ctx, event); err != nil {
			t.Fatalf("enqueue %s: %v", event.Key, err)
		}
	}
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 2 || events[0].Evidence != evidence || events[0].Decision != AuditApprove ||
		events[0].Version != AuditEventVersion {
		t.Fatalf("FIFO read with evidence: %+v, %v", events, err)
	}
	claimed, ok, err := db.ClaimAuditEvent(ctx)
	if err != nil || !ok || claimed.Key != "review/run=1" || claimed.Evidence != evidence {
		t.Fatalf("claim: %+v ok=%v %v", claimed, ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	claimed, ok, err = reopened.ClaimAuditEvent(ctx)
	if err != nil || !ok || claimed.Key != fixtures[1].Key || claimed.PRNumber != 11 {
		t.Fatalf("claim after restart: %+v ok=%v %v", claimed, ok, err)
	}
	if _, ok, err := reopened.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("drained queue claim: ok=%v, %v", ok, err)
	}
	if err := reopened.Change(ctx, func(tx *Tx) error {
		attempted, err := tx.AuditAttempted("t-up", "review/run=1")
		if err != nil {
			return err
		}
		if !attempted {
			t.Fatal("journal lost claimed identity across restart")
		}
		return tx.EnqueueAuditEvent(fixtures[0])
	}); err != nil {
		t.Fatal(err)
	}
	if events, err = reopened.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("claimed identity re-enqueued after restart: %+v, %v", events, err)
	}
}

// seedDraftV9 builds the real #224 draft v9 shape on top of seedV5: the
// upstream pieces, a live design-trip streak, the audit boundary holding one
// legacy-retired metadata ref plus one runtime evidence event, one claimed
// identity retired from the outbox, and the retained audit_pending archive
// including a stale reconcile row retired with no journal claim —
// ClaimReconcileAuditMarker leaves no marker for stale revisions, so only
// the completed-audit pre-probe can keep this row retired. Closed at
// version 9, before ci_repair_rounds existed. Returns the claimed merge
// marker for reuse.
func seedDraftV9(t *testing.T, path string) string {
	t.Helper()
	seedV5(t, path)
	now := ns(time.Now().UTC())
	mergeMarker := "merge/pr=7:head=abcdef0123456789abcdef0123456789abcdef01"
	s, err := open(path, false)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	failed := true
	defer func() {
		if err := s.db.Close(); failed && err != nil {
			t.Errorf("close raw: %v", err)
		}
	}()
	// migrationV10's ensures are byte-identical to the draft v9 audit DDL,
	// so replaying them here reproduces the exact retired-source shape.
	for _, schema := range []string{migrationV6, migrationV7, migrationV8, migrationV10, legacyAuditV7} {
		if _, err := s.db.Exec(schema); err != nil {
			t.Fatalf("apply draft v9 schema: %v", err)
		}
	}
	stmts := []string{
		`UPDATE tasks SET consecutive_design_trips=2 WHERE id='t-old'`,
		`INSERT INTO audit_events(task_id,marker_key,kind,round,created_at) VALUES
			('t-old','review/run=1','review',1,` + strconv.FormatInt(now-2, 10) + `)`,
		`INSERT INTO audit_events(task_id,marker_key,kind,round,decision,evidence_json,version,created_at) VALUES
			('t-old','review/run=3','review',3,'` + AuditApprove + `','{"summary":"sanitized bounded evidence"}',1,` +
			strconv.FormatInt(now-1, 10) + `)`,
		`INSERT INTO audit_comments(task_id,marker_key,claimed_at) VALUES
			('t-old','` + mergeMarker + `',` + strconv.FormatInt(now, 10) + `)`,
		// Retired source rows: their identities already live in the outbox
		// and the journal, but the archive stays retained with full bodies.
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'review','review/run=1','` + f16LegacyBody + `',` + strconv.FormatInt(now-2, 10) + `)`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'merged','` + mergeMarker + `','` + f16MergedBody + `',` + strconv.FormatInt(now-1, 10) + `)`,
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'report','review/run=9','unknown milestone kind',` + strconv.FormatInt(now, 10) + `)`,
		// Valid identity retired with neither event nor claim: a stale
		// reconcile revision leaves no journal marker, so claim/event dedupe
		// alone would resurrect it on a reimport.
		`INSERT INTO audit_pending(task_id,repo,issue_number,kind,marker_key,body,created_at) VALUES
			('t-old','legacy/repo',7,'reconcile','reconcile/rev=7','stale reconcile retired without claim',` + strconv.FormatInt(now, 10) + `)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("seed draft v9: %v\n%s", err, stmt)
		}
	}
	if _, err := s.db.Exec("PRAGMA user_version = 9"); err != nil {
		t.Fatalf("set version: %v", err)
	}
	failed = false
	return mergeMarker
}

func TestMigrateDraftV9PreservesAuditStateAndAddsCIRepairRounds(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous-draft-v9.db")
	mergeMarker := seedDraftV9(t, path)

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate draft v9: %v", err)
	}
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema version = %d, %v; want %d", version, err, schemaVersion)
	}
	// The missing counter column was detected and added at zero while the
	// live design-trip streak was left untouched.
	task, err := db.Task(ctx, "t-old")
	if err != nil || task.CIRepairRounds != 0 || task.ConsecutiveDesignTrips != 2 {
		t.Fatalf("draft v9 counters after migration: %+v, %v", task, err)
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 1 {
		t.Fatalf("want one v9 pre-migration snapshot, got %v", snapshots)
	}

	// Every retained event survives verbatim and nothing is resurrected:
	// the completed-audit pre-probe skips the archive pass, so the stale
	// unclaimed reconcile row stays retired. The legacy-retired ref stays
	// metadata-only at version 0 and the runtime event keeps its decision,
	// evidence, and stored version 1 — a prior evidence schema that this
	// binary preserves byte-for-byte (claims/version/ordering/archive) but
	// renders metadata-only, never parsing its stored document.
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 2 {
		t.Fatalf("retained outbox after draft v9 migration: %+v, %v", events, err)
	}
	if events[0].Key != "review/run=1" || events[0].Kind != AuditReview || events[0].Round != 1 ||
		events[0].Decision != "" || events[0].Evidence != "" || events[0].Version != 0 {
		t.Fatalf("legacy-retired ref changed: %+v", events[0])
	}
	if events[1].Key != "review/run=3" || events[1].Decision != AuditApprove ||
		events[1].Evidence != `{"summary":"sanitized bounded evidence"}` || events[1].Version != 1 {
		t.Fatalf("runtime evidence event changed: %+v", events[1])
	}
	if dump := dumpTable(t, db, "audit_events"); strings.Contains(dump, f16Credential) {
		t.Fatalf("archive body fragment reached a retained event:\n%s", dump)
	}

	// The claim journal is intact and the retired archive row for the
	// claimed merge identity must not resurrect it.
	if err := db.Change(ctx, func(tx *Tx) error {
		attempted, err := tx.AuditAttempted("t-old", mergeMarker)
		if err != nil {
			return err
		}
		if !attempted {
			t.Fatal("draft v9 claim journal lost")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if archiveRows := dumpTable(t, db, "audit_pending"); !strings.Contains(archiveRows, f16Credential) {
		t.Fatalf("retired archive must stay retained with bodies:\n%s", archiveRows)
	}
	for i, want := range []string{"review/run=1", "review/run=3"} {
		event, ok, err := db.ClaimAuditEvent(ctx)
		if err != nil || !ok || event.Key != want {
			t.Fatalf("claim %d = %+v ok=%v, %v; want %s", i, event, ok, err, want)
		}
	}
	if _, ok, err := db.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("claimed merge identity resurrected from archive: ok=%v, %v", ok, err)
	}

	// The new counter is usable and everything survives a reopen that reruns
	// migrate() harmlessly.
	updated, err := db.UpdateTask(ctx, "t-old", task.State, func(task *Task) error {
		task.CIRepairRounds = 2
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if err := reopened.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	saved, err := reopened.Task(ctx, "t-old")
	if err != nil || saved.CIRepairRounds != 2 || saved.ConsecutiveDesignTrips != 2 ||
		saved.Revision != updated.Revision {
		t.Fatalf("counters lost across reopen: %+v, %v", saved, err)
	}
	if events, err = reopened.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("claimed events re-delivered after restart: %+v, %v", events, err)
	}
	if err := reopened.Change(ctx, func(tx *Tx) error {
		for _, key := range []string{"review/run=1", "review/run=3", mergeMarker} {
			attempted, err := tx.AuditAttempted("t-old", key)
			if err != nil {
				return err
			}
			if !attempted {
				t.Fatalf("journal lost identity %s across restart", key)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var archiveRows int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM audit_pending`).Scan(&archiveRows); err != nil {
		t.Fatal(err)
	} else if archiveRows != 4 {
		t.Fatalf("archive rows = %d, want 4", archiveRows)
	}
}

func TestMigrateUpstreamV9KeepsCountersAndAddsAuditOutbox(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upstream-v9.db")
	func() {
		s, err := open(path, false)
		if err != nil {
			t.Fatalf("open raw: %v", err)
		}
		defer s.db.Close()
		if _, err := s.db.Exec(baseSchema); err != nil {
			t.Fatalf("create v1 schema: %v", err)
		}
		for _, schema := range []string{migrationV2, migrationV3, migrationV4, migrationV5,
			migrationV6, migrationV7, migrationV8, migrationV9} {
			if _, err := s.db.Exec(schema); err != nil {
				t.Fatalf("apply migration: %v", err)
			}
		}
		// migrationV9 left the database at version 9; seed one task with the
		// review-state columns the rest of the fixture asserts on.
		now := ns(time.Now().UTC())
		if _, err := s.db.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at,
			review_rounds,reviewed_base_sha,pr_body) VALUES
			('t-old','legacy/repo#7','legacy/repo',7,'upstream v9','reviewing',` +
			strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `,1,'frozen-base','old body')`); err != nil {
			t.Fatalf("seed task: %v", err)
		}
		// Live counters written by the running upstream v9 daemon: both must
		// survive the v10 convergence byte-for-byte.
		if _, err := s.db.Exec(`UPDATE tasks SET consecutive_design_trips=3, ci_repair_rounds=1
			WHERE id='t-old'`); err != nil {
			t.Fatalf("seed counters: %v", err)
		}
	}()

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate upstream v9: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema version = %d, %v; want %d", version, err, schemaVersion)
	}
	// Both existing counter values are detected and preserved, not reset.
	task, err := db.Task(ctx, "t-old")
	if err != nil || task.CIRepairRounds != 1 || task.ConsecutiveDesignTrips != 3 ||
		task.ReviewRounds != 1 || task.PRBody != "old body" {
		t.Fatalf("upstream v9 counters after migration: %+v, %v", task, err)
	}
	var pending int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='audit_pending'`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("upstream lineage must not grow a legacy archive: %d (%v)", pending, err)
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 1 {
		t.Fatalf("want one v9 pre-migration snapshot, got %v", snapshots)
	}

	// The freshly created outbox and journal are usable immediately.
	evidence := `{"summary":"sanitized bounded evidence","paths":["pkg/x.go"]}`
	if err := db.EnqueueAuditEvent(ctx, AuditEvent{TaskID: "t-old", Key: "review/run=4", Kind: AuditReview,
		Round: 4, Decision: AuditApprove, Evidence: evidence, Version: AuditEventVersion}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	claimed, ok, err := db.ClaimAuditEvent(ctx)
	if err != nil || !ok || claimed.Key != "review/run=4" || claimed.Evidence != evidence {
		t.Fatalf("claim from fresh outbox: %+v ok=%v %v", claimed, ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if err := reopened.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	task, err = reopened.Task(ctx, "t-old")
	if err != nil || task.CIRepairRounds != 1 || task.ConsecutiveDesignTrips != 3 {
		t.Fatalf("counters did not survive reopen: %+v, %v", task, err)
	}
	if err := reopened.Change(ctx, func(tx *Tx) error {
		attempted, err := tx.AuditAttempted("t-old", "review/run=4")
		if err != nil {
			return err
		}
		if !attempted {
			t.Fatal("journal lost claimed identity across restart")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateV10ConvergeIsIdempotent(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "converge-twice.db")
	seedDraftV9(t, path)
	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate draft v9: %v", err)
	}
	defer db.Close()
	before := map[string]string{
		"audit_events":   dumpTable(t, db, "audit_events"),
		"audit_comments": dumpTable(t, db, "audit_comments"),
		"audit_pending":  dumpTable(t, db, "audit_pending"),
	}
	task, err := db.Task(ctx, "t-old")
	if err != nil || task.ConsecutiveDesignTrips != 2 || task.CIRepairRounds != 0 {
		t.Fatalf("counters before rerun: %+v, %v", task, err)
	}

	// Re-executing the full convergence in one transaction — the same way
	// migrate runs it — must be a no-op: the ensures keep tables, the
	// counter probes keep stored values, and the archive pass imports only
	// identities that are neither journaled nor already persisted.
	if err := db.Change(ctx, func(tx *Tx) error { return migrateV10(tx) }); err != nil {
		t.Fatalf("convergence rerun: %v", err)
	}
	task, err = db.Task(ctx, "t-old")
	if err != nil || task.ConsecutiveDesignTrips != 2 || task.CIRepairRounds != 0 {
		t.Fatalf("convergence rerun reset counters: %+v, %v", task, err)
	}
	for _, table := range []string{"audit_events", "audit_comments", "audit_pending"} {
		if after := dumpTable(t, db, table); after != before[table] {
			t.Fatalf("convergence rerun changed %s:\nbefore:\n%s\nafter:\n%s", table, before[table], after)
		}
	}
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("version after rerun = %d, %v; want %d", version, err, schemaVersion)
	}
}

func TestStartLoggedRunAndFinish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logged.db")
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	err = s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES ('t9','k9','org/repo',9,'x','running',?,?)`, ns(now), ns(now))
		if err != nil {
			return err
		}
		_, err = result.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatalf("seed task: %v", err)
	}

	logPath := filepath.Join(t.TempDir(), "runs", "t9", "lead.log")
	run, err := s.StartLoggedRun(ctx, Run{
		TaskID: "t9", Stage: "lead", Role: "lead", Backend: "claude", Model: "opus", Label: "lead-round-1",
	}, func(r *Run) error {
		r.LogPath = logPath
		return nil
	})
	if err != nil {
		t.Fatalf("StartLoggedRun: %v", err)
	}
	if run.ID == 0 || run.LogPath != logPath || run.Role != "lead" {
		t.Fatalf("prepared run wrong: %+v", run)
	}

	// run.started must be durably published with a bound run_id.
	events, _, _, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].Type != "run.started" || events[0].RunID == nil || *events[0].RunID != run.ID {
		t.Fatalf("run.started missing: %+v", events)
	}

	run.Status, run.SessionID = "finished", "s9"
	if err := s.FinishRun(ctx, run); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	events, _, _, err = s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events after finish: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Type == "run.finished" && e.RunID != nil && *e.RunID == run.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("run.finished not emitted: %+v", events)
	}
	fetched, err := s.Run(ctx, "t9", run.ID)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if fetched.Status != "finished" || fetched.SessionID != "s9" || fetched.Role != "lead" {
		t.Fatalf("fetched run wrong: %+v", fetched)
	}
	if _, err := s.Run(ctx, "other", run.ID); err != ErrNotFound {
		t.Fatalf("Run scoping: err=%v want ErrNotFound", err)
	}
}

func TestLegacyFinishRunEmitsNoEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seedV1(t, path)
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	runs, err := s.Runs(ctx, "t1", false)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	run := runs[0]
	run.Status = "finished"
	if err := s.FinishRun(ctx, run); err != nil {
		t.Fatalf("legacy FinishRun: %v", err)
	}
	events, _, _, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	for _, e := range events {
		if e.Type == "run.finished" {
			t.Fatalf("legacy run must not emit run.finished: %+v", e)
		}
	}
}

func TestStartLoggedRunRejectsCrossTaskLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "links.db")
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	err = s.Change(ctx, func(tx *Tx) error {
		for _, id := range []string{"ta", "tb"} {
			if _, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
				VALUES (?,'k'||?,'org/repo',1,'x','running',?,?)`, id, id, ns(now), ns(now)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	parent, err := s.StartLoggedRun(ctx, Run{TaskID: "ta", Stage: "lead", Role: "lead"}, nil)
	if err != nil {
		t.Fatalf("parent: %v", err)
	}
	if _, err := s.StartLoggedRun(ctx, Run{TaskID: "tb", Stage: "worker", Role: "worker", ParentRunID: &parent.ID}, nil); err != ErrConflict {
		t.Fatalf("cross-task parent: err=%v want ErrConflict", err)
	}
	if _, err := s.StartLoggedRun(ctx, Run{TaskID: "tb", Stage: "worker", Role: "worker", ResumedFrom: &parent.ID}, nil); err != ErrConflict {
		t.Fatalf("cross-task resumed-from: err=%v want ErrConflict", err)
	}
}

func TestRunEventAppendsScoped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runevent.db")
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := s.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES ('tz','kz','org/repo',7,'x','running',?,?)`, ns(now), ns(now)); err != nil {
			return err
		}
		if err := tx.RunEvent("run.progress", "tz", 42, map[string]string{"step": "compile"}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("RunEvent: %v", err)
	}
	if err := s.AppendRunEvent(ctx, "run.progress", "tz", 42, map[string]string{"step": "test"}); err != nil {
		t.Fatalf("AppendRunEvent: %v", err)
	}
	events, _, _, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	for _, e := range events {
		if e.Type != "run.progress" || e.RunID == nil || *e.RunID != 42 || e.TaskID != "tz" {
			t.Fatalf("run event wrong: %+v", e)
		}
	}
}

// TestLeadEditColumnMigrationPreservesLegacyRows strips the two additive
// issue #420 columns and rewinds to version 25: the guarded migration must
// restore both columns with empty defaults and keep the journaled legacy
// row (and its exact-match contract) intact.
func TestLeadEditColumnMigrationPreservesLegacyRows(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	task := seedLeadMailboxTask(t, db, "fixture/migration")
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.PutLeadGitHubEdits(LeadGitHubPlan{
			TaskID: task.ID, AttentionID: 1, Repo: "fixture/migration", IssueNumber: task.IssueNumber,
			Edits: []LeadGitHubEdit{{Field: LeadEditIssueBody, Expected: "old body", Desired: "new body"}},
		})
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.db.Exec(`ALTER TABLE lead_github_edits DROP COLUMN baseline_proof;
		ALTER TABLE lead_github_edits DROP COLUMN resolved_target_digest;
		PRAGMA user_version=25;`); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		rows, err := tx.LeadGitHubEdits(task.ID)
		if err != nil || len(rows) != 1 {
			return err
		}
		row := rows[0]
		if row.Field != LeadEditIssueBody || row.Expected != "old body" || row.Desired != "new body" ||
			row.State != "pending" || row.BaselineProof != "" || row.ResolvedTargetDigest != "" {
			t.Fatalf("migrated legacy row = %+v", row)
		}
		// The legacy row keeps its exact-match contract: re-persisting the
		// same plan without proofs stays idempotent.
		return tx.PutLeadGitHubEdits(LeadGitHubPlan{
			TaskID: task.ID, AttentionID: 1, Repo: "fixture/migration", IssueNumber: task.IssueNumber,
			Edits: []LeadGitHubEdit{{Field: LeadEditIssueBody, Expected: "old body", Desired: "new body"}},
		})
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExternalMergeMigrationPreservesLegacyMergedTask(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		// Keep only v14 structures before opening with the new binary.
		_, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,pr_number,reviewed_sha,created_at,updated_at)
			VALUES('legacy','fixture/migration#1','fixture/migration',1,'legacy delivery','merged',17,'old-reviewed',1,1);
			ALTER TABLE tasks DROP COLUMN reviewer_verification_json;
			ALTER TABLE tasks DROP COLUMN external_merge_json;
			DROP TABLE lead_public_replies;
			DROP TABLE github_task_comment_receipts;
			ALTER TABLE lead_github_edits DROP COLUMN authorization_turn_id;
			ALTER TABLE lead_github_edits DROP COLUMN repo;
			DROP TABLE attention_comment_receipts;
			DROP TABLE lead_turn_inputs;
			DROP TABLE lead_decisions;
			PRAGMA user_version=14;`)
		return err
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(ctx, "legacy")
	if err != nil || task.ExternalMerge != nil || task.ReviewerVerification != nil || task.State != Merged || task.PRNumber != 17 || task.ReviewedSHA != "old-reviewed" {
		t.Fatalf("migrated legacy task=%+v, error=%v", task, err)
	}
	tasks, err := db.ExternalMergeCandidates(ctx)
	if err != nil || len(tasks) != 0 {
		t.Fatalf("legacy terminal candidates=%+v, error=%v", tasks, err)
	}
}

// TestMergeColumnsMigrationFromDevV17 starts with the dev v17 schema:
// the Lead reply tables already exist and tasks lack both merge columns, so
// the guarded v18/v19 migrations must add empty columns without disturbing
// the task, its persisted Lead public reply, or later populated values.
func TestMergeColumnsMigrationFromDevV17(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	task := seedLeadMailboxTask(t, db, "fixture/migration")
	var replyTurn int64
	if err := db.Change(ctx, func(tx *Tx) error {
		turn, err := acceptFixtureReply(tx, task.ID, "Verbatim public reply")
		if err != nil {
			return err
		}
		replyTurn = turn
		// Strip only the merge columns: a dev v17 database predates both.
		_, err = tx.Exec(`ALTER TABLE tasks DROP COLUMN external_merge_json;
			ALTER TABLE tasks DROP COLUMN reviewer_verification_json;
			PRAGMA user_version=17;`)
		return err
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		_ = db.Close()
		t.Fatalf("migrated version=%d (%v)", version, err)
	}
	migrated, err := db.Task(ctx, task.ID)
	if err != nil || migrated.ID != task.ID || migrated.State != Reviewing ||
		migrated.ExternalMerge != nil || migrated.ReviewerVerification != nil {
		_ = db.Close()
		t.Fatalf("migrated v17 task=%+v, error=%v", migrated, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		replies, err := tx.AcceptedLeadReplies(task.ID)
		if err != nil || len(replies) != 1 || replies[0].TurnID != replyTurn ||
			replies[0].TaskID != task.ID || replies[0].Status != "answer" || replies[0].Text != "Verbatim public reply" {
			t.Fatalf("migrated v17 replies=%+v turn=%d (%v)", replies, replyTurn, err)
		}
		return nil
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	binding := ReviewBinding{PRNumber: 17, CandidateSHA: "new-head", BaseSHA: "frozen-base", BaseBranch: "dev", IssueDigest: "issue-digest"}
	if _, err := db.UpdateTask(ctx, task.ID, Reviewing, func(row *Task) error {
		row.ExternalMerge = &ExternalMerge{Source: ExternalMergeSource, CandidateSHA: "new-head", AcceptanceEvidence: MergeEvidenceUnknown, Requirements: []review.RequirementStatus{}}
		row.ReviewerVerification = &ReviewerVerification{
			ReviewVerification: ReviewVerification{ReviewBinding: binding, Requirements: []review.RequirementStatus{}},
			PRDigest:           "pr-digest",
		}
		return nil
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	// Rewind to the same boundary so the guarded v18/v19 column migrations
	// run again as explicit no-ops over the populated row.
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("PRAGMA user_version=17")
		return err
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err = db.Task(ctx, task.ID)
	got := task.ReviewerVerification
	if err != nil || task.ExternalMerge == nil || task.ExternalMerge.Source != ExternalMergeSource ||
		task.ExternalMerge.CandidateSHA != "new-head" || task.ExternalMerge.AcceptanceEvidence != MergeEvidenceUnknown ||
		got == nil || got.ReviewBinding != binding || got.PRDigest != "pr-digest" ||
		got.Requirements == nil || len(got.Requirements) != 0 {
		t.Fatalf("guarded no-op upgrade kept task=%+v verification=%+v, error=%v", task, got, err)
	}
}

// TestMigrateV25KeepsExistingExecutionColumns covers the rewound lineage case:
// a database stamped v24 that already carries the execution clocks must open
// without a duplicate-column error and keep its stamps.
func TestMigrateV25KeepsExistingExecutionColumns(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	seedTasks(t, db, "fixture/v25", Running)
	tasks, _, err := db.Tasks(ctx, Filter{State: Running})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("running fixture: %+v (%v)", tasks, err)
	}
	task := tasks[0]
	lead := Actor{ID: LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "pi"}
	turn := ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "initial"}
	startedAt := time.Now().UTC().Truncate(time.Millisecond)
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		return tx.RecordActorTurnExecution(task.ID, lead.ID, turn.ID, startedAt, startedAt.Add(time.Minute))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("PRAGMA user_version=24")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatalf("rewound v24 reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	var version int
	if err := reopened.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema version = %d (%v), want %d", version, err, schemaVersion)
	}
	turns, err := reopened.ActorTurns(ctx, task.ID, lead.ID)
	if err != nil || len(turns) != 1 || !turns[0].ExecutionStartedAt.Equal(startedAt) {
		t.Fatalf("existing execution stamp after migration: %+v (%v)", turns, err)
	}
	// A genuine v24 database without the clock columns gains them zeroed and
	// keeps its existing run.
	if err := reopened.Change(ctx, func(tx *Tx) error {
		for _, column := range []string{"queue_started_at", "execution_started_at", "execution_deadline"} {
			if _, err := tx.Exec("ALTER TABLE actor_turns DROP COLUMN " + column); err != nil {
				return err
			}
		}
		_, err := tx.Exec("PRAGMA user_version=24")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	v24, err := Open(path, 100)
	if err != nil {
		t.Fatalf("v24 reopen: %v", err)
	}
	defer func() { _ = v24.Close() }()
	turns, err = v24.ActorTurns(ctx, task.ID, lead.ID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("v24 run retained: %+v (%v)", turns, err)
	}
	if got := turns[0]; !got.QueueStartedAt.IsZero() || !got.ExecutionStartedAt.IsZero() || !got.ExecutionDeadline.IsZero() {
		t.Fatalf("v24 migration clocks = queue %s execution %s deadline %s", got.QueueStartedAt,
			got.ExecutionStartedAt, got.ExecutionDeadline)
	}
}

func TestMigrateBoardPostsFromV26KeepsExistingPosts(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	// Build the full terminal schema first, then rewind to the shape a real
	// upstream v26 database has: base tables through v25 (the issue-420
	// journal columns not yet applied) plus the upstream board table without
	// the author label.
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	legacy, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`DROP TABLE board_posts;
			ALTER TABLE lead_github_edits DROP COLUMN baseline_proof;
			ALTER TABLE lead_github_edits DROP COLUMN resolved_target_digest;
			PRAGMA user_version=25;`); err != nil {
			return err
		}
		// Re-apply the upstream v26 step so the fixture matches the real
		// upstream v26 lineage: board_posts without author_label.
		if err := migrateV26(tx); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO board_posts(body,repo,issue,task_id,author_role,author_id,published_at)
			VALUES ('legacy body','acme/widget',7,'t-1','worker','w-legacy',1234)`)
		return err
	}); err != nil {
		legacy.Close()
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	var label string
	if err := db.db.QueryRowContext(ctx, `SELECT author_label FROM board_posts WHERE id=1`).Scan(&label); err != nil {
		t.Fatalf("read migrated author_label: %v", err)
	}
	if label != "" {
		t.Fatalf("legacy label = %q, want empty", label)
	}
	posts, err := db.BoardPosts(ctx, BoardQuery{Repo: "acme/widget", Limit: 10})
	if err != nil || len(posts) != 1 {
		t.Fatalf("read migrated posts = %+v, error = %v", posts, err)
	}
	post := posts[0]
	if post.ID != 1 || post.Body != "legacy body" || post.Repo != "acme/widget" || post.Issue != 7 ||
		post.TaskID != "t-1" || post.AuthorRole != "worker" || post.AuthorID != "w-legacy" || post.PublishedAt.UnixNano() != 1234 {
		t.Fatalf("migrated post changed: %+v", post)
	}
}

// TestMigrateIssue420V26ConvergesBoardAndKeepsJournal covers the previously
// published issue-420 v26 candidate lineage: the Lead GitHub metadata journal
// already carries the baseline proof and resolved target digest columns, but
// the upstream board migrations never ran, so board_posts is missing while
// the schema is stamped at version 26. Reopening must converge the board
// table onto the upstream shape, stamp the terminal version, and keep every
// journaled value intact.
func TestMigrateIssue420V26ConvergesBoardAndKeepsJournal(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	task := seedLeadMailboxTask(t, db, "fixture/migration")
	const baselineProof = "sha256-proof-4f3a"
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.PutLeadGitHubEdits(LeadGitHubPlan{
			TaskID: task.ID, AttentionID: 1, Repo: "fixture/migration", IssueNumber: task.IssueNumber,
			Edits: []LeadGitHubEdit{{Field: LeadEditIssueBody, Expected: "old body", Desired: "new body", BaselineProof: baselineProof}},
		})
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.db.Exec(`DROP TABLE board_posts;
		PRAGMA user_version=26;`); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatalf("reopen issue-420 v26 candidate database: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	var hasLabel bool
	if err := db.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pragma_table_info('board_posts') WHERE name='author_label'
	)`).Scan(&hasLabel); err != nil {
		t.Fatal(err)
	}
	if !hasLabel {
		t.Fatalf("converged schema misses board_posts.author_label at version %d", version)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		rows, err := tx.LeadGitHubEdits(task.ID)
		if err != nil || len(rows) != 1 {
			return err
		}
		row := rows[0]
		if row.Field != LeadEditIssueBody || row.Expected != "old body" || row.Desired != "new body" ||
			row.State != "pending" || row.BaselineProof != baselineProof || row.ResolvedTargetDigest != "" {
			t.Fatalf("migrated journal row = %+v", row)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestMigrateUpstreamV27PreservesAuthorLabels covers the upstream v27
// lineage: board_posts already carries author label snapshots while the
// issue-420 journal columns are still unapplied. The converge to the
// terminal schema must keep the labels and rows untouched and apply the
// journal columns idempotently.
func TestMigrateUpstreamV27PreservesAuthorLabels(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	legacy, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`DROP TABLE board_posts;
			ALTER TABLE lead_github_edits DROP COLUMN baseline_proof;
			ALTER TABLE lead_github_edits DROP COLUMN resolved_target_digest;
			PRAGMA user_version=25;`); err != nil {
			return err
		}
		// Rebuild the real upstream v27 shape: board_posts with the author
		// label, journal columns absent, schema stamped at 27.
		if err := migrateV26(tx); err != nil {
			return err
		}
		if err := migrateV27(tx); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO board_posts(body,repo,issue,task_id,author_role,author_id,author_label,published_at)
			VALUES ('labeled body','acme/widget',9,'t-2','worker','w-legacy','Worker One',5678)`)
		return err
	}); err != nil {
		legacy.Close()
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	var label string
	if err := db.db.QueryRowContext(ctx, `SELECT author_label FROM board_posts WHERE id=1`).Scan(&label); err != nil {
		t.Fatalf("read migrated author_label: %v", err)
	}
	if label != "Worker One" {
		t.Fatalf("migrated label = %q, want %q", label, "Worker One")
	}
	posts, err := db.BoardPosts(ctx, BoardQuery{Repo: "acme/widget", Limit: 10})
	if err != nil || len(posts) != 1 {
		t.Fatalf("read migrated posts = %+v, error = %v", posts, err)
	}
	post := posts[0]
	if post.ID != 1 || post.Body != "labeled body" || post.AuthorLabel != "Worker One" ||
		post.TaskID != "t-2" || post.AuthorID != "w-legacy" || post.PublishedAt.UnixNano() != 5678 {
		t.Fatalf("migrated post changed: %+v", post)
	}
}

// The durable audit redelivery substrate (issue #454, now v32 behind dev's
// v29/v30 and the v31 wait substrate) migrates additively: legacy journal
// claims carry no payload anywhere, so the migration deliberately fabricates
// no attempt rows for them — they stay terminal tombstones through the
// journal gate alone, and an old missing payload is never re-attempted. A
// pending legacy queue row still delivers, and its claim opens attempt rows
// on the migrated database.
func TestMigrateV32PreservesLegacyClaimsAsTerminalTombstones(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-audit-attempts.sqlite")

	// Shape a real v31 database: migrate a fresh store, seed the legacy
	// claim and pending queue row, drop the v32 substrate and rewind the
	// version stamp (dev's v29/v30 and the v31 wait substrate stay in
	// place).
	legacyClaimed, legacyPending := func() (claimedKey, pendingKey string) {
		db, err := Open(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *Tx) error {
			now := ns(time.Now().UTC())
			if _, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
				VALUES ('t-v30','org/legacy#9','org/legacy',9,'audit migration','reviewing',?,?)`, now, now); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO audit_comments (task_id, marker_key, claimed_at)
				VALUES ('t-v30', 'review/run=7', 23)`); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO audit_comments (task_id, marker_key, claimed_at)
				VALUES ('t-v30', 'merge/pr=3:head=` + auditFixtureSHA + `', 24)`); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO audit_events
				(task_id,marker_key,kind,round,version,created_at)
				VALUES ('t-v30','review/run=8','review',8,0,25)`); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		raw, err := open(path, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, ddl := range []string{
			`DROP TABLE audit_attempts`,
			`PRAGMA user_version = 31`,
		} {
			if _, err := raw.db.Exec(ddl); err != nil {
				t.Fatalf("shape v31: %v", err)
			}
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		return "review/run=7", "review/run=8"
	}()

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate legacy database: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("migrated version = %d, %v; want %d", version, err, schemaVersion)
	}

	// No attempt rows were fabricated for the legacy claims: the migration
	// stays additive and the old missing payloads stay unattempted.
	attempts, err := db.DueAuditAttempts(ctx, time.Now().UTC(), 100)
	if err != nil || len(attempts) != 0 {
		t.Fatalf("legacy claims grew attempt rows: %+v, %v", attempts, err)
	}
	// The legacy claimed identities stay terminal tombstones: enqueueing
	// them is silently skipped forever.
	if err := db.Change(ctx, func(tx *Tx) error {
		attempted, err := tx.AuditAttempted("t-v30", legacyClaimed)
		if err != nil || !attempted {
			t.Fatalf("legacy claim lost its journal entry: %v %v", attempted, err)
		}
		return tx.EnqueueAuditEvent(AuditEvent{TaskID: "t-v30", Key: legacyClaimed, Kind: AuditReview, Round: 7})
	}); err != nil {
		t.Fatal(err)
	}

	// The pending legacy queue row is untouched and still delivers; its
	// claim opens durable attempt rows on the migrated database.
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 1 || events[0].Key != legacyPending {
		t.Fatalf("pending legacy row disturbed: %+v, %v", events, err)
	}
	now := time.Now().UTC()
	if err := db.Change(ctx, func(tx *Tx) error {
		claimed, ok, err := tx.ClaimAuditMarker()
		if err != nil || !ok || claimed.Key != legacyPending {
			t.Fatalf("claim pending legacy row: %+v ok=%v %v", claimed, ok, err)
		}
		return tx.OpenAuditAttempts(claimed, []string{AuditStageComment}, now)
	}); err != nil {
		t.Fatal(err)
	}
	attempts, err = db.DueAuditAttempts(ctx, now, 100)
	if err != nil || len(attempts) != 1 || attempts[0].Key != legacyPending || attempts[0].Stage != AuditStageComment {
		t.Fatalf("post-migration claim did not open attempt rows: %+v, %v", attempts, err)
	}

	// Reopening stays stable at the migrated version with the rows intact.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	attempts, err = db.DueAuditAttempts(ctx, time.Now().UTC(), 100)
	if err != nil || len(attempts) != 1 || attempts[0].Key != legacyPending {
		t.Fatalf("reopen disturbed attempt rows: %+v, %v", attempts, err)
	}
}

// Dev's shipped v29/v30 boundaries (#464 board read history, #466 Worker
// identity/history) keep their persisted records across the #454 v31/v32
// upgrade: a board read journaled at v30 (with its post links) and a Worker
// identity record survive the wait and audit substrate installation
// unchanged, and reopening stays stable at the migrated version.
func TestMigrateV31V32PreserveDevV30BoardReadsAndWorkerIdentities(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dev-v30-upgrade.sqlite")

	// Shape a real dev v30 database: migrate a fresh store, persist a
	// board read and a Worker identity record, drop the v31/v32 substrate
	// and rewind the version stamp.
	func() {
		db, err := Open(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		now := ns(time.Now().UTC())
		if err := db.Change(ctx, func(tx *Tx) error {
			if _, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
				VALUES ('t-v30dev','org/legacy#4','org/legacy',4,'dev v30 upgrade','reviewing',?,?)`, now, now); err != nil {
				return err
			}
			if err := tx.CreateActor(&Actor{ID: "w-legacy", TaskID: "t-v30dev", Role: "worker", Label: "fixture", WorkerIdentity: "W-454"}); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO worker_profiles(identity,name,intro) VALUES ('W-454','Fixture Worker','cautious closer')`); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO board_posts(body,repo,issue,task_id,author_role,author_id,author_label,published_at)
				VALUES ('v30 body','acme/widget',7,'t-v30dev','worker','w-legacy','Worker One',1234)`); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.InsertBoardRead(ctx, BoardRead{
			ReadAt:      time.Unix(1719000400, 0).UTC(),
			ReaderRole:  "lead",
			ReaderID:    "lead-9",
			ReaderLabel: "lead",
			TaskID:      "t-v30dev",
			Repo:        "acme/widget",
			Issue:       7,
			TargetRepo:  "acme/widget",
			TargetIssue: 7,
			Query:       "fixture",
			PostIDs:     []int64{1},
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		raw, err := open(path, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, ddl := range []string{
			`ALTER TABLE tasks DROP COLUMN external_wait_json`,
			`ALTER TABLE tasks DROP COLUMN wait_episode_json`,
			`ALTER TABLE tasks DROP COLUMN wait_next_attempt_at`,
			`DROP TABLE wait_cause_groups`,
			`DROP TABLE audit_attempts`,
			`PRAGMA user_version = 30`,
		} {
			if _, err := raw.db.Exec(ddl); err != nil {
				t.Fatalf("shape dev v30: %v", err)
			}
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
	}()

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate dev v30 database: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("migrated version = %d, %v; want %d", version, err, schemaVersion)
	}

	// The v30 board read survives with its post link intact.
	var (
		readAt     int64
		readerRole string
		readerID   string
		query      string
		postLinks  int
	)
	if err := db.db.QueryRowContext(ctx, `SELECT read_at,reader_role,reader_id,query,
		(SELECT count(*) FROM board_read_posts WHERE read_id=board_reads.id) FROM board_reads`).Scan(&readAt, &readerRole, &readerID, &query, &postLinks); err != nil {
		t.Fatalf("read migrated board read: %v", err)
	}
	if readAt != time.Unix(1719000400, 0).UTC().UnixNano() || readerRole != "lead" || readerID != "lead-9" || query != "fixture" || postLinks != 1 {
		t.Fatalf("migrated board read changed: %d %q %q %q links=%d", readAt, readerRole, readerID, query, postLinks)
	}

	// The v30 Worker identity record survives the upgrade unchanged.
	actor, err := db.Actor(ctx, "t-v30dev", "w-legacy")
	if err != nil || actor.WorkerIdentity != "W-454" || actor.Label != "fixture" {
		t.Fatalf("migrated worker identity: %+v %v", actor, err)
	}
	var name, intro string
	if err := db.db.QueryRowContext(ctx, `SELECT name,intro FROM worker_profiles WHERE identity='W-454'`).Scan(&name, &intro); err != nil || name != "Fixture Worker" || intro != "cautious closer" {
		t.Fatalf("migrated worker profile: %q %q %v", name, intro, err)
	}

	// Reopening stays stable at the migrated version with the rows intact.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	actor, err = db.Actor(ctx, "t-v30dev", "w-legacy")
	if err != nil || actor.WorkerIdentity != "W-454" {
		t.Fatalf("reopened worker identity: %+v %v", actor, err)
	}
}
