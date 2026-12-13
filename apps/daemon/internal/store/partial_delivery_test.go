package store

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func seedPartialDeliveryTask(t *testing.T, s *Store) (context.Context, Task) {
	t.Helper()
	ctx := context.Background()
	repo := "org/partial"
	now := time.Now().UTC()
	if _, err := s.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitDiscovery(ctx, repo, now, []Task{{
		Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := s.Tasks(ctx, Filter{Repo: repo})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("seed: %d tasks (%v)", len(tasks), err)
	}
	return ctx, tasks[0]
}

// The partial-delivery record is one task column: it round-trips through
// the revision-CAS save, clears to an ordinary delivery, and reaches clients
// as one optional JSON field.
func TestTaskPartialDeliveryRoundTrip(t *testing.T) {
	s, err := Open(t.TempDir()+"/daemon.sqlite", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, seeded := seedPartialDeliveryTask(t, s)
	if seeded.PartialDelivery != nil {
		t.Fatalf("a new task carries a partial-delivery record: %+v", seeded.PartialDelivery)
	}
	encoded, err := json.Marshal(seeded)
	if err != nil || strings.Contains(string(encoded), "partial_delivery") {
		t.Fatalf("an ordinary task advertises the field: %s (%v)", encoded, err)
	}

	record := &TaskPartialDelivery{TurnID: 7, Deferred: []string{"真实机构验收", "build"}, Remaining: "- [ ] 真实机构验收"}
	task, err := s.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.PartialDelivery = record
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(task.PartialDelivery, record) {
		t.Fatalf("saved record = %+v, want %+v", task.PartialDelivery, record)
	}
	read, err := s.Task(ctx, seeded.ID)
	if err != nil || !reflect.DeepEqual(read.PartialDelivery, record) {
		t.Fatalf("read record = %+v, want %+v (%v)", read.PartialDelivery, record, err)
	}
	if !read.PartialDelivery.Defers("真实机构验收") || read.PartialDelivery.Defers("礼玥回归") {
		t.Fatalf("Defers does not follow the agreed names: %+v", read.PartialDelivery)
	}
	encoded, err = json.Marshal(read)
	want := `"partial_delivery":{"turn_id":7,"deferred":["真实机构验收","build"],"remaining":"- [ ] 真实机构验收"}`
	if err != nil || !strings.Contains(string(encoded), want) {
		t.Fatalf("task JSON lacks %s: %s (%v)", want, encoded, err)
	}

	// The done verdict replaces the remainder; an unchanged remainder keeps
	// the revision-CAS save honest.
	task, err = s.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.PartialDelivery.Remaining = "- [ ] 礼玥回归"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if read, err = s.Task(ctx, seeded.ID); err != nil || read.PartialDelivery.Remaining != "- [ ] 礼玥回归" ||
		len(read.PartialDelivery.Deferred) != 2 {
		t.Fatalf("remainder update = %+v (%v)", read.PartialDelivery, err)
	}
	if _, err = s.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.PartialDelivery = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if read, err = s.Task(ctx, seeded.ID); err != nil || read.PartialDelivery != nil {
		t.Fatalf("a withdrawn decision left a record: %+v (%v)", read.PartialDelivery, err)
	}
}

// A database from schema 34 has no partial-delivery column: the migration
// adds it without touching a row, and a database that already carries the
// column keeps the records it holds.
func TestMigrateV35AddsPartialDeliveryColumn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dropColumn bool
		record     *TaskPartialDelivery
	}{
		{"released v34 layout", true, nil},
		{"mixed layout keeps its records", false, &TaskPartialDelivery{TurnID: 3, Deferred: []string{"真实机构验收"},
			Remaining: "- [ ] 真实机构验收"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/daemon.sqlite"
			s, err := Open(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			ctx, seeded := seedPartialDeliveryTask(t, s)
			if _, err = s.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
				task.State, task.PRNumber = Merged, 17
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err = s.UpdateTask(ctx, seeded.ID, Merged, func(task *Task) error {
				task.PartialDelivery = tc.record
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.dropColumn {
				if _, err = s.db.Exec(`ALTER TABLE tasks DROP COLUMN partial_delivery_json; PRAGMA user_version = 34`); err != nil {
					t.Fatal(err)
				}
			} else if _, err = s.db.Exec("PRAGMA user_version = 34"); err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}

			s, err = Open(path, 100)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var version int
			if err = s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
				t.Fatalf("migrated version = %d, want %d (%v)", version, schemaVersion, err)
			}
			var column bool
			if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('tasks')
				WHERE name='partial_delivery_json')`).Scan(&column); err != nil || !column {
				t.Fatalf("migrated column missing: %v", err)
			}
			task, err := s.Task(ctx, seeded.ID)
			if err != nil || task.State != Merged || task.PRNumber != 17 || task.IssueKey != seeded.IssueKey {
				t.Fatalf("migration changed the task row: %+v (%v)", task, err)
			}
			if !reflect.DeepEqual(task.PartialDelivery, tc.record) {
				t.Fatalf("migrated record = %+v, want %+v", task.PartialDelivery, tc.record)
			}
			// The migrated row saves again through the ordinary path.
			if _, err = s.UpdateTask(ctx, seeded.ID, Merged, func(task *Task) error {
				task.PartialDelivery = &TaskPartialDelivery{TurnID: 9, Remaining: "- [ ] 其余"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if task, err = s.Task(ctx, seeded.ID); err != nil || task.PartialDelivery == nil || task.PartialDelivery.TurnID != 9 {
				t.Fatalf("record not writable after the migration: %+v (%v)", task.PartialDelivery, err)
			}
		})
	}
}

// A partially delivered Issue stays open on purpose, so discovery meets it
// on every scan. The existing task is left exactly as it is — no second
// task, no rewrite — and it still satisfies the Issues that depend on it.
func TestDiscoveryLeavesAMergedPartialDeliveryAlone(t *testing.T) {
	s, err := Open(t.TempDir()+"/daemon.sqlite", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, seeded := seedPartialDeliveryTask(t, s)
	record := &TaskPartialDelivery{TurnID: 5, Remaining: "- [ ] 真实机构验收"}
	if _, err = s.UpdateTask(ctx, seeded.ID, Queued, func(task *Task) error {
		task.State, task.PRNumber, task.PartialDelivery = Merged, 17, record
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := s.Task(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if merged, err := s.IsTaskMerged(ctx, seeded.IssueKey); err != nil || !merged {
		t.Fatalf("a merged partial delivery must satisfy its dependents: %t (%v)", merged, err)
	}

	later := time.Now().UTC().Add(time.Hour)
	if err = s.CommitDiscovery(ctx, "org/partial", later, []Task{{
		Repo: "org/partial", IssueKey: "org/partial#1", IssueNumber: 1, Title: "listed again",
		State: Queued, CreatedAt: later,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := s.Tasks(ctx, Filter{Repo: "org/partial"})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("a scan of the open Issue changed the task set: %d tasks (%v)", len(tasks), err)
	}
	after, err := s.Task(ctx, seeded.ID)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("a scan of the open Issue rewrote the merged task:\nbefore %+v\nafter  %+v (%v)", before, after, err)
	}
}
