package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
)

func TestPiRuntimeInference(t *testing.T) {
	if os.Getenv("CLICKVIBE_TEST_PI_RUNTIME") == "" {
		t.Skip("set CLICKVIBE_TEST_PI_RUNTIME=1 with the supported Pi package on PATH")
	}
	path, err := exec.LookPath("pi")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := piRuntime(path, nil, piFallbackPlan{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_OFFLINE", "1")
	// Override the built-in provider's endpoint and key only. Keep its
	// shipped catalog and transport so a provider routing change fails here.
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-key")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Pi attempted a non-loopback request")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(name, proxy.URL)
	}
	const model = "glm-5.3-flash"
	const modelRef = "zai-coding-cn/" + model
	const secret = "fixture-private-value-732"
	const rejected = "HTTP 400 provider rejected the inference request"
	const rateLimit = "Rate limit exceeded, retry later"
	for _, tc := range []struct {
		name, body, wantCause string
		status, count         int
		tool, cancel, steer   bool
	}{
		{name: "429", status: 429, body: secret, count: 2},
		{name: "1302-after-tool", status: 400, body: `{"error":{"code":"1302","message":"busy","token":"` + secret + `"}}`, count: 3, tool: true},
		{name: "numeric-1302", status: 400, body: `{"error":{"code":1302}}`, count: 2},
		{name: "text-rate-limit", status: 503, body: "Too many requests " + secret, count: 2},
		{name: "text-rate-limit-http-400", status: 400, body: rateLimit, count: 2},
		{name: "text-rate-limit-standalone", status: 400, body: "Rate limit exceeded", count: 2},
		{name: "text-rate-limit-english-json", status: 400, count: 2,
			body: `{"message":"Too many requests. Please try again later."}`},
		{name: "text-rate-limit-chinese-review", status: 400, body: "请求过于频繁，请稍后重试", count: 2},
		{name: "text-rate-limit-chinese-provider", status: 400, body: `{"error":{"message":"您的账户已达到速率限制，请您控制请求频率"}}`, count: 2},
		{name: "ordinary-http-400", status: 400, body: "Malformed inference payload", count: 1, wantCause: rejected},
		{name: "ambiguous-rate-limit", status: 400, body: "Rate limit", count: 1, wantCause: rejected},
		{name: "echoed-rate-limit", status: 400, body: `Requested input: "` + rateLimit + `"`, count: 1, wantCause: rejected},
		{name: "quoted-rate-limit", status: 400, body: `"` + rateLimit + `"`, count: 1, wantCause: rejected},
		{name: "credential-bearing-text", status: 400, body: rateLimit + ". Authorization: Bearer " + secret, count: 1, wantCause: rejected},
		{name: "text-rate-limit-http-422", status: 422, body: rateLimit, count: 1, wantCause: "HTTP 422 provider rejected the inference request"},
		{name: "exhaustion", status: 429, body: secret, count: 4, wantCause: "after 4 attempts"},
		{name: "401", status: 401, body: `{"error":{"code":1302,"message":"` + rateLimit + `","token":"` + secret + `"}}`, count: 1, wantCause: "authentication", steer: true},
		{name: "403", status: 403, body: rateLimit, count: 1, wantCause: "permission denied"},
		{name: "missing-model", status: 429, body: `{"error":{"code":"model_not_found","message":"` + rateLimit + `"}}`, count: 1, wantCause: "model unavailable"},
		{name: "overflow", status: 429, body: `{"error":{"code":"context_length_exceeded","message":"` + rateLimit + `"}}`, count: 1, wantCause: "context window exceeded"},
		{name: "provider-root-cause", status: 400, count: 1, wantCause: "HTTP 400 invalid_stop_sequence: requested stop sequence is invalid",
			body: `{"error":{"code":"invalid_stop_sequence","message":"requested stop sequence is invalid\nrate limit exceeded\u0000 Authorization: Bearer ` + secret + `","token":"fixture-key"}}`},
		{name: "invalid-stop-with-limiter-code", status: 400, count: 1, wantCause: "invalid_stop_sequence: requested stop sequence is invalid",
			body: `{"error":{"code":1302,"message":"Requested stop sequence is invalid. ` + rateLimit + `"}}`},
		{name: "invalid-parameter-with-limiter-code", status: 400, count: 1, wantCause: "invalid inference parameter",
			body: `{"error":{"code":1302,"type":"invalid_parameter","message":"` + rateLimit + `"}}`},
		{name: "invalid-parameter-with-429", status: 429, count: 1, wantCause: "invalid inference parameter",
			body: `Invalid parameter "stop": ` + rateLimit},
		{name: "quota-with-limiter-code", status: 400, count: 1, wantCause: "provider quota or billing limit",
			body: `{"error":{"code":1302,"type":"insufficient_quota","message":"` + rateLimit + `"}}`},
		{name: "billing-with-429", status: 429, count: 1, wantCause: "provider quota or billing limit",
			body: `{"error":{"code":"billing_hard_limit_reached","message":"` + rateLimit + `"}}`},
		{name: "quota-with-429", status: 429, count: 1, wantCause: "HTTP 429 provider quota or billing limit",
			body: `{"error":{"code":1308,"message":"` + secret + `"}}`},
		{name: "unknown-string-code", status: 400, count: 1, wantCause: rejected,
			body: `{"error":{"code":"` + secret + `","message":"Too many requests\r\n\u001b password=fixture-key"}}`},
		{name: "unknown-code-with-limiter-text", status: 400, count: 1, wantCause: rejected,
			body: `{"error":{"code":"` + secret + `","message":"` + rateLimit + `"}}`},
		{name: "unknown-numeric-code", status: 400, count: 1, wantCause: rejected,
			body: `{"error":{"code":987654321,"message":"` + secret + `"}}`},
		{name: "object-code", status: 400, count: 1, wantCause: rejected,
			body: `{"error":{"code":{"toString":"` + secret + `"},"status":{"toString":"fixture-key"}}}`},
		{name: "oversized-body", status: 400, count: 1, wantCause: rejected,
			body: `{"error":{"code":1302,"message":"` + secret + `"}}` + strings.Repeat(" ", 16*1024) + "fixture-key"},
		{name: "bare-number", status: 400, body: "result 1302 " + secret, count: 1, wantCause: rejected},
		{name: "cancel", status: 429, body: secret, count: 1, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
					return
				}
				var request struct {
					Model string
				}
				if json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != model ||
					r.Header.Get("Authorization") != "Bearer fixture-key" {
					t.Error("loopback request did not use the target model and fixture credentials")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				n := int(requests.Add(1))
				if tc.steer && n == 1 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				switch {
				case tc.tool && n == 1:
					writePiFixtureStream(w, `{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo once >> tool-count\"}"}}]}`, "tool_calls")
				case tc.wantCause != "" || tc.cancel || n < tc.count:
					contentType := "text/plain; charset=utf-8"
					if json.Valid([]byte(tc.body)) {
						contentType = "application/json"
					}
					w.Header().Set("Content-Type", contentType)
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				default:
					writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
				}
			}))
			defer server.Close()
			agentDir := t.TempDir()
			models := fmt.Sprintf(`{"providers":{"zai-coding-cn":{"baseUrl":%q,"apiKey":"fixture-key"}}}`, server.URL+"/v1")
			if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PI_CODING_AGENT_DIR", agentDir)
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			cli := CLI{PiTurns: NewPiTurns(1), PiInferenceRetry: os.Getenv("CLICKVIBE_TEST_PI_BASELINE") == ""}
			cfg := SessionConfig{Role: config.Role{Backend: "pi", Model: modelRef}, WorkDir: t.TempDir(), SessionDir: t.TempDir()}
			var d SessionDriver
			if tc.name == "429" {
				binary, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				root := t.TempDir()
				shimtest.RegisterRuntime(t, root)
				d = NewDetachedSessions(cli, root, binary).New(ShimIdentity{TaskID: "fixture", ActorID: "worker", Role: "worker"})
			} else {
				d = NewSessionDriverWithCLI(cli)
			}
			defer d.Close()
			if err := d.Start(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if err := d.Send(ctx, "Use the model fixture.", SendSteer); err != nil {
				t.Fatal(err)
			}
			if tc.steer {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				err := d.Send(ctx, "steer while the provider is answering", SendSteer)
				close(release)
				if err != nil {
					t.Fatal(err)
				}
			}
			waiting := 0
			tools := 0
			for {
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case ev, ok := <-d.Events():
					if !ok {
						t.Fatal("session closed before settlement")
					}
					event, err := json.Marshal(ev)
					if err != nil {
						t.Fatal(err)
					}
					diagnostics := string(event) + fmt.Sprint(ev.Err)
					for _, forbidden := range []string{secret, "fixture-key", "987654321"} {
						if strings.Contains(diagnostics, forbidden) {
							t.Fatal("upstream body or credentials leaked into daemon events")
						}
					}
					if strings.Contains(string(event), "tool_execution_start") {
						tools++
					}
					if ev.Trace.Type == "waiting" {
						waiting++
						if tc.cancel {
							abortCtx, cancelAbort := context.WithTimeout(ctx, time.Second)
							err := d.Abort(abortCtx)
							cancelAbort()
							if err != nil {
								t.Fatal(err)
							}
						}
					}
					if ev.Kind != SessionTurnFinished {
						continue
					}
					if tc.cancel {
						if !ev.Aborted || waiting != 1 {
							t.Fatalf("abort event = %+v, waiting = %d", ev, waiting)
						}
						// Wait beyond all possible first-backoff delays.
						time.Sleep(525 * time.Millisecond)
					}
					if got := int(requests.Load()); got != tc.count {
						t.Fatalf("inference requests = %d, want %d; cause = %v", got, tc.count, ev.Err)
					}
					if !tc.cancel && tc.wantCause != "" {
						if ev.Err == nil || !strings.Contains(ev.Err.Error(), tc.wantCause) ||
							strings.ContainsFunc(ev.Err.Error(), unicode.IsControl) || len(ev.Err.Error()) > 260 {
							t.Fatalf("failure cause = %v, want %q", ev.Err, tc.wantCause)
						}
					} else if !tc.cancel && (ev.Err != nil || ev.Text != "fixture success" || ev.PiModelRef != modelRef) {
						t.Fatalf("turn = %+v", ev)
					}
					wantWaits := tc.count - 1
					if tc.tool {
						wantWaits--
					}
					if tc.cancel {
						wantWaits = 1
					}
					if waiting != wantWaits {
						t.Fatalf("waiting events = %d, want %d", waiting, wantWaits)
					}
					if tc.tool {
						count, err := os.ReadFile(filepath.Join(cfg.WorkDir, "tool-count"))
						if err != nil || string(count) != "once\n" || tools != 1 {
							t.Fatalf("tool execution count = %q, events = %d, err = %v", count, tools, err)
						}
					}
					return
				}
			}
		})
	}
}

