// clickvibe-runner is a pull-only node. Its hidden team process keeps
// running across replacement of the polling process.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func main() {
	if buildinfo.PrintVersion(os.Args[1:], os.Stdout) {
		return
	}
	obs.Install("runner")
	if e := run(); e != nil {
		slog.Error("runner stopped", "err", e)
		os.Exit(1)
	}
}
func run() error {
	args := os.Args[1:]
	child := len(args) > 0 && args[0] == "team"
	if child {
		args = args[1:]
	}
	flags := flag.NewFlagSet("clickvibe-runner", flag.ContinueOnError)
	file := flags.String("config", "runner.json", "runner configuration")
	once := flags.Bool("once", false, "pull once, run in foreground and exit")
	if e := flags.Parse(args); e != nil {
		return e
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected runner arguments")
	}
	path, e := filepath.Abs(*file)
	if e != nil {
		return e
	}
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	var cfg node.Config
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	e = d.Decode(&cfg)
	if e == nil && d.Decode(new(any)) != io.EOF {
		e = errors.New("unexpected runner configuration content")
	}
	f.Close()
	if e != nil {
		return e
	}
	token := os.Getenv("CV_SERVER_TOKEN")
	if token == "" {
		return errors.New("set CV_SERVER_TOKEN")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	if child || *once {
		for _, key := range []string{"CV_SERVER_TOKEN", "CV_ADMIN_PASSWORD", "CV_FEISHU_SECRET", "CV_FEISHU_VERIFICATION_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
			os.Unsetenv(key)
		}
	}
	if child {
		return node.Child(ctx, cfg, token, os.Stdin, team.Dispatch)
	}
	return node.Serve(ctx, cfg, token, path, *once, team.Dispatch)
}
