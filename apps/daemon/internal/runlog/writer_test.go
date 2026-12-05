package runlog

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

// TestLegacyRunProgressOmitsActorMetadata pins the legacy contract: progress
// events of runs without an actor identity never carry actor_id or attempt
// (the legacy attempt encodes review rounds, not actor turns), while the
// legacy lifecycle events keep projecting their existing attempt untouched.
func TestLegacyRunProgressOmitsActorMetadata(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()
	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "reviewer"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	if run.ActorID != "" || run.Attempt != 1 {
		t.Fatalf("legacy run identity: %+v", run)
	}
	// SourceSeq exercises the deduplicated sequenced progress path.
	if err := w.Trace(ctx, Entry{Type: "stdout", Action: "legacy", TokensIn: 3, TokensOut: 1, SourceSeq: 6, SourceIndex: 1}); err != nil {
		t.Fatalf("trace: %v", err)
	}
	fin := run
	fin.Status = "succeeded"
	if err := w.Finish(ctx, fin); err != nil {
		t.Fatalf("finish: %v", err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	progress := 0
	for _, event := range events {
		if event.RunID == nil || *event.RunID != run.ID {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, ok := payload["actor_id"]; ok {
			t.Fatalf("legacy %s carries actor_id: %s", event.Type, event.Payload)
		}
		switch event.Type {
		case "run.progress":
			progress++
			if _, ok := payload["attempt"]; ok {
				t.Fatalf("legacy progress carries attempt: %s", event.Payload)
			}
		case "run.started", "run.finished":
			// The legacy lifecycle attempt contract stays unchanged.
			if attempt, ok := payload["attempt"].(float64); !ok || attempt < 1 {
				t.Fatalf("legacy %s lost attempt: %s", event.Type, event.Payload)
			}
		}
	}
	if progress != 1 {
		t.Fatalf("legacy progress events = %d, want 1", progress)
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

func TestActorTurnSharesPublicLogReaderAndRunEvents(t *testing.T) {
	ctx := t.Context()
	db, task := newTestStore(t)
	root := t.TempDir()
	actor := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "pi"}
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	var log *ActorLog
	defer func() { _ = log.Close() }()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, func(created *store.ActorTurn) error {
			var err error
			log, err = PrepareActorLog(root, task, actor, created, "fix the race")
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := log.Trace(ctx, db, Entry{Type: "thinking", TokensIn: 10, Action: "check package",
		AnalysisSummary: "Compare   installed versions", Detail: map[string]string{"private": "native reasoning"}}); err != nil {
		t.Fatal(err)
	}
	command := "bash rg -n '" + strings.Repeat("component|", 30) + "AppShell' src/"
	if err := log.Trace(ctx, db, Entry{Type: "bash", Action: command}); err != nil {
		t.Fatal(err)
	}
	turn.Status, turn.Summary = store.TurnDone, "verified"
	if err := log.Finish(turn, "session", nil); err != nil {
		t.Fatal(err)
	}
	actor.SessionID = "session"
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.FinishActorTurn(&turn, actor) }); err != nil {
		t.Fatal(err)
	}
	run, err := db.Run(ctx, task.ID, turn.ID)
	if err != nil || run.Status != "done" || run.TokensIn != 10 || run.ActorID != actor.ID {
		t.Fatalf("projected run: %+v, %v", run, err)
	}
	page, err := Read(root, run, 0, 10)
	if err != nil || len(page.Entries) != 3 || !strings.Contains(string(page.Entries[0]), "native reasoning") {
		t.Fatalf("raw log: %d entries, %v", len(page.Entries), err)
	}
	if prompt, err := Prompt(root, run); err != nil || string(prompt) != "fix the race" {
		t.Fatalf("prompt log: %q, %v", prompt, err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, event := range events {
		if event.RunID != nil && *event.RunID == turn.ID {
			got = append(got, event.Type)
			if event.Type == "run.progress" {
				var progress struct {
					Type            string    `json:"type"`
					Action          string    `json:"action"`
					AnalysisSummary string    `json:"analysis_summary"`
					TS              time.Time `json:"ts"`
				}
				if err := json.Unmarshal(event.Payload, &progress); err != nil || progress.TS.IsZero() {
					t.Fatalf("unexpected SSE payload: %s (%v)", event.Payload, err)
				}
				switch progress.Type {
				case "thinking":
					if progress.AnalysisSummary != "Compare installed versions" || strings.Contains(string(event.Payload), "native reasoning") {
						t.Fatalf("unexpected SSE analysis payload: %s", event.Payload)
					}
				case "bash":
					if progress.Action != command {
						t.Fatalf("SSE lost command arguments: %q", progress.Action)
					}
				default:
					t.Fatalf("unexpected progress type: %q", progress.Type)
				}
			}
		}
	}
	if len(got) != 4 || got[0] != "run.started" || got[1] != "run.progress" || got[2] != "run.progress" || got[3] != "run.finished" {
		t.Fatalf("unexpected actor event order: %v", got)
	}
}

func TestReopenAppendsToTheSameRunFile(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()

	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "reviewer"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	if err := w.Trace(ctx, Entry{Type: "stdout", Detail: "before"}); err != nil {
		t.Fatalf("trace: %v", err)
	}
	// Hot detach: close without finishing the run row.
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// Reopen computes the same issue-scoped path Open created.
	reopened, err := Reopen(ctx, db, root, run)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.Run.ID != run.ID || reopened.Run.LogPath != run.LogPath {
		t.Fatalf("reopened run = %+v, want the same run", reopened.Run)
	}
	if err := reopened.Trace(ctx, Entry{Type: "stdout", Detail: "after", SourceSeq: 9, SourceIndex: 3}); err != nil {
		t.Fatalf("trace after reopen: %v", err)
	}
	fin := reopened.Run
	fin.Status = "done"
	if err := reopened.Finish(ctx, fin); err != nil {
		t.Fatalf("finish: %v", err)
	}
	page, err := Read(root, run, 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(page.Entries) != 3 {
		t.Fatalf("entries = %d, want append without truncation", len(page.Entries))
	}
}

func TestReopenRejectsUnsafeOrMovedLogs(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()

	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "reviewer"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// A finished run must not be reopened for appending.
	fin := run
	fin.Status = "done"
	if err := db.FinishRun(ctx, fin); err != nil {
		t.Fatal(err)
	}
	if _, err := Reopen(ctx, db, root, run); err == nil {
		t.Fatal("reopen of a finished run must fail closed")
	}
	if _, err := Reopen(ctx, db, root, fin); err == nil {
		t.Fatal("reopen of a finished run must fail closed")
	}
	// Reopen must never create a missing file.
	if err := os.Remove(run.LogPath); err != nil {
		t.Fatal(err)
	}
	if _, err := Reopen(ctx, db, root, fin); err == nil {
		t.Fatal("reopen must not create a missing log")
	}
}