func writePiFixtureStream(w http.ResponseWriter, delta, stop string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":null}]}\n\n", delta)
	fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", stop)
}

func TestPiRuntimeDirectFallback(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, version, reason string
		incomplete            bool
	}{
		{name: "standalone", reason: "require the Pi 1.7.0 Node package"},
		{name: "other-version", version: "1.6.0", reason: "require the Pi 1.7.0 Node package"},
		{name: "missing-modules", version: "1.7.0", reason: "runtime modules are unavailable", incomplete: true},
		{name: "missing-node", version: "1.7.0", reason: "Node executable is unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "pi-fixture-private-location")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			t.Setenv("CV_MOCK_PI_ABORT_SETTLES", "1")
			pi := filepath.Join(bin, "pi")
			entry := pi
			if tc.version != "" {
				entry = filepath.Join(root, "dist", "bundle", "cli.js")
				writePiTestFile(t, filepath.Join(root, "package.json"),
					fmt.Sprintf(`{"name":"@earendil-works/pi-coding-agent","version":%q}`, tc.version), 0600)
				if !tc.incomplete {
					for _, module := range []string{"main.js", "cli/setup.js", "core/agent-session.js", "core/model-runtime.js", "core/settings-manager.js", "core/virtual-models.js"} {
						writePiTestFile(t, filepath.Join(root, "dist", module), "", 0600)
					}
				}
			}
			writePiTestFile(t, entry, fmt.Sprintf("#!/bin/sh\n[ \"$1\" = --mode ] && [ \"$2\" = rpc ] || exit 3\nexec %q\n", binary), 0700)
			if entry != pi {
				if err := os.Symlink(entry, pi); err != nil {
					t.Fatal(err)
				}
			}

			log, err := os.Create(filepath.Join(root, "daemon.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
			defer slog.SetDefault(previous)

			cli := CLI{PiTurns: NewPiTurns(1), PiInferenceRetry: true}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			leadCfg, reviewerCfg := mockSessionConfig(t), mockSessionConfig(t)
			lead := NewSessionDriverWithCLI(cli)
			defer lead.Close()
			runtimeDir := t.TempDir()
			shimtest.RegisterRuntime(t, runtimeDir)
			reviewer := NewDetachedSessions(cli, runtimeDir, binary).New(ShimIdentity{
				TaskID: "task", ActorID: "review", Role: "reviewer",
			})
			defer reviewer.Close()
			if err := lead.Start(ctx, leadCfg); err != nil {
				t.Fatal(err)
			}
			if err := reviewer.Start(ctx, reviewerCfg); err != nil {
				t.Fatal(err)
			}
			if err := lead.Send(ctx, "hold lead slot", SendSteer); err != nil {
				t.Fatal(err)
			}
			waitCtx, stop := context.WithTimeout(ctx, 50*time.Millisecond)
			err = reviewer.Send(waitCtx, "expired reviewer", SendSteer)
			stop()
			if !errors.Is(err, context.DeadlineExceeded) || piWireCount(reviewerCfg.WorkDir, "prompt") != 0 {
				t.Fatalf("fallback admission deadline = %v", err)
			}
			if err := lead.Abort(ctx); err != nil {
				t.Fatal(err)
			}
			if err := reviewer.Send(ctx, "SETTLE reviewer", SendSteer); err != nil {
				t.Fatal(err)
			}
			if piWireCount(leadCfg.WorkDir, "prompt") != 1 || piWireCount(reviewerCfg.WorkDir, "prompt") != 1 {
				t.Fatal("fallback sessions did not each dispatch exactly one prompt")
			}
			diagnostic, err := os.ReadFile(log.Name())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(diagnostic), "starting direct Pi RPC without managed inference retries") != 2 ||
				strings.Count(string(diagnostic), tc.reason) != 2 || strings.Contains(string(diagnostic), filepath.Base(bin)) {
				t.Fatalf("fallback capability diagnostic did not contain two safe messages")
			}
		})
	}
}

func writePiTestFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}
