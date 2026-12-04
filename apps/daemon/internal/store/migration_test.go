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
	if version != 7 {
		t.Fatalf("schema version = %d, want 7", version)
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
	if version != 7 {
		t.Fatalf("fresh schema version = %d, want 7", version)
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
	if version != 7 {
		t.Fatalf("schema version = %d, want 7", version)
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

// seedV4 replays the v1..v4 migrations on a raw database and inserts legacy
// rows, bypassing migrate() so Open performs the v5 migration on real data.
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

// TestAuditJournalClaimsOnceAcrossReopen verifies the migration adds the
// internal audit journal and that claims dedupe durably: the winner returns
// true exactly once per (task, key), a foreign task ID fails the foreign-key
// claim (no retry, no state change), and the claim survives reopen so an
// uncertain POST outcome is never re-attempted by a restarted daemon.
func TestAuditJournalClaimsOnceAcrossReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "audit-journal.db")
	first, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	seedTasks(t, first, "example/repo", Queued)
	tasks, _, err := first.Tasks(ctx, Filter{})
	if err != nil || len(tasks) != 2 {
		first.Close()
		t.Fatalf("seed: %v, %v", tasks, err)
	}
	taskID := tasks[0].ID

	if claimed, err := first.ClaimAuditMarker(ctx, taskID, "review/run=7"); err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	if claimed, err := first.ClaimAuditMarker(ctx, taskID, "review/run=7"); err != nil || claimed {
		t.Fatalf("duplicate claim must lose: claimed=%v err=%v", claimed, err)
	}
	if claimed, err := first.ClaimAuditMarker(ctx, taskID, "review/run=8"); err != nil || !claimed {
		t.Fatalf("distinct milestone key claims independently: claimed=%v err=%v", claimed, err)
	}
	if _, err := first.ClaimAuditMarker(ctx, "t-unknown", "review/run=7"); err == nil {
		t.Fatalf("claim on unknown task must fail the foreign key")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: claimed milestones stay claimed across restarts.
	second, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for _, key := range []string{"review/run=7", "review/run=8"} {
		if claimed, err := second.ClaimAuditMarker(ctx, taskID, key); err != nil || claimed {
			t.Fatalf("claim %s survived reopen: claimed=%v err=%v", key, claimed, err)
		}
	}
}

// TestAuditPendingDeliveryEnqueueDedupesAndClaimsAtomically covers the
// durable pending-delivery queue: enqueue dedupes against both the attempt
// journal and earlier pending rows before any POST, the FIFO scan never
// claims, the claim transition retires the row in the same transaction, a
// lost claim still retires the stale row, and an unknown task fails the
// foreign key instead of being swallowed.
func TestAuditPendingDeliveryEnqueueDedupesAndClaimsAtomically(t *testing.T) {
	ctx := t.Context()
	db, err := Open(filepath.Join(t.TempDir(), "audit-pending.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seedTasks(t, db, "example/repo", Queued)
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil || len(tasks) != 2 {
		t.Fatalf("seed: %v, %v", tasks, err)
	}
	task := tasks[0]

	delivery := AuditDelivery{TaskID: task.ID, Repo: task.Repo, IssueNumber: task.IssueNumber,
		Kind: "review", MarkerKey: "review/run=5", Body: "final sanitized body"}
	id, inserted, err := db.EnqueueAuditDelivery(ctx, delivery)
	if err != nil || !inserted || id == 0 {
		t.Fatalf("first enqueue: id=%d inserted=%v err=%v", id, inserted, err)
	}
	// Same milestone key: pending dedupe must skip, never enqueue twice.
	if _, inserted, err = db.EnqueueAuditDelivery(ctx, delivery); err != nil || inserted {
		t.Fatalf("duplicate pending enqueue must skip: inserted=%v err=%v", inserted, err)
	}
	// A milestone already attempted (journal claim) never enqueues again.
	if claimed, err := db.ClaimAuditMarker(ctx, task.ID, "review/run=6"); err != nil || !claimed {
		t.Fatalf("journal claim: %v %v", claimed, err)
	}
	attempted := delivery
	attempted.MarkerKey = "review/run=6"
	if _, inserted, err = db.EnqueueAuditDelivery(ctx, attempted); err != nil || inserted {
		t.Fatalf("attempted milestone must not enqueue: inserted=%v err=%v", inserted, err)
	}
	// Unknown task identity fails the foreign key instead of being skipped.
	if _, _, err = db.EnqueueAuditDelivery(ctx, AuditDelivery{TaskID: "t-unknown",
		Repo: "example/repo", IssueNumber: 1, Kind: "review", MarkerKey: "review/run=9", Body: "x"}); err == nil {
		t.Fatal("enqueue on unknown task must fail the foreign key")
	}

	// FIFO scan returns rows in insertion order without claiming them.
	second := delivery
	second.MarkerKey = "review/run=7"
	if _, inserted, err = db.EnqueueAuditDelivery(ctx, second); err != nil || !inserted {
		t.Fatalf("second enqueue: %v %v", inserted, err)
	}
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending scan: %d rows, %v", len(pending), err)
	}
	if pending[0].MarkerKey != "review/run=5" || pending[1].MarkerKey != "review/run=7" {
		t.Fatalf("pending scan is not FIFO: %q, %q", pending[0].MarkerKey, pending[1].MarkerKey)
	}
	if pending[0].ID != id || pending[0].Body != "final sanitized body" || pending[0].TaskID != task.ID {
		t.Fatalf("pending row lost routing evidence or body: %+v", pending[0])
	}

	// Claim transitions pending→claimed atomically: row retired, journal
	// claimed, milestone returned for the one POST.
	claimedDelivery, claimed, err := db.ClaimAuditDelivery(ctx, id)
	if err != nil || !claimed || claimedDelivery.MarkerKey != "review/run=5" {
		t.Fatalf("claim: claimed=%v delivery=%+v err=%v", claimed, claimedDelivery, err)
	}
	if claimedJournal, err := db.AuditMarkerClaimed(ctx, task.ID, "review/run=5"); err != nil || !claimedJournal {
		t.Fatalf("claim did not record the shared journal row: %v %v", claimedJournal, err)
	}
	// The claim is once-only: a second claim of the same id finds no row, and
	// the journal keeps the milestone from ever being re-claimed.
	if _, claimedAgain, err := db.ClaimAuditDelivery(ctx, id); err != nil || claimedAgain {
		t.Fatalf("second claim must find no row: claimed=%v err=%v", claimedAgain, err)
	}
	if claimed, err = db.ClaimAuditMarker(ctx, task.ID, "review/run=5"); err != nil || claimed {
		t.Fatalf("journal claim must stay: claimed=%v err=%v", claimed, err)
	}

	// A stale pending row whose journal claim already exists (an uncertain
	// earlier attempt) retires without re-claiming or POSTing.
	stale := AuditDelivery{TaskID: task.ID, Repo: task.Repo, IssueNumber: task.IssueNumber,
		Kind: "review", MarkerKey: "review/run=6", Body: "stale"}
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`INSERT INTO audit_pending(task_id, repo, issue_number, kind, marker_key, body, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, stale.TaskID, stale.Repo, stale.IssueNumber, stale.Kind,
			stale.MarkerKey, stale.Body, ns(time.Now().UTC()))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stalePending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(stalePending) != 2 || stalePending[1].MarkerKey != "review/run=6" {
		t.Fatalf("stale seed: %+v, %v", stalePending, err)
	}
	if _, claimed, err = db.ClaimAuditDelivery(ctx, stalePending[1].ID); err != nil || claimed {
		t.Fatalf("stale row must retire with a lost claim: claimed=%v err=%v", claimed, err)
	}
	if remaining, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(remaining) != 1 {
		t.Fatalf("stale row was not retired: %d rows, %v", len(remaining), err)
	}

	// Retire removes an unroutable row without recording any attempt.
	last, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(last) != 1 {
		t.Fatalf("last row: %d, %v", len(last), err)
	}
	if retired, err := db.RetireAuditDelivery(ctx, last[0].ID); err != nil || !retired {
		t.Fatalf("retire: %v %v", retired, err)
	}
	if claimedJournal, err := db.AuditMarkerClaimed(ctx, task.ID, "review/run=7"); err != nil || claimedJournal {
		t.Fatalf("retire must not claim the journal: %v %v", claimedJournal, err)
	}
	if remaining, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(remaining) != 0 {
		t.Fatalf("drained queue: %d rows, %v", len(remaining), err)
	}
}

// TestAuditPendingDeliverySurvivesReopen pins the recovery contract: pending
// rows are durable across a daemon restart, keep their FIFO order, and are
// delivered (claimed and retired) exactly once by the restarted process.
func TestAuditPendingDeliverySurvivesReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "audit-reopen.db")
	first, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	seedTasks(t, first, "example/repo", Queued)
	tasks, _, err := first.Tasks(ctx, Filter{})
	if err != nil || len(tasks) != 2 {
		first.Close()
		t.Fatalf("seed: %v, %v", tasks, err)
	}
	task := tasks[0]
	for _, key := range []string{"review/run=1", "merge/pr=2:head=a"} {
		if _, inserted, err := first.EnqueueAuditDelivery(ctx, AuditDelivery{TaskID: task.ID,
			Repo: task.Repo, IssueNumber: task.IssueNumber, Kind: "review",
			MarkerKey: key, Body: "body " + key}); err != nil || !inserted {
			first.Close()
			t.Fatalf("enqueue %s: inserted=%v err=%v", key, inserted, err)
		}
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	pending, err := second.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 2 || pending[0].MarkerKey != "review/run=1" {
		t.Fatalf("pending rows did not survive reopen in order: %+v, %v", pending, err)
	}
	delivered, claimed, err := second.ClaimAuditDelivery(ctx, pending[0].ID)
	if err != nil || !claimed || delivered.Body != "body review/run=1" {
		t.Fatalf("restarted claim: claimed=%v delivery=%+v err=%v", claimed, delivered, err)
	}
	remaining, err := second.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(remaining) != 1 || remaining[0].MarkerKey != "merge/pr=2:head=a" {
		t.Fatalf("remaining pending after restart delivery: %+v, %v", remaining, err)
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
