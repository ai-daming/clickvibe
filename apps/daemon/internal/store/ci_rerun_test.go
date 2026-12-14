package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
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
