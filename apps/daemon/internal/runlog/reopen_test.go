package runlog

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestReopenFramedRunTraceAfterProgressFailure(t *testing.T) {
	ctx := t.Context()
	db, task := newTestStore(t)
	root := t.TempDir()
	writer, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "reviewer"}, "")
	if err != nil {
		t.Fatal(err)
	}
	run := writer.Run
	old := Entry{Type: "stdout", Detail: "old", SourceSeq: 9, TS: time.Now()}
	gap := Entry{Type: "stdout", Action: "item.updated", Detail: "gap", TokensIn: 11, SourceSeq: 9, SourceIndex: 4, TS: old.TS.Add(time.Second)}
	if err := writer.Trace(ctx, old); err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if err := db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(query)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Fail the public effect after the cursor statement, so the SQLite
	// transaction has to roll back while the prior file append survives.
	exec(`CREATE TRIGGER fail_progress BEFORE INSERT ON api_events
		WHEN NEW.type='run.progress' BEGIN SELECT RAISE(ABORT, 'injected progress failure'); END`)
	if err := writer.Trace(ctx, gap); err == nil || !strings.Contains(err.Error(), "injected progress failure") {
		t.Fatalf("progress failure = %v", err)
	}
	exec("DROP TRIGGER fail_progress")
	assertProgressCount(t, db, run.ID, 1)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	before := traceBytes(t, run.LogPath)
	if !bytes.Contains(before, []byte(`"detail":"gap"`)) {
		t.Fatalf("failed progress lost its raw trace: %s", before)
	}

	reopened, err := Reopen(ctx, db, root, run)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	old.TS = gap.TS // replayed timestamps fall within the public delta throttle
	if err := reopened.Trace(ctx, old); err != nil {
		t.Fatal(err)
	}
	replayConcurrently(t, func() error { return reopened.Trace(ctx, gap) })
	if after := traceBytes(t, run.LogPath); !bytes.Equal(before, after) {
		t.Fatalf("replay changed complete raw history: %s", after)
	}
	assertProgressCount(t, db, run.ID, 2)
	stored, err := db.Run(ctx, task.ID, run.ID)
	if err != nil || stored.LastAction != gap.Action || stored.TokensIn != gap.TokensIn {
		t.Fatalf("run progress did not catch up: %+v, %v", stored, err)
	}
	fresh := Entry{Type: "stdout", Detail: "fresh", SourceSeq: 10}
	replayConcurrently(t, func() error { return reopened.Trace(ctx, fresh) })
	assertProgressCount(t, db, run.ID, 3)
	if after := traceBytes(t, run.LogPath); !bytes.HasPrefix(after, before) || bytes.Count(after, []byte(`"detail":"fresh"`)) != 1 {
		t.Fatalf("concurrent fresh trace appended more than once or changed history: %s", after)
	}
}

func TestResumeFramedActorTraceAfterInterruptedCheckpoint(t *testing.T) {
	for _, role := range []string{"worker", "lead"} {
		t.Run(role, func(t *testing.T) {
			ctx := t.Context()
			db, task := newTestStore(t)
			root := t.TempDir()
			actor := store.Actor{ID: "worker-1", TaskID: task.ID, Role: role, Label: role, Backend: "pi"}
			if role == "lead" {
				actor.ID = store.LeadActorID(task.ID)
			}
			turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
			var log *ActorLog
			if err := db.Change(ctx, func(tx *store.Tx) error {
				if err := tx.CreateActor(&actor); err != nil {
					return err
				}
				return tx.StartActorTurn(&turn, func(created *store.ActorTurn) error {
					var err error
					log, err = PrepareActorLog(root, task, actor, created, "prompt")
					return err
				})
			}); err != nil {
				t.Fatal(err)
			}
			trace := (*ActorLog).Trace
			if role == "lead" {
				trace = (*ActorLog).TracePrivate
			}
			entry := Entry{Type: "stdout", Detail: "raw only", Action: "activity", TokensIn: 7, SourceSeq: 9, SourceIndex: 4}
			interrupted, cancel := context.WithCancel(ctx)
			cancel()
			if err := trace(log, interrupted, db, entry); err != nil {
				t.Fatal(err)
			}
			if err := log.Close(); err != nil {
				t.Fatal(err)
			}
			before := traceBytes(t, turn.LogPath)
			assertProgressCount(t, db, turn.ID, 0)

			resumed, err := ResumeActorLog(root, task, actor, &turn)
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			replayConcurrently(t, func() error { return trace(resumed, ctx, db, entry) })
			if after := traceBytes(t, turn.LogPath); !bytes.Equal(before, after) {
				t.Fatalf("resumed actor rewrote raw history: %s", after)
			}
			stored, err := db.ActiveActorTurn(ctx, task.ID, actor.ID)
			if err != nil || stored.TokensIn != 7 {
				t.Fatalf("checkpoint did not catch up: %+v, %v", stored, err)
			}
			if role == "lead" {
				if err := resumed.Trace(ctx, db, entry); err != nil {
					t.Fatal(err)
				}
				assertProgressCount(t, db, turn.ID, 0)
			} else {
				assertProgressCount(t, db, turn.ID, 1)
			}
		})
	}
}

