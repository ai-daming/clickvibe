// clickvibe-server hosts project decisions and optional discussion channels.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

type config struct {
	Feishu   connector.FeishuConfig  `json:"feishu"`
	Listen   string                  `json:"listen"`
	DataDir  string                  `json:"data_dir"`
	Admin    string                  `json:"admin"`
	Projects []p.Project             `json:"projects"`
	Board    bool                    `json:"board"`
	Socket   *connector.SocketConfig `json:"feishu_socket"`
	Intake   connector.Endpoint      `json:"intake"`
	// Web Console optional admin login (#995): deliberately default-off;
	// an unset switch keeps the console open exactly as before. Enabling
	// requires an explicit admin username and the console password.
	ConsoleLogin bool `json:"console_login"`
	// Deprecated #952 opt-ins, removed in #999: an old server.json with
	// either field present (true or false) still decodes; both are ignored
	// with a warning keyed on field presence — continuous discussion is now
	// the only route on every channel. Absent fields stay silent.
	WebDiscussion    deprecatedFlag `json:"web_discussion"`
	FeishuDiscussion deprecatedFlag `json:"feishu_discussion"`
}

// deprecatedFlag records whether a deprecated boolean field appeared in the
// JSON document (regardless of its value, which is discarded) so the
// deprecation warning can be raised on presence alone.
type deprecatedFlag struct{ present bool }

func (f *deprecatedFlag) UnmarshalJSON(data []byte) error {
	var v bool
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("deprecated boolean field: %w", err)
	}
	f.present = true
	return nil
}

func (f deprecatedFlag) MarshalJSON() ([]byte, error) {
	return []byte("false"), nil // round-trip only; the value is never read
}

func main() {
	if buildinfo.PrintVersion(os.Args[1:], os.Stdout) {
		return
	}
	obs.Install("server")
	file := flag.String("config", "server.json", "server configuration")
	flag.Parse()
	if err := serve(*file); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}
