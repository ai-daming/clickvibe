package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	if _, _, err := piRuntime(path, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_OFFLINE", "1")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	const secret = "fixture-private-value-732"
	for _, tc := range []struct {
		name, body, wantCause string
		status, count         int
		tool, cancel, steer   bool
	}{
		{name: "429", status: 429, body: secret, count: 2},
		{name: "1302-after-tool", status: 400, body: `{"error":{"code":"1302","message":"busy","token":"` + secret + `"}}`, count: 3, tool: true},
		{name: "text-rate-limit", status: 503, body: "Too many requests " + secret, count: 2},
		{name: "exhaustion", status: 429, body: secret, count: 4, wantCause: "after 4 attempts"},
		{name: "401", status: 401, body: `{"error":{"code":1302,"message":"rate limit ` + secret + `"}}`, count: 1, wantCause: "authentication", steer: true},
		{name: "403", status: 403, body: "rate limit 429 " + secret, count: 1, wantCause: "permission denied"},
		{name: "missing-model", status: 429, body: `{"error":{"code":"model_not_found","message":"rate limit ` + secret + `"}}`, count: 1, wantCause: "model unavailable"},
		{name: "overflow", status: 429, body: `{"error":{"code":"context_length_exceeded","message":"rate limit ` + secret + `"}}`, count: 1, wantCause: "context window exceeded"},
		{name: "bare-number", status: 400, body: "result 1302 " + secret, count: 1, wantCause: "rejected"},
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
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				default:
					writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
				}
			}))
			defer server.Close()
			agentDir := t.TempDir()
			models := fmt.Sprintf(`{"providers":{"fixture":{"baseUrl":%q,"api":"openai-completions","apiKey":"fixture-key","models":[{"id":"fixture-model"}]}}}`, server.URL+"/v1")
			if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PI_CODING_AGENT_DIR", agentDir)
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			cli := CLI{PiTurns: NewPiTurns(1), PiInferenceRetry: os.Getenv("CLICKVIBE_TEST_PI_BASELINE") == ""}
			cfg := SessionConfig{Role: config.Role{Backend: "pi", Model: "fixture/fixture-model"}, WorkDir: t.TempDir(), SessionDir: t.TempDir()}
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
					trace, _ := json.Marshal(ev.Trace)
					if strings.Contains(string(trace), secret) || strings.Contains(fmt.Sprint(ev.Err), secret) {
						t.Fatal("upstream body leaked into daemon events")
					}
					if strings.Contains(string(trace), "tool_execution_start") {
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
						if ev.Err == nil || !strings.Contains(ev.Err.Error(), tc.wantCause) || strings.ContainsAny(ev.Err.Error(), "\r\n") || len(ev.Err.Error()) > 260 {
							t.Fatalf("failure cause = %v, want %q", ev.Err, tc.wantCause)
						}
					} else if !tc.cancel && (ev.Err != nil || ev.Text != "fixture success") {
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
	fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"model\":\"fixture-model\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":null}]}\n\n", delta)
	fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", stop)
}