func TestResumeFramedTracePreservesHistoryAndRecoversTail(t *testing.T) {
	ctx := t.Context()
	root, task, actor, turn := resumeFixture(t)
	const history = "{\"type\":\"old\"}\n{\"source_seq\":9}\n{\"source_seq\":9}\n"
	// A valid JSON value without the newline is also an incomplete record.
	const suffix = `{"source_seq":9,"source_index":4}`
	if err := os.WriteFile(turn.LogPath, []byte(history+suffix), 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := ResumeActorLog(root, task, actor, turn)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	ctx, cancel := context.WithCancel(ctx)
	cancel() // no store fixture needed for raw-only writes
	for _, entry := range []Entry{
		{SourceSeq: 9},
		{SourceSeq: 9, SourceIndex: 4},
		{SourceSeq: 9, SourceIndex: 4},
		{Detail: "legacy"},
		{Detail: "legacy"},
	} {
		if err := resumed.Trace(ctx, nil, entry); err != nil {
			t.Fatal(err)
		}
	}
	after := traceBytes(t, turn.LogPath)
	if !bytes.HasPrefix(after, []byte(history)) {
		t.Fatalf("complete history changed: %s", after)
	}
	lines := bytes.Split(bytes.TrimSuffix(after, []byte("\n")), []byte("\n"))
	if len(lines) != 6 {
		t.Fatalf("expected historical duplicates, new index and both unframed rows: %s", after)
	}
	for _, line := range lines {
		if !json.Valid(line) {
			t.Fatalf("not a complete JSON record: %s", line)
		}
	}
	turn.ID++
	next, err := PrepareActorLog(root, task, actor, turn, "")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := next.Trace(ctx, nil, Entry{SourceSeq: 9, SourceIndex: 4}); err != nil {
		t.Fatal(err)
	}
	if other := traceBytes(t, turn.LogPath); !bytes.Contains(other, []byte(`"source_index":4`)) {
		t.Fatalf("another turn dropped the same identity: %s", other)
	}
}

func TestResumeFramedTraceRejectsUnsafeLogs(t *testing.T) {
	for _, kind := range []string{"corrupt", "oversized", "missing", "fifo", "symlink", "escape"} {
		t.Run(kind, func(t *testing.T) {
			root, task, actor, turn := resumeFixture(t)
			path := turn.LogPath
			var before []byte
			switch kind {
			case "corrupt":
				before = []byte("{\"source_seq\":9}\ncorrupt-secret-fixture\npartial")
			case "oversized":
				before = bytes.Repeat([]byte(" "), maxRawLineBytes+1)
			default:
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if before != nil {
				if err := os.WriteFile(path, before, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch kind {
			case "fifo":
				err = syscall.Mkfifo(path, 0600)
			case "symlink":
				err = os.Symlink(turn.PromptPath, path)
			case "escape":
				dir := filepath.Dir(path)
				moved := filepath.Join(t.TempDir(), "moved")
				if err := os.Rename(dir, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(moved, filepath.Base(path)), []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(moved, dir)
			}
			if err != nil {
				t.Fatal(err)
			}
			if log, err := ResumeActorLog(root, task, actor, turn); err == nil {
				_ = log.Close()
				t.Fatalf("resumed unsafe %s trace", kind)
			} else if strings.Contains(err.Error(), "corrupt-secret-fixture") || strings.ContainsAny(err.Error(), "\r\n") {
				t.Fatalf("unsafe error: %q", err)
			}
			if before != nil && !bytes.Equal(traceBytes(t, path), before) {
				t.Fatal("failed recovery modified the trace")
			}
		})
	}
}

func replayConcurrently(t *testing.T, replay func() error) {
	t.Helper()
	var calls sync.WaitGroup
	for range 8 {
		calls.Go(func() {
			if err := replay(); err != nil {
				t.Errorf("replay: %v", err)
			}
		})
	}
	calls.Wait()
}

func traceBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertProgressCount(t *testing.T, db *store.Store, run int64, want int) {
	t.Helper()
	events, _, _, err := db.Events(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Type == "run.progress" && event.RunID != nil && *event.RunID == run {
			count++
		}
	}
	if count != want {
		t.Fatalf("run.progress count = %d, want %d", count, want)
	}
}
