package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// seedAskingTask inserts a task in state with one open attention of kind. Both
// go in by plain SQL, so the row is exactly what a daemon leaves behind and
// nothing on the way closes it.
func seedAskingTask(t *testing.T, db *Store, id, state, kind string) (Task, Attention) {
	t.Helper()
	ctx := t.Context()
	now := ns(time.Now().UTC())
	if err := db.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES (?,?,'org/repo',1,'attention fixture',?,?,?)`, id, "org/repo#"+id, state, now, now); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO attentions(task_id,kind,revision,prompt_text,created_at,external_refs_json)
			VALUES (?,?,7,'still asking',?,'{"github_comment":"7526140641"}')`, id, kind, now)
		return err
	}); err != nil {
		t.Fatalf("seed the %s task with its %s attention: %v", state, kind, err)
	}
	task, err := db.Task(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	attention, err := db.OpenAttention(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task, attention
}

// attentionEvents returns the attention events published for the task after
// the cursor.
func attentionEvents(t *testing.T, db *Store, cursor int64, taskID string) []Attention {
	t.Helper()
	events, _, _, err := db.Events(t.Context(), cursor)
	if err != nil {
		t.Fatal(err)
	}
	var published []Attention
	for _, event := range events {
		if event.Type != "attention.changed" || event.TaskID != taskID {
			continue
		}
		var attention Attention
		if err := json.Unmarshal(event.Payload, &attention); err != nil {
			t.Fatalf("decode %s event: %v", event.Type, err)
		}
		published = append(published, attention)
	}
	return published
}

// latestAttention reads the task's newest attention row.
func latestAttention(t *testing.T, db *Store, id string) Attention {
	t.Helper()
	var attention Attention
	if err := db.Change(t.Context(), func(tx *Tx) error {
		var err error
		attention, err = tx.LatestAttention(id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return attention
}

// A merged or cancelled task has nothing left to ask. Whatever was open and
// whichever state the task came from, the save that ends the task closes it,
// publishes the closure, and leaves no trace of a person's answer on the row.
func TestSaveTaskFinishedTaskClosesItsOpenAttention(t *testing.T) {
	for _, tc := range []struct{ name, from, kind, end string }{
		{"a question answered in ordinary words, then merged", Running, NeedsInput, Merged},
		{"a question answered in ordinary words, then cancelled", Running, NeedsInput, Cancelled},
		{"a waiting task is merged", NeedsInput, NeedsInput, Merged},
		{"a waiting task is cancelled", NeedsInput, NeedsInput, Cancelled},
		{"an approval waiting for merge is merged", ReadyToMerge, AttentionReadyToMerge, Merged},
		{"an approval waiting for merge is cancelled", ReadyToMerge, AttentionReadyToMerge, Cancelled},
		{"a review takeover is cancelled", NeedsInput, AttentionReviewTakeover, Cancelled},
		{"a paused task is merged", Reconcile, AttentionReconcile, Merged},
		{"a paused task is cancelled", Reconcile, AttentionReconcile, Cancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openTestStore(t, 100)
			task, open := seedAskingTask(t, db, "t-ask", tc.from, tc.kind)
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := db.UpdateTask(ctx, task.ID, tc.from, func(latest *Task) error {
				latest.State = tc.end
				return nil
			})
			if err != nil || saved.State != tc.end {
				t.Fatalf("ending the task: state %s, %v", saved.State, err)
			}
			if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("finished task kept an open attention: %v", err)
			}
			closed := latestAttention(t, db, task.ID)
			if closed.ID != open.ID || closed.Status != "resolved" || closed.ResolvedByChannel != "" ||
				closed.Response != "" || closed.ResolvedAt == nil || closed.ResolvedAt.Before(open.CreatedAt) {
				t.Fatalf("the attention left behind: %+v", closed)
			}
			// The row is the question that was open, closed and nothing else.
			if closed.Kind != open.Kind || closed.Revision != open.Revision || closed.Prompt != open.Prompt ||
				closed.ExternalRefs["github_comment"] != open.ExternalRefs["github_comment"] {
				t.Fatalf("the closed attention is no longer the one that was open: %+v", closed)
			}
			published := attentionEvents(t, db, cursor, task.ID)
			if len(published) != 1 || published[0].ID != open.ID || published[0].Status != "resolved" ||
				published[0].ResolvedByChannel != "" || published[0].ResolvedAt == nil {
				t.Fatalf("attention events of the ending save: %+v", published)
			}
		})
	}
}

// Every state a task can still be answered in keeps its attention as it was.
func TestSaveTaskLivingTaskKeepsItsOpenAttention(t *testing.T) {
	for _, state := range []string{WaitingDeps, Queued, Running, NeedsInput, Reviewing, ReadyToMerge, Merging, Reconcile} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			kind := NeedsInput
			if state == ReadyToMerge {
				kind = AttentionReadyToMerge
			} else if state == Reconcile {
				kind = AttentionReconcile
			}
			db := openTestStore(t, 100)
			task, open := seedAskingTask(t, db, "t-ask", state, kind)
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := db.UpdateTask(ctx, task.ID, state, func(latest *Task) error {
				latest.Title = "renamed while it waits"
				return nil
			})
			if err != nil || saved.Title != "renamed while it waits" {
				t.Fatalf("saving the living task: %+v, %v", saved, err)
			}
			again, err := db.OpenAttention(ctx, task.ID)
			if err != nil || again.ID != open.ID || again.Status != "open" ||
				!again.CreatedAt.Equal(open.CreatedAt) || again.Revision != open.Revision {
				t.Fatalf("the living task lost its attention: %+v (%v)", again, err)
			}
			if published := attentionEvents(t, db, cursor, task.ID); len(published) != 0 {
				t.Fatalf("saving a living task published an attention event: %+v", published)
			}
		})
	}
}

