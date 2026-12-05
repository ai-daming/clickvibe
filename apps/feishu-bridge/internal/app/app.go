// Package app assembles and supervises the clickvibe-feishu runtime:
// Feishu WebSocket listeners (durable admission callback), the durable
// inbound inbox loop, the outbox delivery loop, the dynamic root reaction
// delivery loop, the intake pipeline and one bridge consumer per daemon
// node. Everything shuts down gracefully on context cancellation
// (SIGINT/SIGTERM).
package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/responder"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Tunable loop parameters. Context-aware and bounded everywhere.
const (
	inboxPollInterval = 500 * time.Millisecond
	inboxBatchLimit   = 64
	outboxPollEvery   = 1 * time.Second
	outboxBatchLimit  = 32
	sendTimeout       = 30 * time.Second
	scanTimeout       = 15 * time.Second
	discoverTimeout   = 20 * time.Second
	// Allow admitted operations to settle for 29s, then reserve 1s for
	// cancellation within the systemd unit's 30s stop budget.
	shutdownGrace  = 29 * time.Second
	postCancelWait = 1 * time.Second

	// Dynamic root reaction delivery runs on its own supervised loop with
	// the same polling/batch conventions as the outbox; reactionPersistGrace
	// bounds the detached persistence window used to record a landed write's
	// outcome (completion or uncertainty) at shutdown.
	reactionPollEvery    = 1 * time.Second
	reactionBatchLimit   = 32
	reactionPersistGrace = 5 * time.Second
)

// App owns every runtime dependency of one bridge process.
type App struct {
	Config *config.Config
	Store  *store.Store
	Bridge *bridge.Service
	Intake *intake.Service
	// Bots maps configured bot name -> Feishu transport client.
	Bots map[string]*feishu.Client
	// Nodes maps daemon node id -> client, one per configured daemon node;
	// these are the per-node stream consumers handed to bridge.RunNode.
	Nodes map[string]*daemonclient.Client
	// Routing maps canonical lower-case owner/repo -> owning daemon client
	// (daemonclient.Discover output). It feeds both scan delivery and the
	// repo-keyed bridge.Service.Owners routing table.
	Routing map[string]*daemonclient.Client
	Logger  *slog.Logger

	// grace, when positive, overrides shutdownGrace. It is an unexported
	// injection point (no mutable global) so tests can exercise the drain
	// deadline with a tiny budget.
	grace time.Duration
	// nowFn, when set, overrides the digest scheduler's clock. It is an
	// unexported injection point so tests can pin or move time without
	// flakes at window boundaries.
	nowFn func() time.Time
}

func (a *App) logger() *slog.Logger {
	if a.Logger != nil {
		return a.Logger
	}
	return slog.Default()
}

// now is the digest scheduler's clock; production reads wall time once per
// check and dispatch gates re-read it, so a clock that moves between the
// card POST and the fallback gate is honored exactly once more.
func (a *App) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn()
	}
	return time.Now()
}

// graceBudget returns the effective cooperative drain deadline.
func (a *App) graceBudget() time.Duration {
	if a.grace > 0 {
		return a.grace
	}
	return shutdownGrace
}

