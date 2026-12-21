package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
)

func main() {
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
	srv := http.Server{Handler: intake.Handler(cfg, token), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second}
	return srv.Serve(ln)
}
