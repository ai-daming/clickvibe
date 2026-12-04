package store

import (
	"context"
	"fmt"
	"testing"
)

// resolveReply opens and resolves one attention on the task with the given
// response text, mirroring the HITL reply path without its channel wiring.
func resolveReply(t *testing.T, db *Store, ctx context.Context, taskID, reply string) {
	t.Helper()
	err := db.Change(ctx, func(tx *Tx) error {
		current, err := tx.Task(taskID)
		if err != nil {
			return err
		}
		if err := tx.NewAttention(current, "needs_input", "prompt kept out of history"); err != nil {
			return err
		}
		open, err := tx.OpenAttention(taskID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(open, "control_api", reply)
	})
	if err != nil {
		t.Fatalf("resolve reply: %v", err)
	}
}

// TestResolvedRepliesOrderAndBounds pins the store read the audit privacy
// envelope relies on: newest first, bounded by the limit, and limited to
// resolved non-empty responses — open attention prompts and empty responses
// never enter the history.
func TestResolvedRepliesOrderAndBounds(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	seedTasks(t, db, "test/history", Reviewing)
	tasks, _, err := db.Tasks(ctx, Filter{Repo: "test/history"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Fatalf("seeded %d tasks, want 2", len(tasks))
	}
	task := tasks[0]
	const (
		first  = "first reply text that history must retain"
		second = "second reply text that history must retain"
		third  = "third reply text that history must retain"
	)
	resolveReply(t, db, ctx, task.ID, first)
	resolveReply(t, db, ctx, task.ID, second)
	resolveReply(t, db, ctx, task.ID, third)
	// An empty response resolves to nothing: it stays out of the history.
	err = db.Change(ctx, func(tx *Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if err := tx.NewAttention(current, "needs_input", "empty drill"); err != nil {
			return err
		}
		open, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(open, "control_api", "")
	})
	if err != nil {
		t.Fatal(err)
	}
	// An open attention (never resolved) stays out entirely.
	if err := db.SetAttention(ctx, task.ID, Reviewing, NeedsInput, "needs_input",
		"unanswered prompt"); err != nil {
		t.Fatal(err)
	}

	replies, err := db.ResolvedReplies(ctx, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 3 || replies[0] != third || replies[1] != second || replies[2] != first {
		t.Fatalf("resolved replies = %q, want the three replies newest first", replies)
	}
	if replies, err = db.ResolvedReplies(ctx, task.ID, 2); err != nil || len(replies) != 2 || replies[0] != third {
		t.Fatalf("bounded read = %q (err=%v), want the two newest replies", replies, err)
	}
	if replies, err = db.ResolvedReplies(ctx, task.ID, 0); err != nil || replies != nil {
		t.Fatalf("non-positive limit = %q (err=%v), want no rows and no error", replies, err)
	}
}

// TestResolvedRepliesTaskScoped pins the task scoping: a sibling task's
// resolved replies never leak into another task's history read.
func TestResolvedRepliesTaskScoped(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	seedTasks(t, db, "test/scope", Reviewing)
	tasks, _, err := db.Tasks(ctx, Filter{Repo: "test/scope"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Fatalf("seeded %d tasks, want 2", len(tasks))
	}
	resolveReply(t, db, ctx, tasks[0].ID, "private reply of the sibling task")

	replies, err := db.ResolvedReplies(ctx, tasks[1].ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 0 {
		t.Fatalf("sibling task read = %q, want no rows", replies)
	}
	replies, err = db.ResolvedReplies(ctx, tasks[0].ID, 10)
	if err != nil || len(replies) != 1 {
		t.Fatalf("owner task read = %q (err=%v), want exactly its own reply", replies, err)
	}
}

// TestResolvedRepliesOverCapProbe verifies the read honours large limits so
// LoadPrivacy can probe one entry past its bound and detect over-cap
// history (fail-closed provenance).
func TestResolvedRepliesOverCapProbe(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := context.Background()
	seedTasks(t, db, "test/cap", Reviewing)
	tasks, _, err := db.Tasks(ctx, Filter{Repo: "test/cap"})
	if err != nil {
		t.Fatal(err)
	}
	const n = 70
	for i := 0; i < n; i++ {
		resolveReply(t, db, ctx, tasks[0].ID, fmt.Sprintf("synthetic private reply %d", i))
	}
	replies, err := db.ResolvedReplies(ctx, tasks[0].ID, n+1)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != n || replies[0] != fmt.Sprintf("synthetic private reply %d", n-1) {
		t.Fatalf("probe read = %d rows (newest %q), want %d rows newest first", len(replies), replies[0], n)
	}
}