// Saving a finished task again, for a cleanup or a branch field, needs no
// attention and publishes none.
func TestSaveTaskFinishedTaskWithoutAnAttentionPublishesNone(t *testing.T) {
	for _, state := range []string{Merged, Cancelled} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			db := openTestStore(t, 100)
			now := ns(time.Now().UTC())
			if err := db.Change(ctx, func(tx *Tx) error {
				_, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
					VALUES ('t-done','org/repo#t-done','org/repo',1,'finished fixture',?,?,?)`, state, now, now)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := db.UpdateTask(ctx, "t-done", state, func(latest *Task) error {
				latest.Title = "renamed after it ended"
				return nil
			})
			if err != nil || saved.Title != "renamed after it ended" || saved.State != state {
				t.Fatalf("saving the finished task again: %+v, %v", saved, err)
			}
			if published := attentionEvents(t, db, cursor, "t-done"); len(published) != 0 {
				t.Fatalf("saving a finished task published an attention event: %+v", published)
			}
		})
	}
}

// The state and the closure commit together. When the closure fails, the save
// that would end the task fails with that cause, and the task stays as it was,
// still asking.
func TestSaveTaskFinishedTaskKeepsTheTaskWhenTheAttentionCannotClose(t *testing.T) {
	for _, tc := range []struct{ name, from, kind, end string }{
		{"merged behind a question", Running, NeedsInput, Merged},
		{"cancelled behind a pause", Reconcile, AttentionReconcile, Cancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openTestStore(t, 100)
			task, open := seedAskingTask(t, db, "t-ask", tc.from, tc.kind)
			if _, err := db.db.Exec(`CREATE TRIGGER refuse_close BEFORE UPDATE OF status ON attentions
				WHEN NEW.status='resolved' BEGIN SELECT RAISE(ABORT, 'the attention is pinned'); END`); err != nil {
				t.Fatal(err)
			}
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.UpdateTask(ctx, task.ID, tc.from, func(latest *Task) error {
				latest.State = tc.end
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "the attention is pinned") {
				t.Fatalf("the ending save did not fail with the closure's cause: %v", err)
			}
			kept, err := db.Task(ctx, task.ID)
			if err != nil || kept.State != tc.from || kept.Revision != task.Revision {
				t.Fatalf("the task moved although its attention stayed open: %+v (%v)", kept, err)
			}
			again, err := db.OpenAttention(ctx, task.ID)
			if err != nil || again.ID != open.ID || again.Status != "open" || again.ResolvedAt != nil {
				t.Fatalf("the attention did not stay as it was: %+v (%v)", again, err)
			}
			if published := attentionEvents(t, db, cursor, task.ID); len(published) != 0 {
				t.Fatalf("the failed save published an attention event: %+v", published)
			}
		})
	}
}

// Before saveTask closed a finished task's attention, such a row outlived its
// task and was still polled for an answer. The v33 upgrade closes the rows of
// merged and cancelled tasks the way saveTask does, leaves every other
// attention alone, and stays settled across a reopen.
func TestMigrateV33ClosesTheAttentionsOfFinishedTasks(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy-open-attentions.sqlite")

	// Shape a real v32 database: migrate a fresh store, leave behind a merged
	// and a cancelled task that each still ask, next to a waiting task with
	// its own question, then rewind the version stamp.
	var askedAt int64
	func() {
		db, err := Open(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *Tx) error {
			now := ns(time.Now().UTC())
			askedAt = now
			// The merged task's row is one a legacy repair reopened: it is open
			// and still carries the channel and the reply of its earlier closure.
			for _, row := range []struct{ id, state, kind, channel, reply string }{
				{"t-merged", Merged, NeedsInput, "github_comment", "an answer it keeps while open"},
				{"t-cancelled", Cancelled, AttentionReconcile, "", ""},
				{"t-waiting", NeedsInput, NeedsInput, "", ""},
			} {
				if _, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
					VALUES (?,?,'org/legacy',1,'legacy attention',?,?,?)`, row.id, "org/legacy#"+row.id, row.state, now, now); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO attentions(task_id,kind,revision,prompt_text,resolved_by_channel,response_text,created_at,external_refs_json)
					VALUES (?,?,3,'left asking',?,?,?,'{"github_comment":"7526140641"}')`, row.id, row.kind, row.channel, row.reply, now); err != nil {
					return err
				}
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
		if _, err := raw.db.Exec(`PRAGMA user_version = 32`); err != nil {
			t.Fatalf("shape v32: %v", err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
	}()

	upgradedAt := time.Now().UTC()
	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate legacy database: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("migrated version = %d, %v; want %d", version, err, schemaVersion)
	}

	for _, tc := range []struct{ id, kind string }{
		{"t-merged", NeedsInput}, {"t-cancelled", AttentionReconcile},
	} {
		if _, err := db.OpenAttention(ctx, tc.id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("finished task %s still asks after the upgrade: %v", tc.id, err)
		}
		closed := latestAttention(t, db, tc.id)
		if closed.Kind != tc.kind || closed.Status != "resolved" || closed.ResolvedByChannel != "" ||
			closed.Response != "" || closed.ResolvedAt == nil || closed.ResolvedAt.Before(upgradedAt) ||
			closed.ExternalRefs["github_comment"] != "7526140641" {
			t.Fatalf("the attention of %s after the upgrade: %+v", tc.id, closed)
		}
	}
	// The waiting task keeps its question exactly as it was.
	waiting, err := db.OpenAttention(ctx, "t-waiting")
	if err != nil || waiting.Kind != NeedsInput || waiting.Status != "open" || waiting.ResolvedAt != nil ||
		!waiting.CreatedAt.Equal(fromNS(askedAt)) || waiting.ExternalRefs["github_comment"] != "7526140641" {
		t.Fatalf("the upgrade disturbed the waiting task's attention: %+v (%v)", waiting, err)
	}

	// Reopening stays at the migrated version and does not stamp the closed
	// rows again.
	closed := latestAttention(t, db, "t-merged")
	stamped := *closed.ResolvedAt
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
	again := latestAttention(t, db, "t-merged")
	if again.Status != "resolved" || again.ResolvedAt == nil || !again.ResolvedAt.Equal(stamped) {
		t.Fatalf("reopen disturbed the closed attention: %+v", again)
	}
}

// seedQuietTask inserts a task in state that asks nothing.
func seedQuietTask(t *testing.T, db *Store, id, state string) Task {
	t.Helper()
	ctx := t.Context()
	now := ns(time.Now().UTC())
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES (?,?,'org/repo',1,'quiet fixture',?,?,?)`, id, "org/repo#"+id, state, now, now)
		return err
	}); err != nil {
		t.Fatalf("seed the %s task: %v", state, err)
	}
	task, err := db.Task(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// A reminder cannot open on a finished task either. A caller that ends a task
// and asks in the same transaction fails as a whole, so the task stays as it
// was and the question is not left behind for good. A task that can still be
// answered asks as before.
func TestNewAttentionRefusesAFinishedTask(t *testing.T) {
	living := openTestStore(t, 100)
	quiet := seedQuietTask(t, living, "t-quiet", Running)
	if err := living.SetAttention(t.Context(), quiet.ID, Running, NeedsInput, NeedsInput, "a question somebody can answer"); err != nil {
		t.Fatalf("a living task could not ask: %v", err)
	}
	asking, err := living.OpenAttention(t.Context(), quiet.ID)
	if err != nil || asking.Kind != NeedsInput || asking.Prompt != "a question somebody can answer" {
		t.Fatalf("the living task's attention: %+v (%v)", asking, err)
	}
	for _, end := range []string{Merged, Cancelled} {
		t.Run(end, func(t *testing.T) {
			ctx := t.Context()
			db := openTestStore(t, 100)
			task := seedQuietTask(t, db, "t-quiet", Running)
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			err = db.SetAttention(ctx, task.ID, Running, end, NeedsInput, "a question nobody can answer")
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("ending the task and asking in one transaction did not refuse: %v", err)
			}
			kept, err := db.Task(ctx, task.ID)
			if err != nil || kept.State != Running || kept.Revision != task.Revision {
				t.Fatalf("the refused transaction moved the task: %+v (%v)", kept, err)
			}
			if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the refused transaction left an attention behind: %v", err)
			}
			if published := attentionEvents(t, db, cursor, task.ID); len(published) != 0 {
				t.Fatalf("the refused transaction published an attention event: %+v", published)
			}
		})
	}
}

