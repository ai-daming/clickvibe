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
	"strconv"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/api"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var version = "dev"

func main() {
	log.SetPrefix("clickvibe-daemon: ")
	if err := run(os.Args[1:]); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(args []string) error {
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
		if err := cfg.ControlAPI.ValidateStartup(); err != nil {
			return err
		}
		if err := cfg.ValidateSkills(); err != nil {
			return err
		}
	}
	db, err := store.Open(cfg.Database, cfg.ControlAPI.EventRetention)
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
	runs, err := db.Runs(ctx, "", true)
	if err != nil {
		return err
	}
	type process struct {
		store.Run
		Alive bool `json:"alive"`
	}
	processes := make([]process, 0, len(runs))
	for _, run := range runs {
		processes = append(processes, process{Run: run, Alive: recovery.IsLive(ctx, run)})
	}
	reconcile := make([]store.Task, 0)
	for _, task := range tasks {
		if task.State == store.Reconcile {
			reconcile = append(reconcile, task)
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"node_id": cfg.NodeID, "tasks": tasks, "processes": processes, "reconcile": reconcile,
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
	scanner := &discovery.Scanner{Source: client, Store: db}
	engine := &runner.Engine{
		Store: db, GitHub: client, Worktrees: &runner.Worktrees{Root: cfg.WorkRoot, Env: client.Environment},
		Agent: &runner.CLI{ControlTokenEnv: cfg.ControlAPI.TokenEnv},
		Guard: merge.New(client), SkillsDir: cfg.SkillsDir, ResolveRepo: repos.Resolve,
	}
	poller := &hitl.Poller{
		Store: db, GitHub: client, Resolve: repos.Resolve, APIEnabled: cfg.ControlAPI.Enabled,
		BeforeResolve: func(ctx context.Context, id string) error {
			return db.Change(ctx, func(tx *store.Tx) error {
				return recovery.CheckTask(ctx, tx, id)
			})
		},
	}
	runtime := service.NewRuntime(repos)
	runtime.Discover, runtime.Execute, runtime.Feedback = scanner.Scan, engine.Run, poller.Tick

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
	var stopErr error
	if server != nil {
		stopErr = server.Shutdown(stopCtx)
	}
	select {
	case <-done:
	case <-stopCtx.Done():
		stopErr = errors.Join(stopErr, errors.New("daemon workers did not stop before the shutdown deadline"))
	}
	return errors.Join(serveErr, stopErr)
}

func controlServer(ctx context.Context, cfg config.Config, repos service.Repos, runtime *service.Runtime) (*http.Server, <-chan error, error) {
	if !cfg.ControlAPI.Enabled {
		return nil, nil, nil
	}
	addr := net.JoinHostPort(cfg.ControlAPI.Host, strconv.Itoa(cfg.ControlAPI.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("control API: %w", err)
	}
	handler := api.New(api.Options{
		Store: repos.Store, Token: cfg.ControlAPI.Token, NodeID: cfg.NodeID, Version: version,
		Workers: cfg.Workers, Backends: runner.Available,
		Repos: repos.All, Repo: repos.Get, RequestScan: runtime.RequestScan,
		UpdateRepo: func(ctx context.Context, tx *store.Tx, repo, etag string, payload []byte) (config.Repo, string, error) {
			updated, next, err := repos.Update(ctx, tx, repo, etag, payload)
			if errors.Is(err, service.ErrInvalidConfig) {
				err = fmt.Errorf("%w: %v", api.ErrInvalid, err)
			}
			return updated, next, err
		},
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, payload []byte) (store.Task, error) {
			if action == "resume" || action == "resolve_unmerged" {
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
