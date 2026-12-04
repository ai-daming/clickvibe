package runlog

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func resumeFixture(t *testing.T) (string, store.Task, store.Actor, *store.ActorTurn) {
	t.Helper()
	root := t.TempDir()
	task := store.Task{ID: "task-1", Repo: "test/actors", IssueNumber: 1}
	actor := store.Actor{ID: "task-1:lead", TaskID: task.ID, Role: "lead", Label: "lead"}
	turn := &store.ActorTurn{ID: 7, TaskID: task.ID, ActorID: actor.ID, Status: store.TurnRunning, StartedAt: time.Now().UTC()}
	log, err := PrepareActorLog(root, task, actor, turn, "seed prompt")
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if turn.LogPath == "" {
		t.Fatal("PrepareActorLog did not set the persisted log path")
	}
	return root, task, actor, turn
}

func TestResumeActorLogAppendsWithoutTruncating(t *testing.T) {
	root, task, actor, turn := resumeFixture(t)
	if err := os.WriteFile(turn.LogPath, []byte("{\"seq\":1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := ResumeActorLog(root, task, actor, turn)
	if err != nil {
		t.Fatal(err)
	}
	// Append through a separate O_APPEND handle the way an adopted turn's
	// next trace would; the resumed handle must not have truncated the file.
	appendFile, err := os.OpenFile(turn.LogPath, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appendFile.WriteString("{\"seq\":2}\n"); err != nil {
		t.Fatal(err)
	}
	appendFile.Close()
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(turn.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"seq\":1}\n{\"seq\":2}\n" {
		t.Fatalf("resume disturbed existing log content: %q", string(data))
	}
	if want := filepath.Join(root, "test__actors", "issue-1", "run-7-lead.ndjson"); turn.LogPath != want {
		t.Fatalf("unexpected log path %q, want %q", turn.LogPath, want)
	}
}

func TestResumeActorLogRejectsMismatchedPath(t *testing.T) {
	root, task, actor, turn := resumeFixture(t)
	saved := turn.LogPath
	turn.LogPath = filepath.Join(t.TempDir(), "elsewhere.ndjson")
	if _, err := ResumeActorLog(root, task, actor, turn); err == nil {
		t.Fatal("expected mismatched persisted path to be rejected")
	}
	turn.LogPath = saved
	// A non-running turn must not be resumed.
	turn.Status = store.TurnDone
	if _, err := ResumeActorLog(root, task, actor, turn); err == nil {
		t.Fatal("expected finished turn to be rejected")
	}
}

func TestResumeActorLogAppendsNewContent(t *testing.T) {
	root, task, actor, turn := resumeFixture(t)
	if err := os.WriteFile(turn.LogPath, []byte("{\"seq\":1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := ResumeActorLog(root, task, actor, turn)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a trace appended by the adopted turn.
	f, err := os.OpenFile(turn.LogPath, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"seq\":2}\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(turn.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"seq\":1}\n{\"seq\":2}\n" {
		t.Fatalf("log content changed across resume: %q", string(data))
	}
}

func TestActorLogTraceForwardsSourceSequence(t *testing.T) {
	root := t.TempDir()
	seed := store.Task{Repo: "test/actors", IssueKey: "test/actors#1", IssueNumber: 1, State: store.Queued, CreatedAt: time.Now().UTC()}
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, seed.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, seed.Repo, now, []store.Task{seed}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{seed.Repo})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	actor := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Label: "lead"}
	var log *ActorLog
	var turn *store.ActorTurn
	err = db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		turn = &store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
		return tx.StartActorTurn(turn, func(t *store.ActorTurn) error {
			var err error
			log, err = PrepareActorLog(root, task, actor, t, "seed")
			return err
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	resumed, err := ResumeActorLog(root, task, actor, turn)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if err := resumed.Trace(ctx, db, Entry{Type: "message", Action: "tests", SourceSeq: 3, SourceIndex: 2}); err != nil {
		t.Fatalf("trace with source sequence: %v", err)
	}
	// A stale replayed frame (seq 2 below the recorded watermark) must be
	// dropped by the dedup instead of re-recording progress.
	if err := resumed.Trace(ctx, db, Entry{Type: "message", Action: "stale", SourceSeq: 2, SourceIndex: 1}); err != nil {
		t.Fatalf("stale trace must be ignored, not fail: %v", err)
	}
	fresh, err := db.ActorTurns(ctx, task.ID, actor.ID)
	if err != nil || len(fresh) != 1 {
		t.Fatalf("actor turns: %v (%d)", err, len(fresh))
	}
	if fresh[0].LastAction != "tests" {
		t.Fatalf("last action %q, want the non-stale trace action", fresh[0].LastAction)
	}
}
