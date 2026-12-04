package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/api"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/worker"
)

var version = "dev"

const eventRetention = 10000

func main() {
	log.SetPrefix("clickvibe-daemon: ")
	args := os.Args[1:]
	if filepath.Base(os.Args[0]) == "cv-worker" {
		args = append([]string{"worker"}, args...)
	}
	if err := run(args); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 0 && args[0] == "worker" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return worker.CLI(ctx, args[1:], os.Stdout)
	}
	flags := flag.NewFlagSet("clickvibe-daemon", flag.ContinueOnError)
	configPath := flags.String("config", "/etc/clickvibe/config.json", "daemon JSON configuration")
	status := flags.Bool("status", false, "read a status snapshot and exit")
	resume := flags.String("resume", "", "queue a reconciled task after checking the remote outcome")
	resolve := flags.String("resolve-unmerged", "", "confirm a task is unmerged and queue reconciliation")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || (*status && (*resume != "" || *resolve != "")) || (*resume != "" && *resolve != "") {
		return errors.New("use at most one of --status, --resume, --resolve-unmerged")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if *status {
		return printStatus(cfg)
	}
	if *resume == "" && *resolve == "" {
		if err := cfg.ValidateStartup(); err != nil {
			return err
		}
		if err := cfg.ValidateSkills(); err != nil {
			return err
		}
	}
	db, err := store.Open(cfg.Database, eventRetention)
	if err != nil {
		return err
	}
	defer db.Close()
	if *resume != "" {
		return offlineAction(db, *resume, "resume")
	}
	if *resolve != "" {
		return offlineAction(db, *resolve, "resolve_unmerged")
	}
	return serve(cfg, db)
}

