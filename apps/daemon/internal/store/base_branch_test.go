package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// discoverTask inserts one task through the discovery commit path.
func discoverTask(t *testing.T, db *Store, repo, issueKey string, number int, task Task) Task {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if task.IssueKey == "" {
		task.IssueKey = issueKey
	}
	task.Repo, task.IssueNumber = repo, number
	if task.State == "" {
		task.State = Queued
	}
	task.CreatedAt = now.Add(time.Duration(number) * time.Second)
	// insertTask derives the primary key from the lowercased issue key.
	key := strings.ToLower(task.IssueKey)
	hash := sha256.Sum256([]byte(key))
	task.ID = fmt.Sprintf("t-%x", hash[:16])
	if err := db.CommitDiscovery(ctx, repo, now.Add(time.Duration(number)*time.Second), []Task{task}, nil); err != nil {
		t.Fatal(err)
	}
	stored, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestBaseBranchRoundTrip(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()

	override := discoverTask(t, db, "org/repo", "org/repo#7", 7,
		Task{Title: "overridden", BaseBranch: "release/9.x", EffectiveBaseBranch: "ignored"})
	if override.BaseBranch != "release/9.x" || override.BaseBranchError != "" || override.EffectiveBaseBranch != "" {
		t.Fatalf("override round-trip: %+v", override)
	}

	broken := discoverTask(t, db, "org/repo", "org/repo#8", 8,
		Task{Title: "broken", BaseBranchError: "Base Branch is blank"})
	if broken.BaseBranch != "" || broken.BaseBranchError != "Base Branch is blank" {
		t.Fatalf("metadata-error round-trip: %+v", broken)
	}

	defaulted := discoverTask(t, db, "org/repo", "org/repo#9", 9, Task{Title: "defaulted"})
	if defaulted.BaseBranch != "" || defaulted.BaseBranchError != "" {
		t.Fatalf("omitted metadata must stay empty: %+v", defaulted)
	}

	// JSON contract: base_branch always present (empty on omission), the
	// error and effective fields omitted while empty.
	data := marshalTask(defaulted)
	if !strings.Contains(string(data), `"base_branch":""`) ||
		strings.Contains(string(data), "base_branch_error") ||
		strings.Contains(string(data), "effective_base_branch") {
		t.Fatalf("defaulted task JSON: %s", data)
	}
	data = marshalTask(override)
	if !strings.Contains(string(data), `"base_branch":"release/9.x"`) {
		t.Fatalf("override task JSON: %s", data)
	}

	// The discovery task.updated event carries the declared metadata.
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, event := range events {
		if event.Type != "task.updated" || event.TaskID != override.ID {
			continue
		}
		var payload Task
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.BaseBranch != "release/9.x" || payload.EffectiveBaseBranch != "" {
			t.Fatalf("discovery event base_branch: %s", event.Payload)
		}
		seen = true
	}
	if !seen {
		t.Fatal("no discovery task.updated event for override task")
	}
}

func TestBaseBranchDuplicateDiscoveryAndSavePreserveImmutableFields(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()

	first := discoverTask(t, db, "org/repo", "org/repo#3", 3,
		Task{Title: "first", BaseBranch: "dev"})
	claimed, ok, err := db.Claim(ctx, 1, []string{"org/repo"})
	if err != nil || !ok || claimed.ID != first.ID || claimed.BaseBranch != "dev" {
		t.Fatalf("claim lost the discovered branch: %+v, %v", claimed, err)
	}
	if _, err := db.BindBaseBranch(ctx, first.ID, "dev"); err != nil {
		t.Fatal(err)
	}

	// Rescan of the same issue declares a different override and an error:
	// the stored discovery fields must win.
	now := time.Now().UTC()
	cursor, err := db.GetOrStartCursor(ctx, "org/repo", now)
	if err != nil {
		t.Fatal(err)
	}
	repeat := Task{IssueKey: "org/repo#3", Repo: "org/repo", IssueNumber: 3,
		Title: "rescanned", State: Queued, CreatedAt: now,
		BaseBranch: "main", BaseBranchError: "invalid base branch metadata: stale"}
	if err := db.CommitDiscovery(ctx, "org/repo", cursor.Cursor.Add(time.Second), []Task{repeat}, nil); err != nil {
		t.Fatal(err)
	}
	stored, err := db.Task(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != Running || stored.BaseBranch != "dev" ||
		stored.BaseBranchError != "" || stored.EffectiveBaseBranch != "dev" {
		t.Fatalf("duplicate discovery mutated immutable fields: %+v", stored)
	}

	// Save path (e.g. claim, review progress) must not move them either,
	// including the write-once effective branch.
	err = db.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task(first.ID)
		if err != nil {
			return err
		}
		task.BaseBranch = "untrusted"
		task.BaseBranchError = "untrusted"
		task.EffectiveBaseBranch = "untrusted"
		return tx.SaveTask(&task)
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err = db.Task(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.BaseBranch != "dev" || stored.BaseBranchError != "" || stored.EffectiveBaseBranch != "dev" {
		t.Fatalf("save mutated immutable or bound fields: %+v", stored)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var payload Task
	if err := json.Unmarshal(events[len(events)-1].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.BaseBranch != "dev" || payload.BaseBranchError != "" ||
		payload.EffectiveBaseBranch != "dev" || payload.Revision != stored.Revision || payload.Revision != claimed.Revision+2 {
		t.Fatalf("save event does not match persisted branch or revision: %+v", payload)
	}
}

func TestBaseBranchBindPersistence(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()

	defaulted := discoverTask(t, db, "org/repo", "org/repo#1", 1, Task{Title: "defaulted"})
	overridden := discoverTask(t, db, "org/repo", "org/repo#2", 2,
		Task{Title: "overridden", BaseBranch: "hotfix/sec-4"})
	mismatched := discoverTask(t, db, "org/repo", "org/repo#4", 4,
		Task{Title: "mismatched", BaseBranch: "release/9.x"})
	broken := discoverTask(t, db, "org/repo", "org/repo#5", 5,
		Task{Title: "broken", BaseBranchError: "invalid base branch metadata: unknown ref"})

	// First bind of a defaulted task resolves the configured default.
	got, err := db.BindBaseBranch(ctx, defaulted.ID, "dev")
	if err != nil || got != "dev" {
		t.Fatalf("first bind: %q, %v", got, err)
	}
	// Repeat bind returns the stored branch even for a different default.
	if got, err = db.BindBaseBranch(ctx, defaulted.ID, "main"); err != nil || got != "dev" {
		t.Fatalf("repeat bind: %q, %v", got, err)
	}
	// Override matching the default binds the override.
	if got, err = db.BindBaseBranch(ctx, overridden.ID, "hotfix/sec-4"); err != nil || got != "hotfix/sec-4" {
		t.Fatalf("override bind: %q, %v", got, err)
	}
	// Candidate differing from a nonempty override is rejected on first bind.
	if _, err := db.BindBaseBranch(ctx, mismatched.ID, "dev"); !errors.Is(err, ErrBaseBranchMismatch) {
		t.Fatalf("mismatch bind: %v", err)
	}
	// Metadata-error tasks are rejected.
	if _, err := db.BindBaseBranch(ctx, broken.ID, "dev"); !errors.Is(err, ErrBaseBranchMetadata) {
		t.Fatalf("metadata-error bind: %v", err)
	}
	// Empty input is rejected.
	if _, err := db.BindBaseBranch(ctx, defaulted.ID, "  "); !errors.Is(err, ErrBaseBranchRequired) {
		t.Fatalf("empty bind: %v", err)
	}
	// Rejections never write.
	for _, id := range []string{mismatched.ID, broken.ID} {
		task, err := db.Task(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if task.EffectiveBaseBranch != "" {
			t.Fatalf("rejected bind wrote %s: %+v", id, task)
		}
	}

	// Claim surfaces the bound branch and saves must not move it.
	claimed, ok, err := db.Claim(ctx, 1, []string{"org/repo"})
	if err != nil || !ok {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	if claimed.EffectiveBaseBranch != "dev" {
		t.Fatalf("claim lost effective branch: %+v", claimed)
	}
}

// marshalTask renders the store's task JSON projection.
func marshalTask(task Task) []byte {
	data, err := json.Marshal(task)
	if err != nil {
		panic(err)
	}
	return data
}

func TestBaseBranchBindPersistenceThroughReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	task := discoverTask(t, db, "org/repo", "org/repo#6", 6,
		Task{Title: "durable", BaseBranch: "hotfix/sec-4"})
	if _, err := db.BindBaseBranch(ctx, task.ID, "hotfix/sec-4"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	stored, err := reopened.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.BaseBranch != "hotfix/sec-4" || stored.EffectiveBaseBranch != "hotfix/sec-4" || stored.BaseBranchError != "" {
		t.Fatalf("reopen lost base branch state: %+v", stored)
	}
	// Still write-once after reopen: a changed default does not move it.
	if got, err := reopened.BindBaseBranch(ctx, task.ID, "dev"); err != nil || got != "hotfix/sec-4" {
		t.Fatalf("post-reopen bind: %q, %v", got, err)
	}
}

func TestBaseBranchMigrateFromV12(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	seedV12(t, path)
	db, err := Open(path, 25)
	if err != nil {
		t.Fatalf("open migrated: %v", err)
	}
	defer db.Close()

	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}

	ctx := context.Background()
	task, err := db.Task(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if task.BaseBranch != "" || task.BaseBranchError != "" || task.EffectiveBaseBranch != "" {
		t.Fatalf("migrated legacy task must default empty: %+v", task)
	}
	if got, err := db.BindBaseBranch(ctx, "t1", "dev"); err != nil || got != "dev" {
		t.Fatalf("bind on migrated task: %q, %v", got, err)
	}
}

// seedV12 creates a database file at the exact previous schema version (12)
// plus a legacy task row, bypassing migrate() via internal access, so Open
// runs the real v13 migration against it.
func seedV12(t *testing.T, path string) {
	t.Helper()
	s, err := open(path, false)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	err = s.Change(context.Background(), func(tx *Tx) error {
		if _, err := tx.Exec(baseSchema); err != nil {
			return err
		}
		if _, err := tx.Exec("PRAGMA user_version = 1"); err != nil {
			return err
		}
		for _, step := range []func(*Tx) error{
			func(tx *Tx) error { _, err := tx.Exec(migrationV2); return err },
			migrateV3,
			func(tx *Tx) error { _, err := tx.Exec(migrationV4); return err },
			func(tx *Tx) error { _, err := tx.Exec(migrationV5); return err },
			func(tx *Tx) error { _, err := tx.Exec(migrationV6); return err },
			func(tx *Tx) error { _, err := tx.Exec(migrationV7); return err },
			func(tx *Tx) error { _, err := tx.Exec(migrationV8); return err },
			migrateV9,
			migrateV10,
			func(tx *Tx) error { _, err := tx.Exec(migrationV11); return err },
			func(tx *Tx) error { _, err := tx.Exec(migrationV12); return err },
		} {
			if err := step(tx); err != nil {
				return err
			}
		}
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version != 12 {
			t.Fatalf("seeded version = %d, want 12", version)
		}
		now := ns(time.Now().UTC())
		_, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,branch,created_at,updated_at)
			VALUES ('t1','k1','org/repo',7,'legacy','queued','wb-1',` + strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `)`)
		return err
	})
	if err != nil {
		t.Fatalf("seed v12: %v", err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}
}

func TestBaseBranchCorrectionRejectsIneligibleCurrentRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"branch bound", "UPDATE tasks SET effective_base_branch='main' WHERE id=?"},
		{"work started", "UPDATE tasks SET branch='clickvibe/issue-1' WHERE id=?"},
		{"pending effect", "UPDATE tasks SET pending_effect='push:expected-head' WHERE id=?"},
		{"state changed", "UPDATE tasks SET state='cancelled' WHERE id=?"},
		{"ordinary resume", "UPDATE tasks SET reconcile_action='resume' WHERE id=?"},
		{"prior run", "INSERT INTO task_runs(task_id,stage,status,started_at) VALUES (?,'lead','failed',0)"},
		{"prior actor", "INSERT INTO task_actors(task_id,id,role,backend,state,created_at,updated_at) VALUES (?,'a','lead','codex','closed',0,0)"},
		{"queue record", "INSERT INTO merge_queue(task_id,lane,ref,head,state,reason) VALUES (?,'lane','ref','head','failed','')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestStore(t, 25)
			ctx := t.Context()
			task := discoverTask(t, db, "org/repo", "org/repo#1", 1, Task{BaseBranch: "bad..name"})
			claimed, ok, err := db.Claim(ctx, 1, []string{task.Repo})
			if err != nil || !ok {
				t.Fatalf("claim: %t, %v", ok, err)
			}
			claimed, err = db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
				current.ReconcileAction = ResumeBaseBranchCorrection
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			// Change eligibility independently of revision so the current-row
			// guards are exercised even when the admission still matches.
			if err := db.Change(ctx, func(tx *Tx) error {
				_, err := tx.Exec(tc.sql, claimed.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.CorrectBaseBranch(ctx, claimed, "main"); !errors.Is(err, ErrConflict) {
				t.Fatalf("ineligible correction: %v", err)
			}
			stored, err := db.Task(ctx, claimed.ID)
			if err != nil || stored.BaseBranch != "bad..name" || stored.Revision != claimed.Revision {
				t.Fatalf("ineligible correction mutated the task: %+v, %v", stored, err)
			}
		})
	}
}
