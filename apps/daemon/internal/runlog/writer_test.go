package runlog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func newTestStore(t *testing.T) (*store.Store, store.Task) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	const repo = "ai-daming/clickvibe"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{IssueKey: repo + "#42", Repo: repo, IssueNumber: 42, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("seed task: tasks=%v err=%v", tasks, err)
	}
	return db, tasks[0]
}

func TestNormalizeEntry(t *testing.T) {
	e := normalize(Entry{Type: " stdout ", Detail: map[string]string{"line": "hi"}})
	if e.Type != "stdout" {
		t.Fatalf("type = %q", e.Type)
	}
	if e.TS.IsZero() {
		t.Fatal("expected TS default")
	}
	blank := normalize(Entry{TS: time.Unix(1, 0).UTC()})
	if blank.Type != "message" {
		t.Fatalf("blank type = %q", blank.Type)
	}
	if !blank.TS.Equal(time.Unix(1, 0).UTC()) {
		t.Fatal("existing TS should be preserved (UTC)")
	}
}

func TestRunLifecycleConsistency(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()

	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "lead"}, "#42 fix the race")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	if run.ID == 0 || run.LogPath == "" {
		t.Fatal("run not indexed")
	}
	if run.PromptPath == "" {
		t.Fatal("prompt path not recorded")
	}
	for _, p := range []string{run.LogPath, run.PromptPath} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("run file %q must be private: %v", p, err)
		}
	}
	if err := w.Trace(ctx, Entry{Type: "stdout", Detail: "hello", TokensIn: 10, TokensOut: 2}); err != nil {
		t.Fatalf("trace: %v", err)
	}
	fin := run
	fin.Status = "succeeded"
	fin.Summary = "done"
	fin.TokensIn, fin.TokensOut = 10, 2
	if err := w.Finish(ctx, fin); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := w.Trace(ctx, Entry{Type: "stdout"}); err == nil {
		t.Fatal("trace after finish should fail")
	}
	// Raw entries on disk survive.
	page, err := Read(root, run, 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("entries = %d", len(page.Entries))
	}
	// Lifecycle + trace events recorded in the store.
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, event := range events {
		if event.RunID != nil && *event.RunID == run.ID {
			got = append(got, event.Type)
		}
	}
	if len(got) != 3 || got[0] != "run.started" || got[1] != "run.progress" || got[2] != "run.finished" {
		t.Fatalf("unexpected run event order: %v", got)
	}
}

func TestTraceEventFailureKeepsFileOpen(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()
	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "worker"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	// A cancelled context must not corrupt the file; resource still closable.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_ = w.Trace(cctx, Entry{Type: "stderr", Detail: "boom"})
	fin := run
	fin.Status = "failed"
	if err := w.Finish(ctx, fin); err != nil {
		t.Fatalf("finish despite trace failure: %v", err)
	}
	page, err := Read(root, run, 0, 10)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("raw line should persist, got %d", len(page.Entries))
	}
}