func serve(file string) (serveErr error) {
	f, e := os.Open(file)
	if e != nil {
		return e
	}
	var cfg config
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	e = d.Decode(&cfg)
	if e == nil && d.Decode(new(any)) != io.EOF {
		e = errors.New("unexpected server configuration content")
	}
	f.Close()
	if e != nil {
		return e
	}
	if cfg.WebDiscussion.present || cfg.FeishuDiscussion.present {
		slog.Warn("web_discussion / feishu_discussion 已废弃并忽略：持续讨论现在是所有渠道的唯一路由")
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8787"
	}
	if !cfg.ConsoleLogin && cfg.Admin == "" {
		cfg.Admin = "admin"
	}
	token, pw := os.Getenv("CV_SERVER_TOKEN"), os.Getenv("CV_ADMIN_PASSWORD")
	if token == "" {
		return errors.New("set CV_SERVER_TOKEN")
	}
	// The Runner token and the console password are distinct credentials
	// held by different parties; a collision would let a Runner token act
	// as the console operator, so a configured pair must always differ.
	if pw == token {
		return errors.New("set a separate CV_ADMIN_PASSWORD")
	}
	if cfg.ConsoleLogin {
		// The login switch requires both credentials explicitly: a configured
		// admin username and the console password from CV_ADMIN_PASSWORD.
		// Nothing is defaulted or inferred on this path. With the switch off
		// (the default) no console credentials are needed at all.
		if cfg.Admin == "" || pw == "" {
			return errors.New("console_login requires an explicit admin username and password")
		}
	}
	if !filepath.IsAbs(cfg.DataDir) {
		return errors.New("data_dir must be absolute")
	}
	if e = os.MkdirAll(cfg.DataDir, 0700); e != nil {
		return e
	}
	guard, e := node.Lock(filepath.Join(cfg.DataDir, "server.lock"))
	if e != nil {
		return fmt.Errorf("data directory: %w", e)
	}
	defer guard.Close()
	channels := connector.Config{DataDir: filepath.Join(cfg.DataDir, "connector"), Feishu: cfg.Feishu, Intake: cfg.Intake}
	if cfg.Intake.URL != "" && os.Getenv("CV_INTAKE_TOKEN") == "" {
		slog.Warn("Intake disabled: CV_INTAKE_TOKEN is unset")
		channels.Intake = connector.Endpoint{}
	}
	if channels.Intake.URL != "" {
		channels.Token = os.Getenv("CV_INTAKE_TOKEN")
		if !dialog.ValidURL(cfg.Intake.URL) || cfg.Intake.Timeout < 0 {
			return errors.New("invalid intake endpoint")
		}
		if channels.Token == token || channels.Token == pw {
			return errors.New("set a separate CV_INTAKE_TOKEN")
		}
		channels.Registry = intakeapi.NewRegistry(channels.Token)
	}
	socketSecret := os.Getenv("CV_FEISHU_SECRET")
	if socketSecret != "" && cfg.Socket == nil {
		channels.Feishu.AppSecret = socketSecret
	}
	if token := os.Getenv("CV_FEISHU_VERIFICATION_TOKEN"); token != "" {
		channels.Feishu.VerificationToken = token
	}
	obs.Install("server", channels.Feishu.AppSecret, channels.Feishu.VerificationToken)
	for _, name := range []string{"CV_INTAKE_TOKEN", "CV_SERVER_TOKEN", "CV_ADMIN_PASSWORD", "CV_FEISHU_SECRET", "CV_FEISHU_VERIFICATION_TOKEN"} {
		os.Unsetenv(name)
	}
	hosts := map[string]p.Host{}
	paths := map[string]bool{}
	for idx, pr := range cfg.Projects {
		if pr.Kind == "github" && pr.RequiredLabel == "" && !pr.AllNewIssues {
			pr.RequiredLabel = "clickvibe"
			cfg.Projects[idx] = pr
		}
		if pr.Name == "" || pr.Name == "." || pr.Name == ".." || filepath.Base(pr.Name) != pr.Name || !filepath.IsAbs(pr.Path) {
			return errors.New("project requires name and absolute path")
		}
		path, e := filepath.EvalSymlinks(pr.Path)
		if e != nil {
			return e
		}
		if paths[path] || hosts[pr.Name] != nil {
			return errors.New("project path or name already configured")
		}
		if err := validateProject(context.Background(), pr); err != nil {
			return fmt.Errorf("project %s: %w", pr.Name, err)
		}
		if pr.Guardrails != nil {
			if err := pr.Guardrails.Validate(); err != nil {
				return fmt.Errorf("project %s: %w", pr.Name, err)
			}
		}
		paths[path] = true
		root := filepath.Join(cfg.DataDir, "hosts", pr.Name)
		if e = os.MkdirAll(root, 0700); e != nil {
			return e
		}
		h, e := host.Open(pr, root)
		if e != nil {
			return fmt.Errorf("open %s: %w", pr.Name, e)
		}
		hosts[pr.Name] = h
	}
	s, e := server.New(cfg.DataDir, cfg.Projects, hosts, cfg.Board)
	if e != nil {
		return e
	}
	// #644 低频归档转存：显式配置的授权文件系统目标；默认本地保留。
	tierDest, tierRelease := os.Getenv("CV_TIER_DEST"), os.Getenv("CV_TIER_RELEASE") == "1"
	if dest := tierDest; dest != "" {
		if e = s.TierSetDestination(dest); e != nil {
			return fmt.Errorf("tier destination: %w", e)
		}
		if tierRelease {
			s.TierSetReleaseEnabled(true)
		}
	} else if tierRelease {
		return errors.New("CV_TIER_RELEASE requires CV_TIER_DEST")
	}
	enroll, stopEnroll := context.WithTimeout(context.Background(), 60*time.Second)
	defer stopEnroll()
	if e = s.Enroll(enroll); e != nil {
		return fmt.Errorf("project enrollment: %w", e)
	}
	ui, e := connector.New(s, channels)
	if e != nil {
		return e
	}
	// #556: 接手侧的获准证据解析后端——工单正文引用的材料片段经 connector
	// 的持久材料存储按 ID 与定位读取，不依赖 Intake 进程继续运行。
	s.SetEvidenceSource(ui)
	if cfg.ConsoleLogin {
		s.EnableConsoleLogin()
	}
	mux := http.NewServeMux()
	mux.Handle("/", s.Handler(token, cfg.Admin, pw, ui, channels.Token, channels.Feishu.AppSecret, channels.Feishu.VerificationToken, socketSecret))
	if channels.Registry != nil {
		mux.Handle(intakeapi.Prefix, channels.Registry)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second}
	ln, e := net.Listen("tcp", cfg.Listen)
	if e != nil {
		return e
	}
	slog.Info("listening", "address", ln.Addr().String())
	var feishuMode string
	if cfg.Socket != nil {
		feishuMode = "socket"
	} else if channels.Feishu.AppID != "" {
		feishuMode = "webhook"
	}
	finishStorageProcess := s.BeginStorageProcess(server.StorageProcessConfig{
		Listen: cfg.Listen, FeishuMode: feishuMode, IntakeEndpoint: channels.Intake.URL,
		IntakeTimeout: channels.Intake.Timeout, TierDestination: tierDest, TierRelease: tierRelease,
	})
	defer func() { finishStorageProcess(serveErr) }()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	// #597: the read-only storage scope collector runs off its own
	// context; a GET never scans. Issue-archive maintenance runs on the
	// server's own lifecycle: hourly, started before serving, ended with
	// the signal context.
	go s.RunStorageCollector(ctx, file)
	go s.MaintainGit(ctx)
	go s.MaintainIssueArchives(ctx)
	go s.MaintainAuditPreservation(ctx)
	go s.MaintainCopyRetention(ctx)
	go s.MaintainMonitorExport(ctx)
	done := make(chan error, 2)
	if cfg.Socket != nil {
		go func() { done <- cfg.Socket.Listen(ctx, ui, socketSecret) }()
	}
	return runHTTP(ctx, srv, ln, done)
}

