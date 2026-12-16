package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/api"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/board"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/boardipc"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intake"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webui"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/worker"
)

var version = "dev"

const eventRetention = 10000
const defaultConfigPath = "/etc/clickvibe/config.json"

func main() {
	log.SetPrefix("clickvibe-daemon: ")
	args := os.Args[1:]
	if filepath.Base(os.Args[0]) == "cv-worker" {
		args = append([]string{"worker"}, args...)
	}
	if filepath.Base(os.Args[0]) == "cv-board" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := boardipc.Run(ctx, args, os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := run(args); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(args []string) error {
	return runWithUserIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runWithUserIO(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) != 0 && args[0] == "git-deliver" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return runGitDeliver(ctx, args[1:], stdout, stderr)
	}
	if len(args) != 0 && args[0] == "shim" {
		return runShim(args[1:])
	}
	if len(args) != 0 && args[0] == "browser-qa" {
		args = append([]string{"worker"}, args...)
	}
	if len(args) >= 2 && args[0] == "worker" && args[1] == "review" {
		return review.Submit(args[2:], stderr)
	}
	if len(args) != 0 && args[0] == "worker" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return worker.CLIStreams(ctx, args[1:], os.Stdout, os.Stderr)
	}
	flags := flag.NewFlagSet("clickvibe-daemon", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage of clickvibe-daemon:")
		flags.PrintDefaults()
		fmt.Fprintln(stderr, "  user list | user reset-password <username> (see user --help)")
	}
	configPath := flags.String("config", defaultConfigPath, "daemon JSON configuration")
	status := flags.Bool("status", false, "read a status snapshot and exit")
	resume := flags.String("resume", "", "queue a reconciled task after checking the remote outcome")
	resolve := flags.String("resolve-unmerged", "", "confirm a task is unmerged and queue reconciliation")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.Arg(0) == "user" {
		if *status || *resume != "" || *resolve != "" {
			return errors.New("user commands cannot be combined with --status, --resume, or --resolve-unmerged")
		}
		return runUser(flags.Args()[1:], *configPath, stdin, stdout, stderr)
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
	return serve(cfg, *configPath, db)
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

func serve(cfg config.Config, configPath string, db *store.Store) error {
	signalCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, stopAdmission := context.WithCancel(signalCtx)
	defer stopAdmission()
	runCtx, stopExecutions := context.WithCancelCause(context.Background())
	defer stopExecutions(runner.ErrHotDetach)
	requestCtx, stopRequests := context.WithCancel(context.Background())
	defer stopRequests()
	// SIGHUP reloads hot node and repository settings; the
	// handler runs on its own bounded lifecycle channel.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	reloadDone := make(chan struct{})
	repos := service.NewRepos(cfg, db)
	client := github.New(repos.Resolve)
	client.Proxy = cfg.Proxy
	scanner := &discovery.Scanner{Source: client, Store: db}
	worktrees := &runner.Worktrees{Root: cfg.WorkRoot, StateDir: cfg.StateDir, Env: client.Environment, Proxy: cfg.Proxy}
	manager, err := worker.Listen(runCtx, worker.Options{
		Store: db, LogRoot: cfg.LogRoot, StateDir: cfg.StateDir, CIDiagnostics: client.CIDiagnosticsForBase,
	})
	if err != nil {
		return fmt.Errorf("worker control: %w", err)
	}
	defer manager.Close()
	binary, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve daemon executable for detached runners: %w", err)
	}
	piTurns := runner.NewPiTurns(cfg.MaxConcurrentPiTurns)
	agent := &runner.CLI{
		ControlTokenEnv: config.ControlTokenEnv, Proxy: cfg.Proxy, BrowserQAExecutable: binary, StateDir: cfg.StateDir,
		PiTurns: piTurns, PiInferenceRetry: true, ModelConnections: cfg.ModelConnections,
	}
	var boardHTTP http.Handler
	if cfg.BoardEnabled {
		boardService, stopHistory := board.NewWithReadHistory(db, func(repo string) bool {
			_, managed := cfg.FindRepo(repo)
			return managed
		})
		defer stopHistory()
		boardFiles := boardipc.NewServer()
		defer boardFiles.Close()
		agent.BoardSession = boardSession(boardService, boardFiles, binary)
		boardHTTP = boardService
	}
	shimRoot := filepath.Join(cfg.StateDir, "runtime")
	publisher := audit.NewPublisher(db, client, repos.Resolve, nil)
	// Durable audit redelivery (issue #454) follows the same live policy as
	// the engine's parks and the scheduler's parking: one read of the
	// committed hot baseline per wait, so a reload moves the audit schedule
	// too. The method value alone would freeze the startup snapshot, so the
	// closure re-reads the published baseline like runtime.ExternalBackoff.
	// Set exactly once here, before the Run goroutine below starts, and
	// never mutated afterwards: no writer races the dispatcher's reads.
	publisher.ExternalBackoff = func(attempt int) time.Duration {
		return repos.Baseline().ExternalBackoffDelay(attempt)
	}
	// Admission and execution stop first. Cancel any in-flight audit POST
	// and join its owner before serve returns and run closes the database.
	publishCtx, stopPublisher := context.WithCancel(context.Background())
	publisherDone := make(chan struct{})
	go func() {
		defer close(publisherDone)
		publisher.Run(publishCtx)
	}()
	defer func() {
		stopPublisher()
		<-publisherDone
	}()
	// Final admissions, feedback settlement and queue publish admission read
	// the committed hot settings under the service guard, so a reload can
	// never slip between their authorization reads and their journals.
	engine := &runner.Engine{
		Store: db, Publisher: publisher, GitHub: client, Worktrees: worktrees, Agent: agent,
		Guard: merge.New(client), SkillsDir: cfg.SkillsDir, LogRoot: cfg.LogRoot, ResolveRepo: repos.Resolve,
		LockHotSettings: repos.LockHotSettings,
		TaskEnvironment: manager.TaskEnvironment,
		Detached:        runner.NewDetachedSessions(*agent, shimRoot, binary),
		NewDriver: func(config.Role) (runner.SessionDriver, error) {
			return runner.NewSessionDriverWithCLI(*agent), nil
		},
	}
	// Review-phase CI rerun gateway (#517): wired in production with the
	// same github.Client and repo resolver as every other boundary. Inert
	// until a repo carries an enabled ci_rerun policy; see docs/design/
	// daemon.md §5.1.
	wireCIRerun(engine, client, repos.Resolve)
	gitQueue := newGitMergeQueue(db, cfg, worktrees)
	gitQueue.LogRoot = cfg.LogRoot
	gitQueue.BeginPublish = engine.BeginGitQueuePublish
	gitQueue.BeforeManagedPublish = engine.CheckQueuedReviewIssue
	// Live hot settings: checks admit under the shared node cap and the
	// lane's own cap from the committed baseline, and the check command,
	// batch size and parallel checks follow the current snapshot. The
	// publish admission serializes its final command comparison, review
	// hook and write claim under the same service guard. The standalone
	// git-deliver entry point keeps its static request-driven queue.
	gitQueue.CurrentSettings = repos.MergeQueueSettings
	gitQueue.LockHotSettings = repos.LockHotSettings
	engine.MergeQueue = gitQueue
	poller := &hitl.Poller{
		Store: db, GitHub: client, Resolve: repos.Resolve, Publisher: publisher,
		BeforeResolve: recovery.CheckTask, LockHotSettings: repos.LockHotSettings,
	}
	runtime := service.NewRuntime(repos)
	intakeService := intake.New(db, repos.Resolve)
	intakeService.ApplyTaskAction = hitl.Apply
	intakeService.LookupIssue, intakeService.Scan = client.ReadIntakeIssueForReconciliation, runtime.RequestScan
	runtime.Discover, runtime.Execute, runtime.Feedback = scanner.Scan, engine.Run, poller.Tick
	runtime.CheckReviewTakeover = engine.CheckReviewTakeover
	runtime.ObserveExternalMerge = engine.ObserveExternalMerge
	runtime.Labels = &service.LabelProjector{Client: client, Repos: repos}
	// Runtime-owned wiring: the engine's wait schedule and the scheduler's
	// parking (runtime.StartOwned) resolve through one method reading the
	// committed hot baseline, and the observe loop owns the wait-notice
	// trigger. The audit publisher's durable redelivery shares that same
	// live baseline policy through the closure wired at its construction
	// above.
	engine.DrainMode = runtime.DrainMode
	engine.ExternalBackoff = runtime.ExternalBackoff

	resumePiAdmission := agent.PiTurns.PauseAdmission()
	adopted, unattached, err := adoptRunners(ctx, runCtx, runtime, engine, shimRoot)
	if err != nil {
		stopExecutions(runner.ErrHotDetach)
		for _, execution := range adopted {
			<-execution.Done
		}
		return err
	}
	resumePiAdmission()
	runtime.Maintain = (service.Maintenance{
		Repos: repos, Worktrees: worktrees,
		CleanupRuntime: func(ctx context.Context, task store.Task) error {
			return errors.Join(manager.CleanupTask(ctx, task), cleanupTerminalShims(ctx, shimRoot, task))
		},
		RefreshSlots: func(ctx context.Context) { unattached.refresh(ctx, db) },
	}).Run
	hardStop := make(chan struct{}, 1)
	server, listening, err := controlServer(requestCtx, cfg, repos, runtime, intakeService, client.CreateIssue, func() {
		select {
		case hardStop <- struct{}{}:
		default:
		}
	}, boardHTTP)
	if err != nil {
		stopExecutions(runner.ErrHotDetach)
		for _, execution := range adopted {
			<-execution.Done
		}
		return err
	}
	intakeDone := make(chan struct{})
	go func() {
		defer close(intakeDone)
		intakeService.Run(ctx, intake.WorkerOptions{
			ResolveLead: newLeadResolver(cfg), GitHub: client, Scan: runtime.RequestScan,
			AttachmentDir: intakeAttachmentDir(cfg), DrainMode: runtime.DrainMode,
		})
	}()
	go func() {
		defer close(reloadDone)
		reloadOnSignal(ctx, hup, configPath, repos, piTurns.SetLimit, gitQueue.NotifySettingsChanged, runtime.RequestWake)
	}()
	done := runtime.StartOwned(ctx, runCtx, adopted)
	var serveErr error
	var hard bool
	select {
	case <-ctx.Done():
	case <-hardStop:
		hard = true
	case serveErr = <-listening:
	}
	stopAdmission()
	stopErr := quiesceExecution(engine, manager)
	stopRequests()
	stopCtx, cancelHTTP := context.WithTimeout(context.Background(), 5*time.Second)
	stopErr = errors.Join(stopErr, server.drain(stopCtx))
	cancelHTTP()
	if hard {
		killCtx, cancelKill := context.WithTimeout(context.Background(), 10*time.Second)
		stopErr = errors.Join(stopErr, stopRunners(killCtx, shimRoot))
		cancelKill()
		stopExecutions(context.Canceled)
	} else {
		stopExecutions(runner.ErrHotDetach)
	}
	<-done
	<-reloadDone
	<-intakeDone
	return errors.Join(serveErr, stopErr)
}

func quiesceExecution(engine *runner.Engine, manager *worker.Manager) error {
	effects := engine.StopEffects()
	workers := make(chan error, 1)
	actors := make(chan error, 1)
	go func() { workers <- manager.Drain(context.Background()) }()
	go func() { actors <- engine.QuiesceActors(context.Background()) }()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	var result error
	for effects != nil || workers != nil || actors != nil {
		select {
		case <-effects:
			effects = nil
		case err := <-workers:
			result = errors.Join(result, err)
			workers = nil
		case err := <-actors:
			result = errors.Join(result, err)
			actors = nil
		case <-timer.C:
			log.Print("hot restart is still waiting for active writes or actor commands; the daemon retains the database lock until they settle")
		}
	}
	return result
}

// reloadOnSignal validates the entire hot configuration outside the reload
// guard, then persists node capacity and publishes the resolved snapshot
// (repo caps, protection lists, queue tuning and the node queue budget) in
// one guarded ApplyHotSettings. Only after that publication does it move the
// shared Pi turn cap, wake the queue's check waiters under the committed
// settings, and wake the scheduler. Invalid settings and persistence
// failures leave the prior snapshot untouched, including the node capacity,
// repo caps, Pi turn cap and every queue/protection side effect.
func reloadOnSignal(ctx context.Context, hup <-chan os.Signal, path string, repos service.Repos, setPiLimit func(int), notifyQueue func(), wake func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-hup:
			if !ok {
				return
			}
			settings, err := config.ReloadSnapshot(path, repos.Baseline())
			if err != nil {
				log.Printf("config reload skipped, keeping active config: %v", err)
				continue
			}
			persistCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = repos.ApplyHotSettings(persistCtx, settings)
			cancel()
			if err != nil {
				log.Printf("config reload skipped, keeping active config: persist max_concurrent_tasks: %s", github.SummarizeDiagnostic(err.Error()))
				continue
			}
			setPiLimit(settings.MaxConcurrentPiTurns)
			log.Printf("config reload applied: max_concurrent_tasks=%d max_concurrent_pi_turns=%d", settings.Capacity, settings.MaxConcurrentPiTurns)
			// The queue gate re-reads the caps only when woken, so pending
			// and speculative checks must see this committed publication.
			if notifyQueue != nil {
				notifyQueue()
			}
			if wake != nil {
				wake()
			}
		}
	}
}

