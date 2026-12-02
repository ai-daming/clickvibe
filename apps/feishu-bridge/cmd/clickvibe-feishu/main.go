// Command clickvibe-feishu is the ClickVibe Feishu bridge: a single static
// Go binary that runs the Feishu <-> GitHub <-> Daemon pipeline described in
// docs/design/feishu-bridge.md.
//
// Usage:
//
//	clickvibe-feishu --config /etc/clickvibe/feishu-bridge.json   # run the service
//	clickvibe-feishu --config ... --status                        # read-only snapshot
//	clickvibe-feishu --config ... --resolve-promotion ID --issue owner/repo#N
//	clickvibe-feishu --config ... --resolve-promotion ID --reopen
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/app"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
)

var version = "dev"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// Never leak secret-looking attribute values through the
			// default logger.
			switch a.Key {
			case "token", "secret", "app_secret", "authorization":
				return slog.String(a.Key, "REDACTED")
			}
			return a
		},
	}))
	slog.SetDefault(logger)
	if err := run(os.Args[1:], logger); err != nil {
		logger.Error("clickvibe-feishu: " + err.Error())
		os.Exit(1)
	}
}

func run(args []string, logger *slog.Logger) error {
	flags := flag.NewFlagSet("clickvibe-feishu", flag.ContinueOnError)
	configPath := flags.String("config", "/etc/clickvibe/feishu-bridge.json", "bridge JSON configuration")
	status := flags.Bool("status", false, "print a read-only status snapshot and exit")
	resolvePromotion := flags.String("resolve-promotion", "", "resolve an intake in promotion_unknown after manual check")
	issue := flags.String("issue", "", "confirm the intake created this issue (with --resolve-promotion)")
	reopen := flags.Bool("reopen", false, "return the intake to collecting instead of committing an issue (with --resolve-promotion)")
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *showVersion {
		fmt.Println("clickvibe-feishu " + version)
		return nil
	}
	// Bare --issue / --reopen without --resolve-promotion is a flag mistake:
	// fail BEFORE touching config, secrets or the service store.
	if (*issue != "" || *reopen) && *resolvePromotion == "" {
		return errors.New("--issue/--reopen require --resolve-promotion ID")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	switch {
	case *resolvePromotion != "":
		if *status {
			return errors.New("use only one of --status or --resolve-promotion")
		}
		if (*issue != "") == *reopen {
			return errors.New("--resolve-promotion requires exactly one of --issue or --reopen")
		}
		// Opening the store in write mode takes the single-instance flock,
		// which itself guarantees the running service (if any) has stopped.
		return app.ResolvePromotion(cfg, *resolvePromotion, *issue, *reopen)
	case *status:
		return app.PrintStatus(cfg, os.Stdout)
	}

	// Normal service mode: secrets are only resolved for the running path.
	cfg, err = cfg.ResolveSecrets()
	if err != nil {
		return fmt.Errorf("resolve secrets: %w", err)
	}
	logger.Info("starting clickvibe-feishu",
		"version", version,
		"database", filepath.Base(cfg.Database),
		"bots", len(cfg.Bots),
		"routes", len(cfg.Routes),
		"daemons", len(cfg.Daemons))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return app.Run(ctx, cfg, logger)
}