func printStatus(cfg config.Config) error {
	db, err := store.OpenReadOnly(cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil {
		return err
	}
	runs, err := db.Runs(ctx, "", false)
	if err != nil {
		return err
	}
	type process struct {
		store.Run
		Alive bool `json:"alive"`
	}
	processes := make([]process, 0)
	runsByTask := make(map[string][]store.Run)
	for _, run := range runs {
		runsByTask[run.TaskID] = append(runsByTask[run.TaskID], run)
		if run.Status == "starting" || run.Status == "running" {
			processes = append(processes, process{Run: run, Alive: recovery.IsLive(ctx, run)})
		}
	}
	runTrees := make(map[string][]store.RunNode, len(runsByTask))
	for taskID, records := range runsByTask {
		runTrees[taskID] = store.BuildRunTree(records)
	}
	reconcile := make([]store.Task, 0)
	for _, task := range tasks {
		if task.State == store.Reconcile {
			reconcile = append(reconcile, task)
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"node_id": cfg.NodeID, "tasks": tasks, "processes": processes, "reconcile": reconcile, "run_trees": runTrees,
	})
}

func offlineAction(db *store.Store, taskID, action string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var task store.Task
	err := db.Change(ctx, func(tx *store.Tx) error {
		if err := recovery.CheckTask(ctx, tx, taskID); err != nil {
			return err
		}
		var err error
		task, err = hitl.Apply(ctx, tx, taskID, action, "cli", []byte("{}"))
		return err
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(task)
}

func serve(cfg config.Config, db *store.Store) error {
	signalCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(signalCtx)
	defer cancel()
	if err := recovery.Startup(ctx, db); err != nil {
		return err
	}
	repos := service.Repos{Config: cfg, Store: db}
	client := github.New(repos.Resolve)
	client.Proxy = cfg.Proxy
	scanner := &discovery.Scanner{Source: client, Store: db}
	worktrees := &runner.Worktrees{Root: cfg.WorkRoot, Env: client.Environment, Proxy: cfg.Proxy}
	agent := &runner.CLI{ControlTokenEnv: config.ControlTokenEnv, Proxy: cfg.Proxy}
	manager, err := worker.Listen(ctx, worker.Options{
		Store: db, LogRoot: cfg.LogRoot,
	})
	if err != nil {
		return fmt.Errorf("worker control: %w", err)
	}
	defer manager.Close()
	// Milestone audit comments are dispatched asynchronously off the task
	// lifecycle: a stalled GitHub POST must never delay a review→merge
	// transition, confirmMerge's return, or a reconcile pause. Review and
	// merged milestones queue durably in SQLite (surviving saturation and
	// restarts), reconcile pauses use the bounded closure queue with the
	// observer as its retry path. The dispatcher runs on daemon lifetime
	// (detached from per-turn contexts) and is drained with a bounded wait
	// before serve returns, so the store below is not raced by an in-flight
	// audit claim on shutdown; durable rows the bound does not reach stay
	// pending for the next daemon. The repo resolver rehydrates a pending
	// row's stored slug into the live repo configuration at send time — a
	// local config read, never a remote call.
	dispatcher := audit.NewDispatcher(ctx, &audit.Publisher{Store: db, GitHub: client, Resolve: repos.Resolve}, 0)
	defer func() {
		if err := dispatcher.Close(); err != nil {
			log.Printf("clickvibe audit dispatch: bounded shutdown expired, unattempted milestones stay pending in the store for restart recovery: %v", err)
		}
	}()
	engine := &runner.Engine{
		Store: db, GitHub: client, Worktrees: worktrees, Agent: agent,
		Guard: merge.New(client), SkillsDir: cfg.SkillsDir, LogRoot: cfg.LogRoot, ResolveRepo: repos.Resolve,
		Audit:           dispatcher,
		TaskEnvironment: manager.TaskEnvironment,
		NewDriver: func(config.Role) (runner.SessionDriver, error) {
			return runner.NewSessionDriverWithCLI(*agent), nil
		},
	}
	poller := &hitl.Poller{
		Store: db, GitHub: client, Resolve: repos.Resolve,
		BeforeResolve: recovery.CheckTask,
		// Same daemon-owned dispatcher as the engine: the startup/scheduler
		// recovery note enqueues on the one bounded audit queue, so a held
		// GitHub POST never holds back this observer tick or another
		// eligible attention behind it (see hitl.Poller.Audit).
		Audit: dispatcher,
	}
	runtime := service.NewRuntime(repos)
	runtime.Discover, runtime.Execute, runtime.Feedback = scanner.Scan, engine.Run, poller.Tick
	runtime.Maintain = (service.Maintenance{Repos: repos, Worktrees: worktrees}).Run

	server, listening, err := controlServer(ctx, cfg, repos, runtime)
	if err != nil {
		return err
	}
	done := runtime.Start(ctx)
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-listening:
	}
	cancel()
	stopCtx, stopTimeout := context.WithTimeout(context.Background(), 55*time.Second)
	defer stopTimeout()
	stopErr := server.Shutdown(stopCtx)
	select {
	case <-done:
	case <-stopCtx.Done():
		stopErr = errors.Join(stopErr, errors.New("daemon workers did not stop before the shutdown deadline"))
	}
	return errors.Join(serveErr, stopErr)
}

func controlServer(ctx context.Context, cfg config.Config, repos service.Repos, runtime *service.Runtime) (*http.Server, <-chan error, error) {
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, nil, fmt.Errorf("control API: %w", err)
	}
	handler := api.New(api.Options{
		Store: repos.Store, Token: cfg.ControlToken, NodeID: cfg.NodeID, Version: version, LogRoot: cfg.LogRoot,
		MaxConcurrentTasks: cfg.MaxConcurrentTasks, Backends: runner.Available,
		Repos: repos.All, Repo: repos.Get, RequestScan: runtime.RequestScan,
		UpdateRepo: func(ctx context.Context, tx *store.Tx, repo, etag string, payload []byte) (config.Repo, string, error) {
			updated, next, err := repos.Update(ctx, tx, repo, etag, payload)
			if errors.Is(err, service.ErrInvalidConfig) {
				err = fmt.Errorf("%w: %v", api.ErrInvalid, err)
			}
			return updated, next, err
		},
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, payload []byte) (store.Task, error) {
			checkProcess := action == "resume" || action == "resolve_unmerged"
			if action == "cancel" {
				current, err := tx.Task(id)
				if err != nil {
					return store.Task{}, err
				}
				checkProcess = current.State == store.Reconcile
			}
			if checkProcess {
				if err := recovery.CheckTask(ctx, tx, id); err != nil {
					return store.Task{}, err
				}
			}
			task, err := hitl.Apply(ctx, tx, id, action, "control_api", payload)
			if errors.Is(err, hitl.ErrInvalid) {
				err = fmt.Errorf("%w: %v", api.ErrInvalid, err)
			}
			return task, err
		},
		Stats: func(ctx context.Context, window time.Duration) (any, error) {
			return repos.Store.Statistics(ctx, time.Now().UTC().Add(-window))
		},
	})
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	listening := make(chan error, 1)
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		listening <- err
	}()
	return server, listening, nil
}
