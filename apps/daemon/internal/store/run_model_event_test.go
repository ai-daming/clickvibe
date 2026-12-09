package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// modelResolvedPayload is the directed contract for the durable
// run.model_resolved SSE event: the run-scoped envelope fields plus the
// resolved model, with actor projection metadata on actor turns.
type modelResolvedPayload struct {
	RunID   int64  `json:"run_id"`
	TaskID  string `json:"task_id"`
	Role    string `json:"role"`
	Model   string `json:"model"`
	ActorID string `json:"actor_id"`
	Attempt int    `json:"attempt"`
	Label   string `json:"label"`
}

func readModelResolvedEvents(t *testing.T, db *Store, after int64) []Event {
	t.Helper()
	events, _, resync, err := db.Events(t.Context(), after)
	if err != nil {
		t.Fatal(err)
	}
	if resync {
		t.Fatal("unexpected run.model_resolved stream resync")
	}
	var resolved []Event
	for _, event := range events {
		if event.Type == "run.model_resolved" {
			resolved = append(resolved, event)
		}
	}
	return resolved
}

func requireSingleModelResolved(t *testing.T, events []Event, taskID string, want modelResolvedPayload) {
	t.Helper()
	if len(events) != 1 {
		t.Fatalf("expected exactly one run.model_resolved event, got %d", len(events))
	}
	event := events[0]
	if event.TaskID != taskID || event.RunID == nil || *event.RunID != want.RunID {
		t.Fatalf("run.model_resolved envelope mismatch: task=%s run=%v", event.TaskID, event.RunID)
	}
	var got modelResolvedPayload
	if err := json.Unmarshal(event.Payload, &got); err != nil {
		t.Fatalf("decode run.model_resolved payload %s: %v", event.Payload, err)
	}
	if got != want {
		t.Fatalf("run.model_resolved payload: got %+v, want %+v (%s)", got, want, event.Payload)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(event.Payload, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["status"] != nil || (want.ActorID == "" && fields["actor_id"] != nil) ||
		(want.Label == "" && fields["label"] != nil) {
		t.Fatalf("unexpected metadata in run.model_resolved: %s", event.Payload)
	}
}

func requireRunFinished(t *testing.T, event Event, want Run) {
	t.Helper()
	var got struct {
		Run
		RunID int64 `json:"run_id"`
	}
	if err := json.Unmarshal(event.Payload, &got); err != nil {
		t.Fatal(err)
	}
	if event.Type != "run.finished" || event.TaskID != want.TaskID || event.RunID == nil ||
		*event.RunID != want.ID || got.RunID != want.ID || got.ID != want.ID || got.TaskID != want.TaskID ||
		got.ActorID != want.ActorID || got.Role != want.Role || got.Status != want.Status ||
		got.Model != want.Model || got.TokensIn != want.TokensIn || got.TokensOut != want.TokensOut {
		t.Fatalf("run.finished event = %+v %s, want run %+v", event, event.Payload, want)
	}
}

func TestRunModelResolvedEvent(t *testing.T) {
	t.Run("standalone", func(t *testing.T) {
		ctx := t.Context()
		db := openTestStore(t, 100)
		seedTasks(t, db, "test/run-model", Running)
		tasks, _, err := db.Tasks(ctx, Filter{})
		if err != nil || len(tasks) < 2 {
			t.Fatalf("seeded tasks = %v, %v", tasks, err)
		}
		task := tasks[0]

		started, err := db.StartLoggedRun(ctx, Run{TaskID: task.ID, Role: "worker", Backend: "pi"}, func(run *Run) error {
			run.LogPath = "run.jsonl"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		_, cursor, _, err := db.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}

		// The default sentinel never resolves and never publishes.
		if unchanged, err := db.ResolveRunModel(ctx, started, "default"); err != nil || unchanged != "" {
			t.Fatalf("sentinel resolve: model=%q, %v", unchanged, err)
		}
		if events := readModelResolvedEvents(t, db, cursor); len(events) != 0 {
			t.Fatalf("sentinel published run.model_resolved: %d events", len(events))
		}

		wrongTask := started
		wrongTask.TaskID = tasks[1].ID
		if _, err := db.ResolveRunModel(ctx, wrongTask, "wrong-task-model"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("resolve with wrong task identity: %v", err)
		}

		resolved, err := db.ResolveRunModel(ctx, started, "gpt-fixture")
		if err != nil || resolved != "gpt-fixture" {
			t.Fatalf("resolve: model=%q, %v", resolved, err)
		}
		requireSingleModelResolved(t, readModelResolvedEvents(t, db, cursor), task.ID,
			modelResolvedPayload{RunID: started.ID, TaskID: task.ID, Role: "worker", Model: "gpt-fixture", Attempt: 1})

		// Duplicate and stale snapshots keep the stored model and cannot double
		// publish.
		if dup, err := db.ResolveRunModel(ctx, started, "gpt-fixture"); err != nil || dup != "gpt-fixture" {
			t.Fatalf("duplicate resolve: model=%q, %v", dup, err)
		}
		stale := Run{ID: started.ID, TaskID: task.ID, Role: "worker"}
		if late, err := db.ResolveRunModel(ctx, stale, "claude-late"); err != nil || late != "gpt-fixture" {
			t.Fatalf("stale snapshot resolve: model=%q, %v", late, err)
		}
		if events := readModelResolvedEvents(t, db, cursor); len(events) != 1 {
			t.Fatalf("run.model_resolved double publish: %d events", len(events))
		}

		// The event is additive: the run lifecycle history is intact.
		all, _, _, err := db.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		startedSeen := false
		for _, event := range all {
			if event.Type == "run.started" && event.RunID != nil && *event.RunID == started.ID {
				startedSeen = true
			}
		}
		if !startedSeen {
			t.Fatal("run.model_resolved displaced run.started")
		}

		if err := db.RecordRunProgress(ctx, started, "reviewing", 13, 8, nil); err != nil {
			t.Fatal(err)
		}
		_, beforeFinish, _, err := db.Events(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		started.Status, started.TokensIn, started.TokensOut = "done", 10, 21
		if err := db.FinishRun(ctx, started); err != nil {
			t.Fatal(err)
		}
		events, _, _, err := db.Events(ctx, beforeFinish)
		if err != nil || len(events) != 1 {
			t.Fatalf("standalone completion events = %+v, %v", events, err)
		}
		started.Model, started.TokensIn = "gpt-fixture", 13
		requireRunFinished(t, events[0], started)
	})

	t.Run("actor", func(t *testing.T) {
		ctx := t.Context()
		db := openTestStore(t, 100)
		seedTasks(t, db, "test/actor-model", Running)
		tasks, _, err := db.Tasks(ctx, Filter{})
		if err != nil {
			t.Fatal(err)
		}
		task := tasks[0]
		worker := Actor{ID: "w-model", TaskID: task.ID, Role: "worker", Label: "fix-crash", Backend: "codex"}
		turn := ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}
		if err := db.Change(ctx, func(tx *Tx) error {
			if err := tx.CreateActor(&worker); err != nil {
				return err
			}
			return tx.StartActorTurn(&turn, nil)
		}); err != nil {
			t.Fatal(err)
		}
		_, cursor, _, err := db.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}

		// The default sentinel leaves the actor unresolved and publishes nothing.
		var sentinel string
		if err := db.Change(ctx, func(tx *Tx) error {
			var err error
			sentinel, err = tx.ResolveActorModel(turn, "default")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if sentinel != "" {
			t.Fatalf("sentinel resolve: %q", sentinel)
		}
		if events := readModelResolvedEvents(t, db, cursor); len(events) != 0 {
			t.Fatalf("sentinel published run.model_resolved: %d events", len(events))
		}

		// Resolve live against the running turn.
		var live string
		if err := db.Change(ctx, func(tx *Tx) error {
			var err error
			live, err = tx.ResolveActorModel(turn, "gpt-fixture")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if live != "gpt-fixture" {
			t.Fatalf("live resolve: %q", live)
		}
		requireSingleModelResolved(t, readModelResolvedEvents(t, db, cursor), task.ID,
			modelResolvedPayload{RunID: turn.ID, TaskID: task.ID, Role: "worker", Model: "gpt-fixture",
				ActorID: worker.ID, Attempt: 1, Label: "fix-crash"})
		if actor, err := db.Actor(ctx, task.ID, worker.ID); err != nil || actor.Model != "gpt-fixture" {
			t.Fatalf("actor model: %+v, %v", actor, err)
		}

		// A duplicate report on the same running turn cannot double publish.
		if err := db.Change(ctx, func(tx *Tx) error {
			_, err := tx.ResolveActorModel(turn, "gpt-fixture")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if events := readModelResolvedEvents(t, db, cursor); len(events) != 1 {
			t.Fatalf("duplicate run.model_resolved: %d events", len(events))
		}

		// A second turn keeps the stored model; later observations publish
		// nothing new.
		worker.State, worker.SessionID = ActorIdle, "thread"
		turn.Status, turn.Summary = TurnDone, "done"
		if err := db.Change(ctx, func(tx *Tx) error { return tx.FinishActorTurn(&turn, worker) }); err != nil {
			t.Fatal(err)
		}
		second := ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "steer"}
		if err := db.Change(ctx, func(tx *Tx) error { return tx.StartActorTurn(&second, nil) }); err != nil {
			t.Fatal(err)
		}
		events, _, _, err := db.Events(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		inherited := false
		for _, event := range events {
			if event.Type == "run.started" && event.RunID != nil && *event.RunID == second.ID {
				var started Run
				if err := json.Unmarshal(event.Payload, &started); err != nil || started.Model != "gpt-fixture" {
					t.Fatalf("resumed run.started lost known model: %s, %v", event.Payload, err)
				}
				inherited = true
			}
		}
		if !inherited {
			t.Fatal("missing run.started for the second turn")
		}
		if err := db.Change(ctx, func(tx *Tx) error {
			_, err := tx.ResolveActorModel(turn, "finished-turn-model")
			return err
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("resolve from prior actor turn while successor is active: %v", err)
		}
		var late string
		if err := db.Change(ctx, func(tx *Tx) error {
			var err error
			late, err = tx.ResolveActorModel(second, "claude-late")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if late != "gpt-fixture" {
			t.Fatalf("second turn resolve: %q", late)
		}
		if events := readModelResolvedEvents(t, db, cursor); len(events) != 1 {
			t.Fatalf("second turn republished run.model_resolved: %d events", len(events))
		}
	})
}

func TestRunModelResolutionRollsBackOnPublicationFailure(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 100)
	seedTasks(t, db, "test/model-rollback", Running)
	tasks, _, err := db.Tasks(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := db.StartLoggedRun(ctx, Run{TaskID: tasks[0].ID, Role: "reviewer", Model: "default"}, func(run *Run) error {
		run.LogPath = "run.jsonl"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, cursor, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER fail_model_event BEFORE INSERT ON api_events
		WHEN NEW.type = 'run.model_resolved' BEGIN SELECT RAISE(ABORT, 'fixture publication failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ResolveRunModel(ctx, run, "gpt-fixture"); err == nil || !strings.Contains(err.Error(), "fixture publication failure") {
		t.Fatalf("resolution returned %v, want event insert failure", err)
	}
	stored, err := db.Run(ctx, run.TaskID, run.ID)
	if err != nil || stored.Model != "default" {
		t.Fatalf("publication failure changed persisted model: %q, %v", stored.Model, err)
	}
	events, latest, resync, err := db.Events(ctx, cursor)
	if err != nil || len(events) != 0 || latest != cursor || resync {
		t.Fatalf("publication failure advanced the stream: events=%v latest=%d resync=%v err=%v", events, latest, resync, err)
	}
}
