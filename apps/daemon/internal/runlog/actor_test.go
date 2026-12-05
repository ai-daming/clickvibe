package runlog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

// TestActorTurnEventsCarryActorMetadata verifies the actual persisted event
// payloads for a non-first actor turn: run.started, run.resumed, run.progress
// (written once through normal logging and once through resumed logging) and
// run.finished all carry actor_id and attempt = TurnIndex, replay
// deduplication still drops stale frames, and the raw log keeps every entry.
func TestActorTurnEventsCarryActorMetadata(t *testing.T) {
	ctx := t.Context()
	db, task := newTestStore(t)
	root := t.TempDir()
	actor := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "pi"}
	finish := func(turn *store.ActorTurn, summary string) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			lead, err := tx.Actor(turn.TaskID, turn.ActorID)
			if err != nil {
				return err
			}
			lead.State = store.ActorIdle
			turn.Status, turn.Summary = store.TurnDone, summary
			return tx.FinishActorTurn(turn, lead)
		})
	}
	// First turn: establishes the ancestry the second turn resumes from.
	first := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&first, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if err := finish(&first, "first"); err != nil {
		t.Fatal(err)
	}

	// Second (non-first) turn: normal logging starts it, resumed logging
	// continues it the way a daemon restart adoption would.
	second := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "steer"}
	var log *ActorLog
	defer func() { _ = log.Close() }()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.StartActorTurn(&second, func(created *store.ActorTurn) error {
			var err error
			log, err = PrepareActorLog(root, task, actor, created, "second prompt")
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	if second.TurnIndex != 2 || second.ResumedFrom == nil || *second.ResumedFrom != first.ID {
		t.Fatalf("second turn ancestry: index=%d resumed=%v", second.TurnIndex, second.ResumedFrom)
	}
	if err := log.Trace(ctx, db, Entry{Type: "stdout", Action: "normal", TokensIn: 5, TokensOut: 1}); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	resumed, err := ResumeActorLog(root, task, actor, &second)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	log = resumed
	if err := resumed.Trace(ctx, db, Entry{Type: "message", Action: "resumed", SourceSeq: 4, SourceIndex: 2}); err != nil {
		t.Fatal(err)
	}
	// A stale replayed frame must stay on the raw log but never publish
	// another progress event.
	if err := resumed.Trace(ctx, db, Entry{Type: "message", Action: "stale", SourceSeq: 3, SourceIndex: 1}); err != nil {
		t.Fatal(err)
	}
	second.Status, second.Summary, second.TokensIn, second.TokensOut = store.TurnDone, "second", 5, 1
	if err := resumed.Finish(second, "session-2", []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := finish(&second, "second"); err != nil {
		t.Fatal(err)
	}

	projected, err := db.Run(ctx, task.ID, second.ID)
	if err != nil || projected.ActorID != actor.ID || projected.Attempt != 2 {
		t.Fatalf("projected run lost actor metadata: %+v (%v)", projected, err)
	}
	page, err := Read(root, projected, 0, 100)
	if err != nil || len(page.Entries) != 4 {
		t.Fatalf("raw log entries = %d (%v)", len(page.Entries), err)
	}
	if !strings.Contains(string(page.Entries[2]), "\"source_seq\":3") {
		t.Fatalf("raw log dropped the replayed frame: %s", page.Entries[2])
	}

	type wirePayload struct {
		ID          int64  `json:"id"`
		RunID       int64  `json:"run_id"`
		ActorID     string `json:"actor_id"`
		Attempt     int    `json:"attempt"`
		Action      string `json:"action"`
		Status      string `json:"status"`
		ResumedFrom *int64 `json:"resumed_from"`
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	byType := map[string]wirePayload{}
	for _, event := range events {
		if event.RunID == nil || *event.RunID != second.ID {
			continue
		}
		var payload wirePayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("event %s payload: %v", event.Type, err)
		}
		if payload.RunID != second.ID || payload.ActorID != actor.ID || payload.Attempt != 2 {
			t.Fatalf("%s lost actor metadata: %s", event.Type, event.Payload)
		}
		// Only lifecycle payloads embed the full run projection (with id).
		if event.Type != "run.progress" && payload.ID != second.ID {
			t.Fatalf("%s lost the run identity: %s", event.Type, event.Payload)
		}
		order = append(order, event.Type)
		byType[event.Type] = payload
	}
	if len(order) != 5 || order[0] != "run.started" || order[1] != "run.resumed" ||
		order[2] != "run.progress" || order[3] != "run.progress" || order[4] != "run.finished" {
		t.Fatalf("unexpected actor event order: %v", order)
	}
	if byType["run.resumed"].ResumedFrom == nil || *byType["run.resumed"].ResumedFrom != first.ID {
		t.Fatalf("run.resumed lost ancestry: %s", order[1])
	}
	if byType["run.finished"].Status != "done" {
		t.Fatalf("run.finished status: %s", order[4])
	}
	// The first progress was recorded through the normal writer, the second
	// through the resumed writer; the stale replay published no third event.
	var progressActions []string
	for _, event := range events {
		if event.RunID == nil || *event.RunID != second.ID || event.Type != "run.progress" {
			continue
		}
		progressActions = append(progressActions, byTypeAction(event.Payload))
	}
	if len(progressActions) != 2 || progressActions[0] != "normal" || progressActions[1] != "resumed" {
		t.Fatalf("unexpected progress actions: %v", progressActions)
	}
}

func byTypeAction(payload json.RawMessage) string {
	var decoded struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return ""
	}
	return decoded.Action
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
