package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
)

func main() {
	if buildinfo.PrintVersion(os.Args[1:], os.Stdout) {
		return
	}
	obs.Install("intake")
	file := flag.String("config", "intake.json", "intake configuration")
	flag.Parse()
	if err := serve(*file); err != nil {
		slog.Error("intake stopped", "err", err)
		os.Exit(1)
	}
}

func serve(file string) error {
	token := os.Getenv("CV_INTAKE_TOKEN")
	if token == "" || token == os.Getenv("CV_SERVER_TOKEN") || token == os.Getenv("CV_ADMIN_PASSWORD") {
		return errors.New("set a separate CV_INTAKE_TOKEN")
	}
	intake.ClearCredentials()
	cfg, err := intake.LoadConfig(file)
	if err != nil {
		return fmt.Errorf("invalid intake configuration: %w", err)
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8788"
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return errors.New("cannot listen on intake address")
	}
	slog.Info("listening", "address", ln.Addr().String())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Hand off any captured call evidence a previous process or archive
	// outage left pending, then keep retrying without a new model call.
	go intake.RunArchiveDrain(ctx, cfg, token, 5*time.Second)
	// Report the configuration-credential identification independently
	// (#1193): own goroutine, fixed retry interval, never blocks the
	// discussion path and never launches a model.
	go intake.RunCredentialReport(ctx, cfg, token)
	srv := http.Server{Handler: intake.Handler(cfg, token), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second}
	return srv.Serve(ln)
}
