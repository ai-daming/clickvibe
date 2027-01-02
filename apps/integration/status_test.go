package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestHealthProbes(t *testing.T) {
	desk, _ := open(t, repo(t), t.TempDir())
	unexpected := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("liveness reached console")
	})
	for name, h := range map[string]http.Handler{
		"server": desk.Handler("runner-key", "admin", "password", unexpected),
		"intake": intake.Handler(intake.Config{DataDir: t.TempDir(), Server: "http://private", Model: []string{"never-run"}}, "intake-key"),
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
			if w.Code != 200 || w.Body.String() != "ok\n" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Set-Cookie") != "" {
				t.Fatalf("unexpected probe %d %v %q", w.Code, w.Header(), w.Body)
			}
			w = httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/healthz", nil))
			if w.Code < 400 {
				t.Fatalf("accepted POST: %d", w.Code)
			}
		})
	}
}

func TestStatusObservesDiscussion(t *testing.T) {
	desk, _ := open(t, repo(t), t.TempDir())
	const token = "intake-key"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "private discussion "+token, 502)
	}))
	defer upstream.Close()
	ui, err := connector.New(desk, connector.Config{
		Intake: connector.Endpoint{URL: upstream.URL}, Token: token, Registry: intakeapi.NewRegistry(token),
		Feishu: connector.FeishuConfig{AppID: "app", AppSecret: "feishu-key", VerificationToken: "verification-key", Project: "example", AllowedUsers: []string{"user"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := desk.Handler("runner-key", "admin", "password", ui)
	status := func(want string) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/status", nil)
		req.SetBasicAuth("admin", "password")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var body struct{ Channels p.Channels }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Channels.Intake.State != want ||
			(body.Channels.Intake.At == nil) != (want == "unknown") || body.Channels.Feishu.State != "webhook" {
			t.Fatalf("expected %s and webhook, got %d %s", want, w.Code, w.Body)
		}
		for _, private := range []string{"private discussion", upstream.URL, token, "feishu-key", "verification-key", "runner-key", "password"} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("status disclosed private data")
			}
		}
	}
	status("unknown")
	req := httptest.NewRequest("POST", "/api/conversations/talk", strings.NewReader(`{"project":"example","text":"private discussion"}`))
	req.SetBasicAuth("admin", "password")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 503 {
		t.Fatalf("discussion %d %s", w.Code, w.Body)
	}
	status("error")
	if calls.Load() != 1 {
		t.Fatalf("status triggered an extra Intake request: %d", calls.Load())
	}
}

