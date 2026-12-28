package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
	"github.com/ai-daming/clickvibe/apps/internal/dialog"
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
	f, err := os.Open(file)
	if err != nil {
		return errors.New("cannot open intake configuration")
	}
	defer f.Close()
	var cfg intake.Config
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if d.Decode(&cfg) != nil || d.Decode(new(any)) != io.EOF || !dialog.ValidURL(cfg.Server) || len(cfg.Model) == 0 || cfg.Model[0] == "" || cfg.ModelTimeout < 0 {
		return errors.New("invalid intake configuration: check server, model and model_timeout")
	}
	// Startup admission (#998): the model command must carry an explicit
	// session-resume contract, checked before any round is served.
	if err := intake.ValidateModelCommand(cfg.Model); err != nil {
		return errors.New("invalid intake configuration: " + err.Error())
	}
	if cfg.DataDir != "" && !filepath.IsAbs(cfg.DataDir) {
		return errors.New("invalid intake configuration: data_dir must be absolute")
	}
	for i, a := range cfg.Transcribe {
		if a == "" || i == 0 && strings.ContainsAny(a, "\x00") {
			return errors.New("invalid intake configuration: transcribe must be a non-empty command")
		}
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
	srv := http.Server{Handler: intake.Handler(cfg, token), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second}
	return srv.Serve(ln)
}