func runHTTP(ctx context.Context, srv *http.Server, ln net.Listener, done chan error) error {
	defer ln.Close()
	var mu sync.Mutex
	var active int
	var idle chan struct{} // nil until drain begins; closed when active hits zero

	orig := srv.Handler
	// drainCtx ends the SSE progress streams the moment drain begins: a
	// pinned or slow stream can never hold a restart for its full write
	// deadline. Each stream gets its own request-scoped context canceled
	// by either its client going away or drainCtx — ordinary requests and
	// tick heartbeats are untouched.
	drainCtx, cancelDrain := context.WithCancel(context.Background())
	defer cancelDrain()
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/tick" {
			orig.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		if idle != nil {
			mu.Unlock()
			if strings.HasPrefix(r.URL.Path, "/api/v1/exec/") {
				w.Header().Set("X-ClickVibe-Restart", "1")
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		active++
		mu.Unlock()
		defer func() {
			mu.Lock()
			active--
			if idle != nil && active == 0 {
				close(idle)
			}
			mu.Unlock()
		}()
		if r.Method == http.MethodGet && r.URL.Path == "/api/events/stream" {
			streamCtx, cancel := context.WithCancel(r.Context())
			stop := context.AfterFunc(drainCtx, cancel)
			defer func() { stop(); cancel() }()
			r = r.WithContext(streamCtx)
		}
		orig.ServeHTTP(w, r)
	})

	go func() { done <- srv.Serve(ln) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-done:
	}

	mu.Lock()
	idle = make(chan struct{})
	if active == 0 {
		close(idle)
	}
	mu.Unlock()
	cancelDrain() // drain begins: the streams it holds must end now

	dctx, stop := context.WithTimeout(context.Background(), 30*time.Minute)
	defer stop()
	select {
	case <-idle:
	case <-dctx.Done():
	}
	return errors.Join(err, srv.Shutdown(dctx))
}
