package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestReturningWorkerCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	manager := newTestManager(t, t.TempDir())
	database := manager.opts.Store
	root := manager.opts.LogRoot
	repo := config.Repo{Repo: "org/example", Roles: config.Roles{Lead: config.Role{Backend: "pi"}, Worker: config.Role{Backend: "pi"}}}
	now := time.Now()
	if _, err := database.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := database.CommitDiscovery(ctx, repo.Repo, now, []store.Task{
		{IssueKey: "org/example#1", Repo: repo.Repo, IssueNumber: 1, State: store.Merged, CreatedAt: now},
		{IssueKey: "org/example#2", Repo: repo.Repo, IssueNumber: 2, State: store.Running, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := database.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 2 {
		t.Fatalf("tasks: %d %v", len(tasks), err)
	}
	first, current := tasks[0], tasks[1]
	if first.IssueNumber == 2 {
		first, current = current, first
	}
	previous := store.Actor{TaskID: first.ID, ID: "w-previous", WorkerIdentity: "W-123", Role: "worker", Label: "old"}
	if err := database.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&previous); err != nil {
			return err
		}
		previous.State, previous.LastSummary = store.ActorClosed, "支付回调"
		if _, err := tx.Exec(`INSERT INTO actor_turns(task_id,actor_id,turn_index,trigger_kind,status,log_path,started_at) VALUES(?,?,1,'initial','done',?,1)`, first.ID, previous.ID, filepath.Join(root, "past.ndjson")); err != nil {
			return err
		}
		return tx.SaveActor(&previous)
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "past.ndjson"), []byte(`{"type":"old"}`), 0600); err != nil {
		t.Fatal(err)
	}
	workspace := runner.Workspace{Dir: filepath.Join(root, "current")}
	starts := make(chan runner.SessionConfig, 2)
	controller := runner.NewTaskController(runner.ControllerConfig{
		Task: current, Store: database, Repo: repo, Workspace: workspace, LogRoot: root, LeadPrompt: "fixture",
		NewDriver: func(config.Role) (runner.SessionDriver, error) {
			return &recordingDriver{starts: starts, events: make(chan runner.SessionEvent)}, nil
		},
		CreateWorker: func(ctx context.Context, id string) (runner.Workspace, error) {
			dir := filepath.Join(root, id)
			return runner.Workspace{Dir: dir}, os.Mkdir(dir, 0700)
		},
	})
	leadEnv, cleanup, err := manager.TaskEnvironment(ctx, current, workspace, controller)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	controller.SetLeadEnv(leadEnv)
	done := make(chan error, 1)
	go func() { _, err := controller.Run(ctx); done <- err; close(done) }()
	defer func() { cancel(); <-done }()
	launch := func() runner.SessionConfig {
		t.Helper()
		select {
		case cfg := <-starts:
			return cfg
		case err := <-done:
			t.Fatalf("controller exited: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return runner.SessionConfig{}
	}
	run := func(result any, args ...string) {
		t.Helper()
		var output bytes.Buffer
		if err := CLI(ctx, args, &output); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if err := json.Unmarshal(output.Bytes(), result); err != nil {
			t.Fatal(err)
		}
	}
	leadEnv = launch().Env
	useTaskEnvironment(t, leadEnv)
	deny := func(args ...string) {
		t.Helper()
		var output bytes.Buffer
		if err := CLI(ctx, args, &output); err == nil {
			t.Fatalf("unexpected access: %v: %s", args, output.String())
		}
	}
	deny("session", "log", "1")
	var roster []store.WorkerAssignment
	run(&roster, "roster", "--search", "支付")
	if len(roster) != 1 || roster[0].Issue != 1 {
		t.Fatalf("roster: %+v", roster)
	}
	brief := filepath.Join(root, "brief")
	if err := os.WriteFile(brief, []byte("next assignment"), 0600); err != nil {
		t.Fatal(err)
	}
	var status runner.WorkerStatus
	run(&status, "spawn", "--label", "new", "--task-file", brief, "--identity", roster[0].Identity)
	worker := launch()
	if status.Identity != previous.WorkerIdentity || worker.Env["CLICKVIBE_WORKER_HOME"] != database.WorkerHome(previous.WorkerIdentity) {
		t.Fatalf("unexpected identity: %+v", status)
	}
	var receipt map[string]any
	run(&receipt, "recommend", status.Identity, "--reason", "解决了问题")
	items, err := database.WorkerRecommendations(ctx, "pending", 0)
	if err != nil || len(items) != 1 {
		t.Fatalf("recommendations %v %v", items, err)
	}
	if err := database.DecideWorker(ctx, items[0].ID, "approved"); err != nil {
		t.Fatal(err)
	}
	deny("name", "not chosen by Worker")
	useTaskEnvironment(t, worker.Env)
	run(&receipt, "name", "林川")
	run(&receipt, "intro", "我喜欢研究支付")
	var interests []store.WorkerAssignment
	run(&interests, "history", "--search", "我喜欢研究")
	if len(interests) != 0 {
		t.Fatal("public bio counted as work experience")
	}
	for _, socket := range []string{worker.Env[envSocket], ""} {
		t.Setenv(envSocket, socket)
		deny("history", "W-other")
		deny("history", status.Identity)
		deny("recommend", status.Identity, "--reason", "self")
		deny("session", "log", "2")
		var history []store.WorkerAssignment
		run(&history, "history")
		if len(history) != 2 || history[0].Issue != 2 || history[1].Issue != 1 || history[1].State != store.Merged {
			t.Fatalf("history: %+v", history)
		}
		run(&history, "history", "--repo", repo.Repo, "--search", "回调", "--issue", "1")
		if len(history) != 1 || history[0].Summary != "" {
			t.Fatalf("filtered history %+v", history)
		}
		run(&history, "history", "show", history[0].Assignment)
		if len(history) != 1 || history[0].Summary != "支付回调" {
			t.Fatalf("detail %+v", history)
		}
		var sessions []store.WorkerSession
		run(&sessions, "session", "list", "--issue", "1")
		if len(sessions) != 1 || sessions[0].RunID != 1 {
			t.Fatalf("sessions %+v", sessions)
		}
		var output bytes.Buffer
		if err := CLI(ctx, []string{"session", "log", "1"}, &output); err != nil || output.String() != `{"type":"old"}` {
			t.Fatalf("log %q %v", output.String(), err)
		}
		if err := CLI(ctx, []string{"session", "log", "999"}, &output); err == nil {
			t.Fatal("unavailable log")
		}
	}
	useTaskEnvironment(t, leadEnv)
	var profile store.WorkerProfile
	run(&profile, "profile", "林川")
	if profile.Identity != status.Identity || profile.Intro != "我喜欢研究支付" {
		t.Fatalf("profile: %+v", profile)
	}
	run(&roster, "history", status.Identity, "--assignment", previous.ID)
	if len(roster) != 1 || roster[0].Summary != "支付回调" {
		t.Fatalf("resume %+v", roster)
	}
}
