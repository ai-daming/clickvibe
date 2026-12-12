package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerIdentityUpgradeLeavesOldAssignmentsUnlinked(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.db")
	database, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	task := seedClaimTask(t, database, "org/project", 1, time.Now())
	if err := database.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&Actor{ID: "w-legacy", TaskID: task.ID, Role: "worker", Label: "fixture"}); err != nil {
			return err
		}
		_, err := tx.Exec(`DROP INDEX worker_history; DROP INDEX one_open_worker_assignment;
			ALTER TABLE task_actors DROP COLUMN worker_identity; PRAGMA user_version=29;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	actor, err := database.Actor(ctx, task.ID, "w-legacy")
	if err != nil || actor.WorkerIdentity != "" || actor.Label != "fixture" {
		t.Fatalf("legacy actor: %+v %v", actor, err)
	}
}

func TestWorkerIdentityAcrossIssuesAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.db")
	database, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	first := seedClaimTask(t, database, "org/project", 1, time.Now())
	second := seedClaimTask(t, database, "org/project", 2, time.Now())
	other := seedClaimTask(t, database, "org/other", 1, time.Now())
	actor := Actor{ID: "w-first", Role: "worker", TaskID: first.ID, Label: "experiment", WorkerIdentity: "W-123"}
	if err := database.Change(ctx, func(tx *Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		actor.State, actor.LastSummary = ActorClosed, "found a simpler approach"
		return tx.SaveActor(&actor)
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	for _, task := range []Task{other, second} {
		entries, err := database.WorkerRoster(ctx, task.ID, WorkerFilter{})
		if err != nil || (task.ID == other.ID && len(entries) != 0) || (task.ID == second.ID && (len(entries) != 1 || entries[0].Identity != actor.WorkerIdentity || entries[0].Summary != "")) {
			t.Fatalf("roster for %s: %+v %v", task.Repo, entries, err)
		}
	}
	if err := database.Change(ctx, func(tx *Tx) error { return tx.CheckWorkerRecall(other.Repo, actor.WorkerIdentity) }); err == nil {
		t.Fatal("unexpected cross-project recall")
	}
	returned := Actor{ID: "w-returned", TaskID: second.ID, Role: "worker", WorkerIdentity: actor.WorkerIdentity}
	if err := database.Change(ctx, func(tx *Tx) error {
		if err := tx.CheckWorkerRecall(second.Repo, actor.WorkerIdentity); err != nil {
			return err
		}
		return tx.CreateActor(&returned)
	}); err != nil {
		t.Fatal(err)
	}
	duplicate := Actor{ID: "w-duplicate", TaskID: first.ID, Role: "worker", WorkerIdentity: actor.WorkerIdentity}
	if err := database.Change(ctx, func(tx *Tx) error { return tx.CreateActor(&duplicate) }); err == nil {
		t.Fatal("concurrent assignments for one identity")
	}
	if entries, err := database.WorkerRoster(ctx, first.ID, WorkerFilter{}); err != nil || len(entries) != 0 {
		t.Fatalf("busy worker in roster: %+v %v", entries, err)
	}
	history, err := database.WorkerHistory(ctx, second.ID, returned.ID, WorkerFilter{})
	if err != nil || len(history) != 2 || history[0].Issue != 2 || history[1].Issue != 1 || history[1].Label != actor.Label || history[1].Summary != "" {
		t.Fatalf("history: %+v %v", history, err)
	}
	detail, err := database.WorkerHistory(ctx, second.ID, returned.ID, WorkerFilter{Assignment: history[1].Assignment})
	if err != nil || len(detail) != 1 || detail[0].Summary != actor.LastSummary {
		t.Fatalf("history detail: %+v %v", detail, err)
	}
	if _, err := database.WorkerHistory(ctx, first.ID, actor.ID, WorkerFilter{}); err == nil {
		t.Fatal("closed actor retained history access")
	}
	for _, tc := range []struct {
		filter WorkerFilter
		want   int
	}{
		{WorkerFilter{Since: actor.CreatedAt.Format(time.DateOnly), Until: returned.CreatedAt.Format(time.DateOnly), Offset: 1}, 1},
		{WorkerFilter{Since: returned.CreatedAt.Add(time.Hour).Format(time.RFC3339)}, 0},
		{WorkerFilter{Repo: other.Repo}, 0},
		{WorkerFilter{Search: "SIMPLER"}, 1},
	} {
		items, err := database.WorkerHistory(ctx, second.ID, returned.ID, tc.filter)
		if err != nil || len(items) != tc.want {
			t.Fatalf("filter %+v: %+v %v", tc.filter, items, err)
		}
	}
	if _, err := database.WorkerHistory(ctx, second.ID, returned.ID, WorkerFilter{Since: "invalid"}); err == nil {
		t.Fatal("invalid date accepted")
	}
}

func TestWorkerPromotionOwnership(t *testing.T) {
	ctx := t.Context()
	database, err := Open(filepath.Join(t.TempDir(), "daemon.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	task := seedClaimTask(t, database, "org/project", 1, time.Now())
	other := seedClaimTask(t, database, "org/project", 2, time.Now())
	for _, id := range []string{"one", "two"} {
		if err := database.Change(ctx, func(tx *Tx) error {
			return tx.CreateActor(&Actor{ID: "w-" + id, Role: "worker", TaskID: task.ID, WorkerIdentity: "W-" + id})
		}); err != nil {
			t.Fatal(err)
		}
		if err := database.RecommendWorker(ctx, other.ID, "W-"+id, "not my collaborator"); err == nil {
			t.Fatal("unrelated lead")
		}
		if err := database.RecommendWorker(ctx, task.ID, "W-"+id, "helpful"); err != nil {
			t.Fatal(err)
		}
		if err := database.EditWorkerProfile(ctx, task.ID, "w-"+id, "name", "林川"); err == nil {
			t.Fatal("named before approval")
		}
		items, err := database.WorkerRecommendations(ctx, "pending", 0)
		if err != nil || len(items) != 1 {
			t.Fatalf("pending: %+v %v", items, err)
		}
		if err := database.DecideWorker(ctx, items[0].ID, "approved"); err != nil {
			t.Fatal(err)
		}
		if err := database.DecideWorker(ctx, items[0].ID, "declined"); err == nil {
			t.Fatal("overwrote decision")
		}
		if err := database.EditWorkerProfile(ctx, task.ID, "w-"+id, "intro", "early"); err == nil {
			t.Fatal("intro before naming")
		}
	}
	if err := database.EditWorkerProfile(ctx, task.ID, "w-one", "name", "林川"); err != nil {
		t.Fatal(err)
	}
	if err := database.EditWorkerProfile(ctx, task.ID, "w-two", "name", "林川"); err == nil {
		t.Fatal("duplicate name")
	}
	if err := database.EditWorkerProfile(ctx, task.ID, "w-one", "intro", "支付"); err != nil {
		t.Fatal(err)
	}
	for _, identity := range []string{"林川", "W-one"} {
		profile, err := database.WorkerProfile(ctx, other.ID, identity)
		if err != nil || profile.Identity != "W-one" || profile.Intro != "支付" {
			t.Fatalf("profile %+v %v", profile, err)
		}
	}
}