// A reminder cannot come back on a finished task either: the repair that
// reopens a question a reply had closed refuses there, and still reopens it
// for a task that can be answered.
func TestReopenLeadReplyAttentionRefusesAFinishedTask(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		reopens     bool
	}{
		{"a waiting task", NeedsInput, true},
		{"a merged task", Merged, false},
		{"a cancelled task", Cancelled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openTestStore(t, 100)
			task, open := seedAskingTask(t, db, "t-ask", tc.state, NeedsInput)
			const answer = "PR 我已经合了，收尾吧"
			if err := db.Change(ctx, func(tx *Tx) error {
				return tx.ResolveAttention(open, "control_api", answer)
			}); err != nil {
				t.Fatal(err)
			}
			closed := latestAttention(t, db, task.ID)
			if closed.Status != "resolved" || closed.Response != answer || closed.ResolvedAt == nil {
				t.Fatalf("the answer was not recorded: %+v", closed)
			}
			reply := LeadReply{Message: answer, Phase: NeedsInput, ResumePhase: Running, AttentionID: &closed.ID}
			err := db.Change(ctx, func(tx *Tx) error {
				return tx.ReopenLeadReplyAttention(closed, reply)
			})
			after := latestAttention(t, db, task.ID)
			if !tc.reopens {
				if !errors.Is(err, ErrConflict) || after.Status != "resolved" || after.Response != answer {
					t.Fatalf("the finished task's question came back: status %s, err %v", after.Status, err)
				}
				return
			}
			if err != nil || after.Status != "open" {
				t.Fatalf("the waiting task's question did not come back: status %s, err %v", after.Status, err)
			}
		})
	}
}