// Run boots the service and drains admitted work when ctx is cancelled or a
// worker fails. Workers have a bounded period to exit.
func Run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer db.Close()

	// Restart safety: anything that was mid-promotion becomes unknown and
	// gets a durable admin alert before any traffic is processed.
	recovered, err := db.RecoverPromotions(ctx)
	if err != nil {
		return fmt.Errorf("recover promotions: %w", err)
	}
	if recovered > 0 {
		logger.Info("recovered in-flight promotions as unknown", "count", recovered)
	}

	bots := make(map[string]*feishu.Client, len(cfg.Bots))
	for name, bot := range cfg.Bots {
		bots[name] = feishu.New(feishu.Options{
			AppID:     bot.AppID,
			AppSecret: bot.AppSecret,
			Domain:    bot.Domain,
			OpenID:    bot.OpenID,
		})
	}

	unknown, err := db.ListIntakes(ctx, store.IntakePromotionUnknown)
	if err != nil {
		return fmt.Errorf("list unknown promotions: %w", err)
	}
	pipeline := newIntake(cfg, db, bots)
	for _, in := range unknown {
		// Route by the intake's ORIGINAL bot/chat pair, never by repo: the
		// chat may have been re-routed to another repo since, and using that
		// route would page the NEW chat's approvers for an old repo alert.
		route, ok := cfg.Route(in.Bot, in.ChatID)
		if !ok || !strings.EqualFold(strings.TrimSpace(route.Repo), strings.ToLower(strings.TrimSpace(in.Repo))) {
			logger.Error("unknown promotion without a matching original route",
				"intake", in.ID, "bot", in.Bot, "repo", in.Repo)
			continue
		}
		if err := intake.EnqueuePromotionUnknown(ctx, db, route, in, nil); err != nil {
			return fmt.Errorf("enqueue promotion alert for %s: %w", in.ID, err)
		}
	}
	if len(unknown) > 0 {
		logger.Info("queued durable admin alerts for unknown promotions", "count", len(unknown))
	}

	// Daemon ownership: probe every node and build the repo routing map.
	clients := make(map[string]*daemonclient.Client, len(cfg.Daemons))
	for _, d := range cfg.Daemons {
		clients[d.NodeID] = daemonclient.New(d.NodeID, d.BaseURL, d.Token, nil)
	}
	dctx, cancelDiscover := context.WithTimeout(ctx, discoverTimeout)
	routing, err := daemonclient.Discover(dctx, clients)
	cancelDiscover()
	if err != nil {
		return fmt.Errorf("discover daemon nodes: %w", err)
	}
	for _, route := range cfg.Routes {
		if routing[lowerRepo(route.Repo)] == nil {
			return fmt.Errorf("route %s/%s has no owning daemon node", route.Bot, route.ChatID)
		}
	}

	// bridge.Service.Owners is repo-keyed routing (see daemonclient.Discover);
	// the per-node stream consumers live in a.Nodes.
	bridgeSvc := newBridgeService(cfg, db, routing, logger)
	a := &App{
		Config:  &cfg,
		Store:   db,
		Bridge:  bridgeSvc,
		Intake:  pipeline,
		Bots:    bots,
		Nodes:   clients,
		Routing: routing,
		Logger:  logger,
	}
	return a.run(ctx)
}

// newIntake builds the intake pipeline from configuration.
func newIntake(cfg config.Config, db *store.Store, bots map[string]*feishu.Client) *intake.Service {
	// PassEnv whitelists the runtime env keys the installed Pi
	// package needs: the provider credentials and the purpose-specific agent
	// state dir (auth). App/daemon tokens are never forwarded.
	agent := intake.NewPiAgent(intake.PiOptions{
		Model:            cfg.IntakeAgent.Model,
		WorkCacheDir:     cfg.IntakeAgent.WorkCacheDir,
		SkillsDir:        cfg.SkillsDir,
		Timeout:          time.Duration(cfg.IntakeAgent.TimeoutSeconds) * time.Second,
		FetchMinInterval: time.Duration(cfg.IntakeAgent.FetchMinIntervalSeconds) * time.Second,
		PassEnv:          []string{"ZAI_API_KEY", "ZAI_CODING_CN_API_KEY", "PI_CODING_AGENT_DIR"},
	})
	return intake.New(intake.Options{
		Store:              db,
		Routes:             cfg.Routes,
		AttachmentDir:      cfg.AttachmentDir,
		MaxAttachmentBytes: int64(cfg.MaxAttachmentMB) << 20,
		Debounce:           time.Duration(cfg.IntakeDebounceMS) * time.Millisecond,
		Agent:              agent,
		GitHub:             intake.NewGH(),
		// Download fetches resources with the SELECTED bot's transport
		// client; the map itself is never handed across the boundary.
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			client := bots[bot]
			if client == nil {
				return feishu.Attachment{}, fmt.Errorf("intake download: unknown bot %q", bot)
			}
			return client.Download(ctx, messageID, res, dest, maxBytes)
		},
	})
}

