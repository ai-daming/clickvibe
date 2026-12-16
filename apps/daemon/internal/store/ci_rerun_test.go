package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func openTestStoreAt(t *testing.T, path string, retention int) *Store {
	t.Helper()
	db, err := Open(path, retention)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// seedCIRerunTask creates one queued task with a distinctive counter state
// and returns it.
func seedCIRerunTask(t *testing.T, db *Store) Task {
	t.Helper()
	seedTasks(t, db, "test/project", Queued)
	ctx := context.Background()
	tasks, _, err := db.Tasks(ctx, Filter{Repo: "test/project", State: Queued})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Fatalf("seeded %d queued tasks, want 2", len(tasks))
	}
	for _, task := range tasks {
		if task.IssueNumber != 2 {
			continue
		}
		updated, err := db.UpdateTask(ctx, task.ID, Queued, func(task *Task) error {
			task.CIRepairRounds = 2
			task.ReviewRounds = 1
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
	t.Fatal("seeded task #2 not found")
	return Task{}
}

// TestMigrateV39LegacyRowsReadEmpty verifies the legacy-safe migration: a
// pre-#517 database (the column dropped, user_version = 38) reopens with the
// column added in place, existing counters and control payloads preserved,
// and every legacy row reading an empty journal.
func TestMigrateV39LegacyRowsReadEmpty(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/legacy-v38.db"
	seed := openTestStoreAt(t, path, 100)
	seeded := seedCIRerunTask(t, seed)
	if _, err := seed.db.Exec(`ALTER TABLE tasks DROP COLUMN ci_rerun_json; PRAGMA user_version = 38;`); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate v39: %v", err)
	}
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("migrated version = %d (%v), want %d", version, err, schemaVersion)
	}
	var column bool
	if err := db.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('tasks')
		WHERE name='ci_rerun_json')`).Scan(&column); err != nil || !column {
		t.Fatalf("migrated column missing: %v", err)
	}
	task, err := db.Task(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.CIRerunJSON != "" {
		t.Fatalf("legacy row reads journal %q, want empty", task.CIRerunJSON)
	}
	if task.CIRepairRounds != 2 || task.ReviewRounds != 1 || task.State != Queued {
		t.Fatalf("migration changed existing fields: %+v", task)
	}
	// The migrated row saves again through the ordinary path.
	if _, err := db.UpdateTask(ctx, task.ID, Queued, func(task *Task) error {
		task.CIRerunJSON = `{"attempt":1}`
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if task, err = db.Task(ctx, seeded.ID); err != nil || task.CIRerunJSON != `{"attempt":1}` {
		t.Fatalf("journal not writable after the migration: %q (%v)", task.CIRerunJSON, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCIRerunJournalSurvivesSaveReopenAndReviewingClaim verifies the journal
// round-trips through the ordinary load/save paths, survives a daemon
// reopen, a queued->reviewing claim and a durable park back to queued for
// the same delivery, and never appears in the CLI/control/event task JSON.
func TestCIRerunJournalSurvivesSaveReopenAndReviewingClaim(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/journal.db"
	db := openTestStoreAt(t, path, 100)
	seeded := seedCIRerunTask(t, db)
	journal := `{"v":1,"candidate_attempt":7,"run_attempt":3,"original_attempt":2,"phase":"reviewing"}`
	if _, err := db.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.CIRerunJSON = journal
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(ctx, seeded.ID)
	if err != nil || task.CIRerunJSON != journal {
		t.Fatalf("reopen lost journal: %q (%v)", task.CIRerunJSON, err)
	}
	// Reviewing claim: the runner claims the parked task with the journal.
	if err := db.Change(ctx, func(tx *Tx) error {
		current, err := tx.Task(seeded.ID)
		if err != nil {
			return err
		}
		if current.CIRerunJSON != journal {
			t.Fatalf("tx.Task lost journal: %q", current.CIRerunJSON)
		}
		current.State = Reviewing
		return tx.SaveTask(&current)
	}); err != nil {
		t.Fatal(err)
	}
	// Durable park back to queued for the same delivery.
	if err := db.Change(ctx, func(tx *Tx) error {
		current, err := tx.Task(seeded.ID)
		if err != nil {
			return err
		}
		if current.State != Reviewing || current.CIRerunJSON != journal {
			t.Fatalf("claimed task drifted: %+v", current)
		}
		current.State = Queued
		return tx.SaveTask(&current)
	}); err != nil {
		t.Fatal(err)
	}
	task, err = db.Task(ctx, seeded.ID)
	if err != nil || task.State != Queued || task.CIRerunJSON != journal {
		t.Fatalf("park/reclaim lost journal: %+v (%v)", task, err)
	}
	// Explicit continuation resets the journal for the next delivery round.
	if _, err := db.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.CIRerunJSON = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if task, err = db.Task(ctx, seeded.ID); err != nil || task.CIRerunJSON != "" {
		t.Fatalf("continuation did not reset journal: %q (%v)", task.CIRerunJSON, err)
	}
	wire, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "ci_rerun") {
		t.Fatalf("journal leaked into task JSON: %s", wire)
	}
}

// TestCIRerunJournalConflictPreservesStoredValue verifies the revision-CAS
// save: a stale writer gets ErrConflict and the stored journal and counters
// stay exactly as the winning writer left them.
func TestCIRerunJournalConflictPreservesStoredValue(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 100)
	seeded := seedCIRerunTask(t, db)
	journal := `{"v":1,"phase":"reviewing"}`
	if _, err := db.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.CIRerunJSON = journal
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stale, err := db.Task(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A concurrent winner advances the revision and the journal.
	if _, err := db.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.CIRerunJSON = `{"v":2}`
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The stale writer retries with its snapshot: refused by the CAS.
	err = db.Change(ctx, func(tx *Tx) error {
		txTask, err := tx.Task(seeded.ID)
		if err != nil {
			return err
		}
		if txTask.Revision != stale.Revision {
			return ErrConflict
		}
		txTask.CIRerunJSON = ""
		return tx.SaveTask(&txTask)
	})
	if err == nil {
		t.Fatal("stale save unexpectedly succeeded")
	}
	task, err := db.Task(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.CIRerunJSON != `{"v":2}` {
		t.Fatalf("conflicting writer clobbered journal: %q", task.CIRerunJSON)
	}
	if task.CIRepairRounds != 2 || task.ReviewRounds != 1 {
		t.Fatalf("conflicting writer changed counters: %+v", task)
	}
}

// parkCIRerun moves the task to the parked review shape the runner uses for
// a scheduled CI rerun (no external failure episode) inside one CAS save:
// queued with the pinned reviewing phase, an absolute due deadline on the
// ordinary claim gate column, the journal preserved, and no overlay.
func parkCIRerun(t *testing.T, db *Store, id string, due time.Time) {
	t.Helper()
	if err := db.Change(context.Background(), func(tx *Tx) error {
		task, err := tx.Task(id)
		if err != nil {
			return err
		}
		if task.State != Queued {
			return ErrConflict
		}
		task.ResumeState = Reviewing
		task.WaitDue = due
		return tx.SaveTask(&task)
	}); err != nil {
		t.Fatal(err)
	}
}

// cancelSiblingQueuedTasks cancels every queued task except keepID so a
// Claim in the tests can only ever consider the parked task itself.
func cancelSiblingQueuedTasks(t *testing.T, db *Store, ctx context.Context, keepID string) {
	t.Helper()
	tasks, _, err := db.Tasks(ctx, Filter{Repo: "test/project", State: Queued})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.ID == keepID {
			continue
		}
		if _, err := db.UpdateTask(ctx, task.ID, Queued, func(task *Task) error {
			task.State = Cancelled
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCIRerunParkSchedulerDueGate verifies the exact storage/scheduler
// mechanism for a CI rerun park without an external failure episode: the
// parked row reopens across a daemon restart, the real Claim refuses it
// before the deadline and claims it at due time, restoring the pinned
// phase, clearing the due gate, and preserving journal and counters.
func TestCIRerunParkSchedulerDueGate(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/park.db"
	db := openTestStoreAt(t, path, 100)
	seeded := seedCIRerunTask(t, db)
	cancelSiblingQueuedTasks(t, db, ctx, seeded.ID)
	journal := `{"v":1,"phase":"reviewing","candidate_attempt":7}`
	if _, err := db.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.CIRerunJSON = journal
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(time.Hour)
	parkCIRerun(t, db, seeded.ID, due)
	parked, err := db.Task(ctx, seeded.ID)
	if err != nil || parked.State != Queued || parked.ResumeState != Reviewing ||
		!parked.WaitDue.Equal(due) {
		t.Fatalf("parked row wrong: %+v (%v)", parked, err)
	}
	if parked.ExternalWait != nil || parked.WaitEpisode != nil {
		t.Fatalf("park created wait bookkeeping: %+v", parked)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Restart: the due gate and journal survive the reopen unchanged.
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, claimed, err := db.Claim(ctx, 1, []string{"test/project"}); err != nil || claimed {
		t.Fatalf("early claim admitted a not-yet-due park: claimed=%v (%v)", claimed, err)
	}
	after, err := db.Task(ctx, seeded.ID)
	if err != nil || after.WaitDue.IsZero() || after.CIRerunJSON != journal ||
		after.CIRepairRounds != 2 || after.ReviewRounds != 1 {
		t.Fatalf("refused claim disturbed the parked row: %+v (%v)", after, err)
	}
	// Advance the persisted deadline to the admission instant: the same
	// parked row, now due, is claimed by the real scheduler path.
	parkCIRerun(t, db, seeded.ID, time.Now().UTC().Add(-time.Second))
	claimed, ok, err := db.Claim(ctx, 1, []string{"test/project"})
	if err != nil || !ok {
		t.Fatalf("due claim refused: ok=%v (%v)", ok, err)
	}
	if claimed.ID != seeded.ID || claimed.State != Reviewing || claimed.ResumeState != "" ||
		!claimed.WaitDue.IsZero() || claimed.CIRerunJSON != journal {
		t.Fatalf("due claim wrong: %+v", claimed)
	}
}

// TestCIRerunParkCancellationClearsDue verifies the control path: a parked
// task cancels with the ordinary semantics and the terminal save clears the
// due gate, leaving no stale claim stamp on the cancelled row.
func TestCIRerunParkCancellationClearsDue(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 100)
	seeded := seedCIRerunTask(t, db)
	cancelSiblingQueuedTasks(t, db, ctx, seeded.ID)
	parkCIRerun(t, db, seeded.ID, time.Now().UTC().Add(time.Hour))
	cancelled, err := db.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.State = Cancelled
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != Cancelled || !cancelled.WaitDue.IsZero() ||
		cancelled.ExternalWait != nil || cancelled.WaitEpisode != nil {
		t.Fatalf("cancelled park leaked due or wait state: %+v", cancelled)
	}
	if _, claimed, err := db.Claim(ctx, 1, []string{"test/project"}); err != nil || claimed {
		t.Fatalf("cancelled task claimable: claimed=%v (%v)", claimed, err)
	}
}

// TestContinuePartialDeliveryRoundResetsCIRerunJournal verifies the real
// continuation transition: the finished round's journal does not leak into
// the next delivery round.
func TestContinuePartialDeliveryRoundResetsCIRerunJournal(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 100)
	seeded := seedCIRerunTask(t, db)
	journal := `{"v":1,"phase":"reviewing"}`
	if _, err := db.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.CIRerunJSON = journal
		task.State = Merged
		task.Branch = "clickvibe/issue-2"
		task.PRNumber = 17
		task.PRURL = "https://github.com/example/project/pull/17"
		task.PartialDelivery = &TaskPartialDelivery{
			TurnID: 7, Remaining: "- [ ] 验收", Deferred: []string{"验收"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	continued, err := db.ContinuePartialDeliveryRound(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if continued.State != Queued || continued.CIRerunJSON != "" || continued.PRNumber != 0 {
		t.Fatalf("continuation inherited the old journal or round fields: %+v", continued)
	}
	if len(continued.DeliveryHistory) != 1 || continued.DeliveryHistory[0].PRNumber != 17 {
		t.Fatalf("continuation lost the delivery history: %+v", continued.DeliveryHistory)
	}
}

// ciWaitRawFixture sets a durable hosted-CI wait record (#515) directly on
// the seeded task row, the way the published v39 binary wrote it.
func ciWaitRawFixture(t *testing.T, db *Store, taskID string) {
	t.Helper()
	record := `{"phase":"reviewing","pr_number":17,"head_sha":"` +
		strings.Repeat("a", 40) + `","base_sha":"` + strings.Repeat("b", 40) +
		`","base_branch":"main","reason":"required checks pending",` +
		`"first_pending_at":"2026-01-02T03:04:05Z","last_progress_at":"2026-01-02T03:04:05Z","attempts":1}`
	if _, err := db.db.Exec(`UPDATE tasks SET ci_wait_json=? WHERE id=?`, record, taskID); err != nil {
		t.Fatal(err)
	}
}

// TestMigrateV40PublishedV39KeepsCIWaitAndReadsEmptyJournal verifies the
// merged upgrade boundary: a published candidate v39 database (the #515
// hosted-CI wait column populated, no #517 journal column) reopens at the
// merged schema version, keeps the hosted-wait record verbatim, gains the
// journal column reading default-empty on every row, and stays writable
// through the ordinary task path.
func TestMigrateV40PublishedV39KeepsCIWaitAndReadsEmptyJournal(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/published-v39.db"
	seed := openTestStoreAt(t, path, 100)
	seeded := seedCIRerunTask(t, seed)
	ciWaitRawFixture(t, seed, seeded.ID)
	if _, err := seed.db.Exec(`ALTER TABLE tasks DROP COLUMN ci_rerun_json; PRAGMA user_version = 39;`); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate published v39: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("migrated version = %d (%v), want %d", version, err, schemaVersion)
	}
	for _, column := range []string{"ci_wait_json", "ci_rerun_json"} {
		var n int
		if err := db.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name=?", column).
			Scan(&n); err != nil || n != 1 {
			t.Fatalf("column %s missing after upgrade (%v)", column, err)
		}
	}
	task, err := db.Task(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.CIWait == nil || task.CIWait.Phase != Reviewing || task.CIWait.PRNumber != 17 ||
		task.CIWait.Reason != "required checks pending" || task.CIWait.Attempts != 1 {
		t.Fatalf("hosted-wait record not retained: %+v", task.CIWait)
	}
	if task.CIRerunJSON != "" {
		t.Fatalf("upgraded row reads journal %q, want default empty", task.CIRerunJSON)
	}
	if task.CIRepairRounds != 2 || task.ReviewRounds != 1 {
		t.Fatalf("migration changed existing fields: %+v", task)
	}
	// The journal round-trips through the ordinary save path on the same
	// row; the retained wait record retires by binding (its frozen head is
	// not this row's candidate), the ordinary #515 fence.
	if _, err := db.UpdateTask(ctx, task.ID, Queued, func(current *Task) error {
		current.CIRerunJSON = `{"v":1,"sends":1}`
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if task, err = db.Task(ctx, seeded.ID); err != nil || task.CIRerunJSON != `{"v":1,"sends":1}` {
		t.Fatalf("journal not writable after the migration: %+v (%v)", task, err)
	}
}

// TestMigrateV40FromV38AddsBothWaitColumns verifies the ordinary
// older-version path: a v38 database gains the published #515 hosted-wait
// column and the appended #517 journal column in one ascending migration,
// both reading default-empty, with existing fields untouched. Fresh
// initialization lands at the merged version with both columns present.
func TestMigrateV40FromV38AddsBothWaitColumns(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/legacy-v38-both.db"
	seed := openTestStoreAt(t, path, 100)
	seeded := seedCIRerunTask(t, seed)
	if _, err := seed.db.Exec(`ALTER TABLE tasks DROP COLUMN ci_rerun_json;
		ALTER TABLE tasks DROP COLUMN ci_wait_json; PRAGMA user_version = 38;`); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate v38: %v", err)
	}
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("migrated version = %d (%v), want %d", version, err, schemaVersion)
	}
	for _, column := range []string{"ci_wait_json", "ci_rerun_json"} {
		var n int
		if err := db.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name=?", column).
			Scan(&n); err != nil || n != 1 {
			t.Fatalf("column %s missing after v38 upgrade (%v)", column, err)
		}
	}
	task, err := db.Task(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.CIWait != nil || task.CIRerunJSON != "" {
		t.Fatalf("legacy row reads non-empty wait state: wait=%+v journal=%q", task.CIWait, task.CIRerunJSON)
	}
	if task.CIRepairRounds != 2 || task.ReviewRounds != 1 || task.State != Queued {
		t.Fatalf("v38 migration changed existing fields: %+v", task)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Fresh initialization: the merged version with both wait columns.
	freshPath := t.TempDir() + "/fresh-v40.db"
	fresh := openTestStoreAt(t, freshPath, 100)
	defer fresh.Close()
	if err := fresh.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("fresh version = %d (%v), want %d", version, err, schemaVersion)
	}
	for _, column := range []string{"ci_wait_json", "ci_rerun_json"} {
		var n int
		if err := fresh.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name=?", column).
			Scan(&n); err != nil || n != 1 {
			t.Fatalf("fresh schema lacks column %s (%v)", column, err)
		}
	}
}