// createIssueFunc is the provider-neutral issue-creation port used by the control API.
type createIssueFunc = func(ctx context.Context, repo config.Repo, title, body string) (codehost.CreatedIssue, error)

func controlServer(ctx context.Context, cfg config.Config, repos service.Repos, runtime *service.Runtime, intakeService *intake.Service, createIssue createIssueFunc, requestShutdown func(), boardHTTP http.Handler) (*controlHTTP, <-chan error, error) {
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, nil, fmt.Errorf("control API TCP listener: %s", github.SummarizeDiagnostic(err.Error()))
	}
	listeners := []net.Listener{listener}
	var sourceHeader string
	if cfg.LoginProxy != nil {
		proxy, header, err := listenLoginProxy(*cfg.LoginProxy)
		if err != nil {
			_ = listener.Close()
			return nil, nil, fmt.Errorf("control API login proxy: %s", github.SummarizeDiagnostic(err.Error()))
		}
		listeners = append(listeners, proxy)
		sourceHeader = header
	}
	server := &controlHTTP{Server: &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           withBoardHTTP(newControlHandler(cfg, repos, runtime, intakeService, createIssue, requestShutdown), boardHTTP),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return api.WithLoginProxySource(ctx, conn, sourceHeader)
		},
	}, idle: make(map[net.Conn]struct{})}
	server.ConnState = server.trackConnection
	listening := make(chan error, len(listeners))
	for _, listener := range listeners {
		go func() {
			err := server.Serve(listener)
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			} else if err != nil {
				err = fmt.Errorf("control API %s listener: %s", listener.Addr().Network(), github.SummarizeDiagnostic(err.Error()))
			}
			listening <- err
		}()
	}
	return server, listening, nil
}