// run starts all workers and waits for shutdown. Two context scopes are
// used: the admission context is parent-derived and cancels immediately on
// SIGTERM or the first worker failure (stop accepting new Feishu events and
// new SSE frames); the operation context is detached from the parent via
// context.WithoutCancel and is cancelled only when the grace budget expires
// or after every worker has finished, so already-admitted durable work
// (inbox/outbox items, intake promotion, SSE event + cursor writes) can
// settle, including its durable SQL acks. The first worker failure is
// preserved and returned after shutdown completes.
func (a *App) run(ctx context.Context) error {
	admission, cancelAdmission := context.WithCancel(ctx)
	defer cancelAdmission()
	operation, cancelOperation := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelOperation()

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		firstOp error
	)
	fail := func(what string, err error) {
		if err == nil || admission.Err() != nil {
			return
		}
		mu.Lock()
		if firstOp == nil {
			firstOp = fmt.Errorf("%s: %w", what, err)
		}
		mu.Unlock()
		a.logger().Error("worker failed", "worker", what, "error", err)
		cancelAdmission()
	}
	spawn := func(what string, fn func(drain, op context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := fn(admission, operation)
			if err == nil && admission.Err() == nil {
				// A worker exiting cleanly while the service is still running
				// is unexpected; treat it as a failure so supervision restarts
				// the process instead of silently losing a pipeline stage.
				err = fmt.Errorf("worker exited unexpectedly while service is running")
			}
			if err != nil && admission.Err() == nil {
				fail(what, err)
			}
		}()
	}

	// Feishu listeners: durable admission only, no external calls. Listen
	// runs on the admission context so the WebSocket subscription stops
	// accepting events immediately on drain; the SDK cancels the dispatch
	// context it hands the callback, and onMessage rejects any in-flight
	// configured event without success-acking it.
	for name := range a.Config.Bots {
		botName := name
		spawn("feishu-listener:"+botName, func(drain, _ context.Context) error {
			return a.listenBot(drain, botName)
		})
	}
	spawn("inbox", func(drain, op context.Context) error {
		return a.runInboxCtx(drain, op, func(err error) { fail("inbox", err) })
	})
	spawn("outbox", a.runOutboxCtx)
	spawn("reactions", a.runRootReactions)
	spawn("intake", a.Intake.RunDrain)
	// runAttentionDigest (issue #242): one supervised stage, only when the
	// optional top-level attention_reminder policy is enabled.
	if digestEnabled(a.Config) {
		spawn("attention-digest", a.runAttentionDigest)
	}
	// runAttentionDashboard (issue #243): one supervised stage, only when a
	// route enables attention_dashboard.
	if dashboardEnabled(a.Config) {
		spawn("attention-dashboard", a.runAttentionDashboard)
	}
	for _, d := range a.Config.Daemons {
		node := d
		spawn("bridge-node:"+node.NodeID, func(drain, op context.Context) error {
			return a.Bridge.RunDrain(drain, op, a.Nodes[node.NodeID])
		})
	}

	<-admission.Done()
	a.logger().Info("shutting down")
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(a.graceBudget()):
		a.logger().Warn("graceful drain deadline exceeded; cancelling in-flight operations",
			"grace", a.graceBudget())
		// Synchronously signal operation cancellation on the deadline; never
		// wait unboundedly for a worker to notice.
		cancelOperation()
		select {
		case <-done:
		case <-time.After(postCancelWait):
			a.logger().Error("workers did not stop after operation cancellation")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	return firstOp
}

func lowerRepo(repo string) string {
	return strings.ToLower(strings.TrimSpace(repo))
}

// newBridgeService assembles the bridge service for production: the
// bound-thread front-desk responder runs over the intake Pi engine with the
// configured model and the configured report-file whitelist
// (front_desk_report_dirs; empty disables report file reading). The
// responder is the ONLY path natural-language messages take — a nil
// responder would consume them conservatively without writes — so production
// always wires it here.
func newBridgeService(cfg config.Config, db *store.Store, routing map[string]*daemonclient.Client,
	logger *slog.Logger) *bridge.Service {
	return &bridge.Service{
		Config:    &cfg,
		Store:     db,
		Owners:    routing,
		Responder: responder.New(cfg.IntakeAgent.Model, cfg.FrontDeskReportDirs),
		Logger:    logger,
	}
}