// Check the actual Runner wire format against the console projection. A
// retained Team and merge-queue verification hold every slot, so no claim
// is needed to see this node — and the queue lock does not count toward Active.
func TestFullRunnerInConsole(t *testing.T) {
	desk, _ := open(t, repo(t), t.TempDir())
	ui, err := connector.New(desk, connector.Config{})
	if err != nil {
		t.Fatal(err)
	}
	h := desk.Handler("runner-key", "admin", "password", ui)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The #1193 credential recognition performs its own node-ops exchange
		// (GET bootstrap, POST report) beside the heartbeat loop. Those are
		// legitimate requests the real Server serves itself; anything else
		// that is not the target heartbeat below stays an unexpected request.
		if r.URL.Path == p.CredentialBootstrapPath || r.URL.Path == p.CredentialReportPath {
			h.ServeHTTP(w, r)
			return
		}
		// This Server carries the #1082 heartbeat-paths route, the primary
		// full-snapshot beat, so the full Runner must beat there with its
		// capability block and path-push fields intact; the #1064
		// capabilities route and the legacy heartbeat are only definitive
		// old-Server 404 fallbacks and must not fire unprompted.
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/exec/heartbeat-paths" {
			t.Errorf("full Runner sent %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer runner-key" || r.Header.Get("X-ClickVibe-Claim") != "" {
			t.Errorf("paths heartbeat must be a claimless bearer POST: %v", r.Header)
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var snap p.RunnerSnapshot
		if err := json.Unmarshal(body, &snap); err != nil {
			t.Errorf("full Runner heartbeat body: %v", err)
		} else if r.Header.Get("X-ClickVibe-Runner-ID") == "" || r.Header.Get("X-ClickVibe-Runner-ID") != snap.ID ||
			snap.PathsSupport != p.PathPushSupportV1 || snap.Capabilities == nil {
			t.Errorf("full Runner heartbeat body/header: id=%q header=%q support=%q caps=%v",
				snap.ID, r.Header.Get("X-ClickVibe-Runner-ID"), snap.PathsSupport, snap.Capabilities != nil)
		}
		h.ServeHTTP(w, r)
		cancel() // The Server has handled the report. No polling or sleep needed.
	}))
	defer srv.Close()
	cfg := node.Config{
		Server: srv.URL, Runtime: t.TempDir(), Capacity: 1, PollSeconds: 60,
		// Keep the sweep away from the installation's real shared caches: a
		// read-only or foreign host tool cache must never decide this test.
		GoBuildCache: filepath.Join(t.TempDir(), "go-build"),
		Models:       p.Models{Lead: []string{"false"}, Worker: []string{"false"}, Reviewer: []string{"false"}},
	}
	held, err := node.Lock(filepath.Join(cfg.Runtime, "retained.team"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	qheld, err := node.Lock(filepath.Join(cfg.Runtime, "queue.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer qheld.Close()
	if err := node.Serve(ctx, cfg, "runner-key", "", false, nil); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/status", nil)
	req.SetBasicAuth("admin", "password")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var data struct {
		Runners []struct {
			p.RunnerSnapshot
			Online bool
		}
		Teams    []json.RawMessage
		Channels p.Channels
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data.Runners) != 1 {
		t.Fatalf("missing Runner: %d %s", w.Code, w.Body)
	}
	r := data.Runners[0]
	// The capability block the Runner reported must reach the console
	// projection intact and non-sensitive: the platform matches this
	// process, every probe in this configuration concluded unknown (no
	// native model logins configured, Intake not observable), and no
	// conclusion is ever fabricated as ready.
	caps := r.Capabilities
	if caps == nil || caps.Platform == nil || caps.Platform.GOOS != runtime.GOOS || caps.Platform.GOARCH != runtime.GOARCH ||
		caps.Intake == nil || caps.Intake.State != p.CapabilityUnknown || caps.Intake.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if len(caps.ModelLogins) == 0 {
		t.Fatal("no model login observations")
	}
	for _, m := range caps.ModelLogins {
		if m.State != p.CapabilityUnknown || m.Reason != p.CapabilityReasonProbeUnsupported {
			t.Fatalf("unexpected model login observation: %+v", m)
		}
	}
	// The entry/platform-verify empty probe is retired (#1187): the default
	// Runner neither probes nor reports it, so the console projection carries
	// no entry observations at all — never a retired empty probe.
	if len(caps.Entries) != 0 {
		t.Fatalf("unexpected entries: %+v", caps.Entries)
	}
	for _, entry := range caps.Entries {
		if !p.ValidCapabilityState(entry.State) || (entry.Reason != "" && !p.ValidCapabilityReason(entry.Reason)) {
			t.Fatalf("invalid entry observation: %+v", entry)
		}
	}
	if r.PathsSupport != p.PathPushSupportV1 || r.RemotePaths != nil {
		t.Fatalf("unexpected path-push projection: %+v", r.RunnerSnapshot)
	}
	if !r.Online || r.Active != 1 || r.Capacity != 1 || r.ID == "" || r.Version == "" || r.StartedAt.IsZero() ||
		len(data.Teams) != 0 || data.Channels.Intake.State != "disabled" || data.Channels.Feishu.State != "disabled" {
		t.Fatalf("unexpected overview: %+v", data)
	}
}