func newControlHandler(cfg config.Config, repos service.Repos, runtime *service.Runtime, intakeService *intake.Service, createIssue createIssueFunc, requestShutdown func()) http.Handler {
	handler := api.New(api.Options{
		Store: repos.Store, Token: cfg.ControlToken, NodeID: cfg.NodeID, Version: version, LogRoot: cfg.LogRoot,
		MaxConcurrentTasks: cfg.MaxConcurrentTasks, Backends: runner.Available,
		Wake: runtime.RequestWake, ActiveRunners: runtime.ActiveRunners,
		RequestShutdown: requestShutdown,
		Repos:           repos.All, Repo: repos.Get, RequestScan: runtime.RequestScan,
		CreateIssue:         createIssue,
		Intake:              intakeService,
		CheckReviewTakeover: runtime.CheckReviewTakeover,
		UpdateRepo: func(ctx context.Context, tx *store.Tx, repo, etag string, payload []byte) (config.Repo, string, error) {
			updated, next, err := repos.Update(ctx, tx, repo, etag, payload)
			if errors.Is(err, service.ErrInvalidConfig) {
				err = fmt.Errorf("%w: %w", api.ErrInvalid, err)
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
		// Board observation visibility (issue #484): every currently
		// configured repo from the live committed baseline, so a hot reload
		// moves it with the configuration. Local-only by construction — no
		// override reads, remote calls or scheduling I/O, and the store
		// applies the same case-insensitive membership as the board service.
		BoardObserveRepos: func() []string {
			baselines := repos.Baseline().Repos
			names := make([]string, 0, len(baselines))
			for _, repo := range baselines {
				names = append(names, repo.Repo)
			}
			return names
		},
	})
	return controlHandler(handler)
}

func controlHandler(apiHandler http.Handler) http.Handler {
	ui := webui.New()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			apiHandler.ServeHTTP(w, r)
			return
		}
		ui.ServeHTTP(w, r)
	})
}

// wireCIRerun attaches the review-phase CI rerun gateway (#517) to the
// engine. Production passes the same live github.Client and repo resolver
// every other engine boundary uses. The gateway is inert for any repository
// without an enabled ci_rerun policy (the policy check rejects before any
// request), so the shipped default configuration — no ci_rerun policy
// anywhere — preserves the original flow exactly; see docs/design/daemon.md
// §5.1 for the full state-machine guarantees.
func wireCIRerun(engine *runner.Engine, client *github.Client, resolve func(context.Context, string) (config.Repo, error)) {
	engine.CIRerun = runner.NewCIRerunGateway(client, resolve)
}
