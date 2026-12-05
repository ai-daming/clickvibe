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
