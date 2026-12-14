package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
)

// TestPiCooldownReplayUsesOriginalEvidenceTime replays journaled stderr
// cooldown reports through the detached frame path exactly like a daemon
// restart adopting a Worker, including the legacy stderr-only line format:
// an expired report resurrects no cooldown, a live report cools only for its
// original remaining TTL, and replayed evidence never overrides fresher
// state.
func TestPiCooldownReplayUsesOriginalEvidenceTime(t *testing.T) {
	state := t.TempDir()
	turns := NewPiTurns(1)
	driver := newStdioDriver(CLI{StateDir: state, PiTurns: turns}, SessionConfig{Role: config.Role{Backend: config.BackendPi}}, nil)
	driver.initReplayState(1, 1)
	const model = "zai-coding-cn/glm-5.3-flash"
	data := []byte("clickvibe-pi-cooldown: " + model + " HTTP 429 provider rate limit\n")
	expired := shim.Frame{Seq: 1, TS: time.Now().Add(-2 * piCooldownTTL), Stream: "stderr", Data: data}
	driver.beginFrame(expired)
	if err := driver.onShimFrame(expired); err != nil {
		t.Fatal(err)
	}
	driver.endFrame(expired)
	if until, ok := turns.piCooldown(state).cooled(model); ok {
		t.Fatalf("expired replay resurrected a cooldown: report age %s, remaining %s",
			time.Since(expired.TS).Round(time.Second), time.Until(until).Round(time.Second))
	}
	// The same evidence still live keeps only its original remaining TTL.
	live := shim.Frame{Seq: 2, TS: time.Now().Add(-piCooldownTTL / 2), Stream: "stderr", Data: data}
	driver.beginFrame(live)
	if err := driver.onShimFrame(live); err != nil {
		t.Fatal(err)
	}
	driver.endFrame(live)
	if until, ok := turns.piCooldown(state).cooled(model); !ok || time.Until(until) > piCooldownTTL/2+time.Second {
		t.Fatalf("live replayed evidence cooled %s, want only the original remaining TTL (~%s)",
			time.Until(until).Round(time.Second), (piCooldownTTL / 2).Round(time.Second))
	}
	// Fresher evidence recorded since the journaled report is never overridden.
	fresher := time.Now().Add(piCooldownTTL).UnixMilli()
	turns.piCooldown(state).entries[model] = piCooldownEntry{Until: fresher, Cause: "fresher evidence"}
	again := shim.Frame{Seq: 3, TS: live.TS, Stream: "stderr", Data: data}
	driver.beginFrame(again)
	if err := driver.onShimFrame(again); err != nil {
		t.Fatal(err)
	}
	driver.endFrame(again)
	if got := turns.piCooldown(state).entries[model]; got.Until != fresher || got.Cause != "fresher evidence" {
		t.Fatalf("replayed evidence overrode fresher state: %+v", got)
	}
}

// TestPiCooldownDirectStderrKeepsArrivalTime pins the direct stderr path:
// without journal metadata a reported rate limit cools for the full TTL from
// arrival.
func TestPiCooldownDirectStderrKeepsArrivalTime(t *testing.T) {
	state := t.TempDir()
	turns := NewPiTurns(1)
	driver := newStdioDriver(CLI{StateDir: state, PiTurns: turns}, SessionConfig{Role: config.Role{Backend: config.BackendPi}}, nil)
	driver.onStderr([]byte("clickvibe-pi-cooldown: deepseek/deepseek-flash HTTP 429 provider rate limit\n"))
	until, ok := turns.piCooldown(state).cooled("deepseek/deepseek-flash")
	if !ok || time.Until(until) < piCooldownTTL-time.Second {
		t.Fatalf("direct stderr report cooled %s, want a full TTL", time.Until(until).Round(time.Second))
	}
}

func TestPiCooldownExtendOnlyAndExpiry(t *testing.T) {
	c := newPiCooldown("")
	if _, ok := c.cooled("deepseek/deepseek-flash"); ok {
		t.Fatal("empty cooldown reported a live entry")
	}
	until := time.Now().Add(time.Minute)
	c.cool("deepseek/deepseek-flash", until, "HTTP 429 provider rate limit after 4 attempts\n\ttoken=secret")
	got, ok := c.cooled("deepseek/deepseek-flash")
	if !ok || got.Before(until.Add(-time.Second)) {
		t.Fatalf("cooled = %v, %v", got, ok)
	}
	if stored := c.entries["deepseek/deepseek-flash"].Cause; strings.Contains(stored, "secret") || strings.ContainsAny(stored, "\n\t") {
		t.Fatalf("cause was not bounded to one redacted line: %q", stored)
	}
	// A later report may extend; an earlier or stale one never shortens a
	// live cooldown.
	c.cool("deepseek/deepseek-flash", time.Now().Add(2*time.Minute), "later evidence")
	later := c.entries["deepseek/deepseek-flash"]
	if !time.UnixMilli(later.Until).After(until) {
		t.Fatalf("later evidence did not extend: %v", later)
	}
	c.cool("deepseek/deepseek-flash", time.Now().Add(-time.Minute), "stale evidence")
	if got := c.entries["deepseek/deepseek-flash"]; got.Until != later.Until {
		t.Fatalf("stale evidence changed a live cooldown: %v", got)
	}
}

func TestPiCooldownPersistsSharedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi-cooldown.json")
	c := newPiCooldown(path)
	until := time.Now().Add(time.Minute).UnixMilli()
	c.cool("deepseek/deepseek-flash", time.UnixMilli(until), "HTTP 429 provider rate limit")
	c.cool("not-a-ref", time.Now().Add(time.Minute), "ignored")

	var doc struct {
		Entries map[string]struct {
			Until int64  `json:"until"`
			Cause string `json:"cause"`
		} `json:"entries"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("cooldown file was not persisted: %v", err)
	}
	if json.Unmarshal(data, &doc) != nil || len(doc.Entries) != 1 {
		t.Fatalf("cooldown file = %s", data)
	}
	if doc.Entries["deepseek/deepseek-flash"].Until != until {
		t.Fatalf("file entry = %+v", doc.Entries)
	}
	// A second daemon-side instance adopts the shared file, and expired
	// entries never come back.
	reloaded := newPiCooldown(path)
	if _, ok := reloaded.cooled("deepseek/deepseek-flash"); !ok {
		t.Fatal("reloaded cooldown lost the live entry")
	}
	past := time.Now().Add(-time.Second).UnixMilli()
	if err := os.WriteFile(path, fmt.Appendf(nil, `{"entries":{"deepseek/deepseek-flash":{"until":%d}}}`, past), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := newPiCooldown(path).cooled("deepseek/deepseek-flash"); ok {
		t.Fatal("expired entry was adopted")
	}
}

func TestPiCooldownReportParsing(t *testing.T) {
	secret := "fixture-private-value-732"
	for _, tc := range []struct {
		line, wantRef, wantCause, wantPrefix string
		ok                                   bool
	}{
		{line: "zai-coding-cn/glm-5.3-flash HTTP 429 provider rate limit after 4 attempts", wantRef: "zai-coding-cn/glm-5.3-flash", wantCause: "HTTP 429 provider rate limit after 4 attempts", ok: true},
		{line: "deepseek/deepseek-flash provider rate limit (code 1302) Authorization: Bearer " + secret, wantRef: "deepseek/deepseek-flash", wantPrefix: "provider rate limit (code 1302)", ok: true},
		{line: "deepseek-flash no reference", ok: false},
		{line: "/glm-5.3-flash empty provider", ok: false},
		{line: "only-a-reference", ok: false},
	} {
		ref, cause, ok := piCooldownReport(tc.line)
		if ok != tc.ok {
			t.Fatalf("piCooldownReport(%q) ok = %v", tc.line, ok)
		}
		if ok && (ref != tc.wantRef || strings.Contains(cause, secret) || strings.ContainsFunc(cause, unicode.IsControl) ||
			(tc.wantCause != "" && cause != tc.wantCause) || (tc.wantPrefix != "" && !strings.HasPrefix(cause, tc.wantPrefix))) {
			t.Fatalf("piCooldownReport(%q) = %q, %q", tc.line, ref, cause)
		}
	}
}

func TestPiRuntimeFallbackPlanArgs(t *testing.T) {
	// piRuntime only resolves node by name, so run the fixture on its own
	// PATH: the spec assertions must hold on hosts without an ambient Node
	// install too.
	bin := t.TempDir()
	writePiTestFile(t, filepath.Join(bin, "node"), "#!/bin/sh\nexit 0\n", 0o755)
	t.Setenv("PATH", bin)
	root := t.TempDir()
	entry := filepath.Join(root, "dist", "bundle", "cli.js")
	writePiTestFile(t, filepath.Join(root, "package.json"),
		`{"name":"@earendil-works/pi-coding-agent","version":"1.7.0"}`, 0600)
	writePiTestFile(t, entry, "", 0600)
	for _, module := range []string{"main.js", "cli/setup.js", "core/agent-session.js", "core/model-runtime.js", "core/settings-manager.js", "core/virtual-models.js"} {
		writePiTestFile(t, filepath.Join(root, "dist", module), "", 0600)
	}
	spec := []string{"--mode", "rpc", "--model", "zai-coding-cn/glm-5.3-flash"}
	_, managed, err := piRuntime(entry, spec, piFallbackPlan{
		primary: "zai-coding-cn/glm-5.3-flash", fallback: "deepseek/deepseek-flash", cooldown: "/state/pi-cooldown.json",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(managed, " ")
	for _, want := range []string{"--cv-fallback=deepseek/deepseek-flash", "--cv-cooldown=/state/pi-cooldown.json"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("managed spec missing %s: %s", want, joined)
		}
	}
	_, managed, err = piRuntime(entry, spec, piFallbackPlan{fallback: "deepseek/deepseek-flash"})
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range managed {
		if strings.HasPrefix(arg, "--cv-") {
			t.Fatalf("plan without a concrete primary kept backup arg %s", arg)
		}
	}
}

// piProviderCapture records the bounded projection of one loopback
// provider's requests so tests can assert what each physical model saw.
type piProviderCapture struct {
	requests atomic.Int32
	mu       sync.Mutex
	bodies   []string
}

func (c *piProviderCapture) count() int { return int(c.requests.Load()) }

func (c *piProviderCapture) record(model string, messages json.RawMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(messages) > 32*1024 {
		messages = messages[:32*1024]
	}
	c.bodies = append(c.bodies, fmt.Sprintf(`{"model":%q,"messages":%s}`, model, messages))
}

func (c *piProviderCapture) lastBody() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) == 0 {
		return ""
	}
	return c.bodies[len(c.bodies)-1]
}

func captureCompletions(t *testing.T, model string, serve func(n int, w http.ResponseWriter, r *http.Request)) (*piProviderCapture, http.Handler) {
	t.Helper()
	capture := &piProviderCapture{}
	return capture, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var payload struct {
			Model    string          `json:"model"`
			Messages json.RawMessage `json:"messages"`
		}
		if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Model != model ||
			r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("loopback request did not use the target model and fixture credentials")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		capture.record(payload.Model, payload.Messages)
		serve(int(capture.requests.Add(1)), w, r)
	})
}

func writePiStatus(w http.ResponseWriter, status int, contentType, body string) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	fmt.Fprint(w, body)
}

func writePiJSONError(w http.ResponseWriter, status int, body string) {
	writePiStatus(w, status, "application/json", body)
}

// newPiFallbackFixture gates the opt-in real Pi fixture and points the
// shipped zai-coding-cn and deepseek providers at fixed loopback servers.
// Dummy credentials exercise the real provider-specific API paths without
// contacting any external endpoint.
func newPiFallbackFixture(t *testing.T, zai, deepseek http.Handler) {
	t.Helper()
	if os.Getenv("CLICKVIBE_TEST_PI_RUNTIME") == "" {
		t.Skip("set CLICKVIBE_TEST_PI_RUNTIME=1 with the supported Pi package on PATH")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("no pi executable on PATH")
	}
	t.Setenv("PI_OFFLINE", "1")
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-key")
	t.Setenv("DEEPSEEK_API_KEY", "fixture-key")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Pi attempted a non-loopback request")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(proxy.Close)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(name, proxy.URL)
	}
	zaiServer := httptest.NewServer(zai)
	t.Cleanup(zaiServer.Close)
	deepseekServer := httptest.NewServer(deepseek)
	t.Cleanup(deepseekServer.Close)
	agentDir := t.TempDir()
	models := fmt.Sprintf(`{"providers":{"zai-coding-cn":{"baseUrl":%q,"apiKey":"fixture-key"},"deepseek":{"baseUrl":%q}}}`,
		zaiServer.URL+"/v1", deepseekServer.URL+"/v1")
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
}

func fallbackSessionConfig() SessionConfig {
	return SessionConfig{
		Role: config.Role{
			Backend: "pi", Model: "zai-coding-cn/glm-5.3-flash", FallbackModel: "deepseek/deepseek-flash",
		},
		SessionDir: "",
	}
}

// runFallbackTurn drives one real Pi turn through the managed launcher and
// waits for settlement, checking for secret leakage in every event and
// recording activity traces for assertions.
func runFallbackTurn(t *testing.T, d SessionDriver, ctx context.Context, prompt string) SessionEvent {
	t.Helper()
	if err := d.Send(ctx, prompt, SendSteer); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case ev, ok := <-d.Events():
			if !ok {
				t.Fatal("session closed before settlement")
			}
			if event, err := json.Marshal(ev); err == nil {
				diagnostics := string(event) + fmt.Sprint(ev.Err)
				if strings.Contains(diagnostics, "fixture-private-value-732") || strings.Contains(diagnostics, "fixture-key") {
					t.Fatal("upstream body or credentials leaked into daemon events")
				}
			}
			if ev.Kind == SessionActivity && ev.Trace.Action != "" {
				t.Logf("activity: %s %s", ev.Trace.Type, ev.Trace.Action)
			}
			if ev.Kind != SessionTurnFinished {
				continue
			}
			return ev
		}
	}
}

// TestPiFallbackSwitchAfterRateLimit verifies, against the installed Pi
// 1.7.0 and fixed loopback providers, that one structured Zhipu 1302 rate
// limit on the primary after a tool effect reroutes the failed inference to
// the physical backup within the same session and turn: the tool effect ran
// once, its result and the original history reached deepseek, and the
// omitted failed attempt did not.
func TestPiFallbackSwitchAfterRateLimit(t *testing.T) {
	testPiFallbackAfterTool(t, `{"error":{"code":"1302","message":"busy fixture-private-value-732"}}`, "HTTP 429 provider rate limit (code 1302)")
}

func TestPiFallbackQuotaAfterTool(t *testing.T) {
	testPiFallbackAfterTool(t, `{"error":{"code":1308,"message":"fixture-private-value-732"}}`, "HTTP 429 provider quota or billing limit")
}

func TestPiFallbackBillingAfterTool(t *testing.T) {
	testPiFallbackAfterTool(t, `{"error":{"message":"Billing limit reached fixture-private-value-732"}}`, "HTTP 429 provider quota or billing limit")
}

func testPiFallbackAfterTool(t *testing.T, body, wantCause string) {
	t.Helper()
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			writePiFixtureStream(w, `{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo once >> tool-count\"}"}}]}`, "tool_calls")
			return
		}
		writePiJSONError(w, http.StatusTooManyRequests, body)
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	newPiFallbackFixture(t, zai, deepseek)

	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	// Detached session: the same production path detached Workers use, so
	// shim stderr cooldown reports flow through the transport.
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	shimtest.RegisterRuntime(t, root)
	d := NewDetachedSessions(cli, root, binary).New(ShimIdentity{TaskID: "fixture", ActorID: "worker", Role: "worker"})
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err != nil || ev.Text != "fixture success" {
		t.Fatalf("turn = %+v", ev)
	}
	if ev.PiModelRef != "zai-coding-cn/glm-5.3-flash" {
		t.Fatalf("reported model ref = %q", ev.PiModelRef)
	}
	if got, err := os.ReadFile(filepath.Join(cfg.WorkDir, "tool-count")); err != nil || string(got) != "once\n" {
		t.Fatalf("tool effect = %q, %v", got, err)
	}
	if zaiCapture.count() != 2 {
		t.Fatalf("primary requests = %d", zaiCapture.count())
	}
	if deepseekCapture.count() != 1 {
		t.Fatalf("backup requests = %d", deepseekCapture.count())
	}
	backup := deepseekCapture.lastBody()
	for _, want := range []string{`"role":"tool"`, `"role":"user"`, `tool-count`} {
		if !strings.Contains(backup, want) {
			t.Fatalf("backup request missing %s: %s", want, backup)
		}
	}
	if strings.Contains(backup, "HTTP 429") || strings.Contains(backup, "fixture-private-value-732") {
		t.Fatal("omitted failed attempt leaked into the backup request")
	}
	// The shim reported the primary limit and the daemon persisted the
	// shared, expiry-aware cooldown for every opted-in Worker.
	awaitPiCooldown(t, shared, cfg.Role.Model, wantCause)
}

func awaitPiCooldown(t *testing.T, path, model, wantCause string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if err == nil {
			var state struct {
				Entries map[string]piCooldownEntry `json:"entries"`
			}
			if err := json.Unmarshal(data, &state); err != nil {
				t.Fatal(err)
			}
			if entry, ok := state.Entries[model]; ok {
				if entry.Cause != wantCause || entry.Until <= time.Now().UnixMilli() || strings.Contains(string(data), "fixture-private-value-732") {
					t.Fatalf("unexpected cooldown for %s: %s", model, data)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing cooldown for %s: %s, %v", model, data, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPiFallbackBothLimited verifies that when both routes answer with rate
// limit evidence, the Worker turn fails once with one bounded single-line
// redacted cause naming both models, and both models enter the shared
// cooldown for later turns and sessions.
func TestPiFallbackBothLimited(t *testing.T) {
	testPiFallbackBothLimited(t, http.StatusTooManyRequests, `{"error":{"code":"1302","message":"busy","token":"fixture-private-value-732"}}`, "HTTP 429 provider rate limit (code 1302)")
}

func TestPiFallbackQuotaAndRateLimit(t *testing.T) {
	testPiFallbackBothLimited(t, http.StatusBadRequest, `{"error":{"type":"insufficient_quota","message":"fixture-private-value-732"}}`, "HTTP 400 provider quota or billing limit")
}

func TestPiFallbackBillingAndRateLimit(t *testing.T) {
	testPiFallbackBothLimited(t, http.StatusPaymentRequired, `{"error":{"message":"Quota exhausted"}}`, "HTTP 402 provider quota or billing limit")
}

func testPiFallbackBothLimited(t *testing.T, status int, body, primaryCause string) {
	t.Helper()
	const secret = "fixture-private-value-732"
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiJSONError(w, status, body)
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiStatus(w, http.StatusTooManyRequests, "text/plain; charset=utf-8", "Too many requests "+secret)
	})
	newPiFallbackFixture(t, zai, deepseek)

	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err == nil || ev.Aborted {
		t.Fatalf("turn = %+v", ev)
	}
	if zaiCapture.count() != 1 || deepseekCapture.count() != 1 {
		t.Fatalf("armed routes must each see exactly one request: zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
	cause := ev.Err.Error()
	for _, want := range []string{"zai-coding-cn/glm-5.3-flash: " + primaryCause, "deepseek/deepseek-flash: HTTP 429 provider rate limit"} {
		if !strings.Contains(cause, want) {
			t.Fatalf("failure cause missing %s: %q", want, cause)
		}
	}
	if strings.Contains(cause, "unavailable") || strings.Contains(cause, "clickvibe_provider_limited") {
		t.Fatalf("both attempts must carry clean provider evidence: %q", cause)
	}
	if strings.ContainsFunc(cause, unicode.IsControl) || len(cause) > 600 || strings.Contains(cause, secret) {
		t.Fatalf("failure cause is not one bounded redacted line: %q", cause)
	}
	awaitPiCooldown(t, shared, cfg.Role.Model, primaryCause)
	awaitPiCooldown(t, shared, cfg.Role.FallbackModel, "HTTP 429 provider rate limit")
}

// TestPiFallbackAuthDoesNotSwitch verifies that a definitive authentication
// rejection on the primary never reroutes, leaves the backup untouched, and
// records no cooldown.
func TestPiFallbackAuthDoesNotSwitch(t *testing.T) {
	testPiFallbackRejected(t, http.StatusUnauthorized, `{"error":{"code":1302,"message":"rate limit","token":"fixture-private-value-732"}}`, "authentication")
}

func TestPiFallbackQuotaGuards(t *testing.T) {
	t.Run("auth", func(t *testing.T) {
		testPiFallbackRejected(t, http.StatusForbidden, `{"error":{"code":"billing_error"}}`, "authentication")
	})
	t.Run("context", func(t *testing.T) {
		testPiFallbackRejected(t, http.StatusTooManyRequests, `{"error":{"code":1308,"type":"context_length_exceeded"}}`, "context window exceeded")
	})
	t.Run("model", func(t *testing.T) {
		testPiFallbackRejected(t, http.StatusTooManyRequests, `{"error":{"code":"model_not_found","message":"Quota exceeded"}}`, "model unavailable")
	})
	t.Run("parameter", func(t *testing.T) {
		testPiFallbackRejected(t, http.StatusTooManyRequests, `{"error":{"code":"invalid_parameter","message":"Invalid parameter: billing"}}`, "invalid inference parameter")
	})
	t.Run("ambiguous", func(t *testing.T) {
		testPiFallbackRejected(t, http.StatusServiceUnavailable, `{"error":{"message":"Billing service temporarily unavailable"}}`, "provider quota or billing limit")
	})
}

func testPiFallbackRejected(t *testing.T, status int, body, wantCause string) {
	t.Helper()
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiJSONError(w, status, body)
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		t.Error("backup served a non-switchable failure")
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	newPiFallbackFixture(t, zai, deepseek)

	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err == nil || !strings.Contains(ev.Err.Error(), wantCause) {
		t.Fatalf("turn = %+v", ev)
	}
	if zaiCapture.count() != 1 || deepseekCapture.count() != 0 {
		t.Fatalf("request counts zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
	if _, err := os.Stat(shared); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("non-switchable failure recorded cooldown: %v", err)
	}
}

// TestPiFallbackCooledModelsAreSkipped verifies the daemon-shared cooldown:
// a cooled primary is skipped before any inference, a fresh Worker process
// in the same daemon observes it, and after expiry a later new turn prefers
// the recovered primary.
func TestPiFallbackCooledModelsAreSkipped(t *testing.T) {
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiFixtureStream(w, `{"content":"primary recovered"}`, "stop")
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	newPiFallbackFixture(t, zai, deepseek)

	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	cooldown := shared
	// The shared file also carries expired filler entries beyond the reader's
	// cap; only live evidence may survive the bound.
	var entries []string
	for filler := 0; filler < 40; filler++ {
		entries = append(entries, fmt.Sprintf(`"filler/model-%03d":{"until":%d,"cause":"expired"}`, filler, time.Now().Add(-time.Minute).UnixMilli()))
	}
	entries = append(entries, fmt.Sprintf(`"zai-coding-cn/glm-5.3-flash":{"until":%d,"cause":"HTTP 429 provider rate limit after 4 attempts"}`, time.Now().Add(1200*time.Millisecond).UnixMilli()))
	document := fmt.Sprintf(`{"entries":{%s}}`, strings.Join(entries, ","))
	if err := os.WriteFile(cooldown, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err != nil || ev.Text != "fixture success" {
		t.Fatalf("cooled-primary turn = %+v", ev)
	}
	if zaiCapture.count() != 0 || deepseekCapture.count() != 1 {
		t.Fatalf("cooled primary was consulted: zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
	if !strings.Contains(deepseekCapture.lastBody(), `"role":"user"`) {
		t.Fatal("backup request missing the user prompt")
	}
	// After the shared cooldown expires, a resumed session in a fresh driver
	// process prefers GLM again: the new turn routes to the recovered primary.
	time.Sleep(1300 * time.Millisecond)
	resumed := NewSessionDriverWithCLI(cli)
	defer resumed.Close()
	resumedCfg := cfg
	resumedCfg.SessionID = ev.SessionID
	if err := resumed.Start(ctx, resumedCfg); err != nil {
		t.Fatal(err)
	}
	ev = runFallbackTurn(t, resumed, ctx, "Follow up on the model fixture.")
	if ev.Err != nil || ev.Text != "primary recovered" {
		t.Fatalf("resumed turn = %+v", ev)
	}
	if zaiCapture.count() != 1 || deepseekCapture.count() != 1 {
		t.Fatalf("post-expiry counts zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
}

// TestPiFallbackAllCooledStopsWithoutInference verifies that a Worker whose
// two routes are both cooling stops immediately with both bounded causes and
// makes no inference requests.
func TestPiFallbackAllCooledStopsWithoutInference(t *testing.T) {
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		t.Error("cooled primary served a request")
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		t.Error("cooled backup served a request")
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	newPiFallbackFixture(t, zai, deepseek)

	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	document := fmt.Sprintf(`{"entries":{"zai-coding-cn/glm-5.3-flash":{"until":%d,"cause":"HTTP 429 provider rate limit after 4 attempts"},"deepseek/deepseek-flash":{"until":%d,"cause":"HTTP 429 provider rate limit after 1 attempt"}}}`,
		time.Now().Add(time.Minute).UnixMilli(), time.Now().Add(time.Minute).UnixMilli())
	if err := os.WriteFile(shared, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err == nil {
		t.Fatalf("all-cooled turn = %+v", ev)
	}
	cause := ev.Err.Error()
	for _, want := range []string{"zai-coding-cn/glm-5.3-flash", "deepseek/deepseek-flash", "HTTP 429 provider rate limit"} {
		if !strings.Contains(cause, want) {
			t.Fatalf("failure cause missing %s: %q", want, cause)
		}
	}
	if strings.ContainsFunc(cause, unicode.IsControl) || len(cause) > 600 {
		t.Fatalf("failure cause is not one bounded line: %q", cause)
	}
	if zaiCapture.count() != 0 || deepseekCapture.count() != 0 {
		t.Fatalf("cooled models served requests: zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
}

// TestPiFallbackAbortStopsAlternate verifies that aborting during the
// primary's rate-limit window cancels the turn, never consults the backup,
// records no cooldown and releases the Pi turn slot.
func TestPiFallbackAbortStopsAlternate(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		writePiFixtureStream(w, `{"content":"primary recovered"}`, "stop")
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		t.Error("backup served an aborted turn")
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	newPiFallbackFixture(t, zai, deepseek)

	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := d.Send(ctx, "Use the model fixture.", SendSteer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	abortCtx, stopAbort := context.WithTimeout(ctx, 5*time.Second)
	err := d.Abort(abortCtx)
	stopAbort()
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case ev, ok := <-d.Events():
			if !ok {
				t.Fatal("session closed before settlement")
			}
			if ev.Kind != SessionTurnFinished {
				continue
			}
			if !ev.Aborted || ev.Err != nil {
				t.Fatalf("aborted turn = %+v", ev)
			}
			if deepseekCapture.count() != 0 {
				t.Fatalf("backup requests after abort = %d", deepseekCapture.count())
			}
			if _, err := os.Stat(shared); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("aborted turn recorded cooldown: %v", err)
			}
			// The slot was released: the same session accepts another turn.
			ev = runFallbackTurn(t, d, ctx, "Follow up on the model fixture.")
			if ev.Err != nil || ev.Text != "primary recovered" {
				t.Fatalf("follow-up turn = %+v", ev)
			}
			if zaiCapture.count() != 2 || deepseekCapture.count() != 0 {
				t.Fatalf("post-abort counts zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
			}
			return
		}
	}
}

// TestPiFallbackPure400With1302Switches isolates the structured Zhipu 1302
// trigger: a definitive HTTP 400 carrying code 1302 (after the existing
// classifier guards) routes the failed inference to the backup on the first
// attempt, with no same-model replay on either route.
func TestPiFallbackPure400With1302Switches(t *testing.T) {
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiJSONError(w, http.StatusBadRequest, `{"error":{"code":"1302","message":"busy"}}`)
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	newPiFallbackFixture(t, zai, deepseek)

	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err != nil || ev.Text != "fixture success" {
		t.Fatalf("turn = %+v", ev)
	}
	if zaiCapture.count() != 1 || deepseekCapture.count() != 1 {
		t.Fatalf("armed routes must each see exactly one request: zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
	data, err := os.ReadFile(shared)
	if err != nil || !strings.Contains(string(data), "zai-coding-cn/glm-5.3-flash") {
		t.Fatalf("cooldown file = %s, %v", data, err)
	}
}

// TestPiFallbackArmedSkipsAmbiguousLimiterProse verifies that armed slots
// keep the strict evidence bar: legacy broader limiter prose (HTTP 503 with
// a limiter message) neither retries the same model nor triggers the backup,
// records no cooldown, and fails the turn once.
func TestPiFallbackArmedSkipsAmbiguousLimiterProse(t *testing.T) {
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiStatus(w, http.StatusServiceUnavailable, "text/plain; charset=utf-8", "Too many requests, retry later")
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		t.Error("ambiguous limiter prose must not reach the backup")
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	newPiFallbackFixture(t, zai, deepseek)

	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err == nil || !strings.Contains(ev.Err.Error(), "provider rate limit") {
		t.Fatalf("turn = %+v", ev)
	}
	if zaiCapture.count() != 1 || deepseekCapture.count() != 0 {
		t.Fatalf("ambiguous prose replayed: zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
	if _, err := os.Stat(shared); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ambiguous prose recorded cooldown: %v", err)
	}
}

// TestPiFallbackPrimaryExpiresDuringBackupLimit verifies the retry edge: a
// turn that began on the backup (primary cooling) whose backup request is
// rate limited considers the primary again once its live cooldown has
// expired, instead of rejecting with an unavailable cause.
func TestPiFallbackPrimaryExpiresDuringBackupLimit(t *testing.T) {
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiFixtureStream(w, `{"content":"primary recovered"}`, "stop")
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		// Hold the backup answer until the primary's short cooldown expires.
		time.Sleep(1200 * time.Millisecond)
		writePiJSONError(w, http.StatusTooManyRequests, `{"error":{"code":"1302","message":"busy"}}`)
	})
	newPiFallbackFixture(t, zai, deepseek)

	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	document := fmt.Sprintf(`{"entries":{"zai-coding-cn/glm-5.3-flash":{"until":%d,"cause":"HTTP 429 provider rate limit after 4 attempts"}}}`,
		time.Now().Add(900*time.Millisecond).UnixMilli())
	if err := os.WriteFile(shared, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err != nil || ev.Text != "primary recovered" {
		t.Fatalf("turn = %+v", ev)
	}
	if deepseekCapture.count() != 1 || zaiCapture.count() != 1 {
		t.Fatalf("route attempts deepseek=%d zai=%d", deepseekCapture.count(), zaiCapture.count())
	}
}

// TestPiFallbackBackupLimitDeclinesWhilePrimaryCooling verifies that a turn
// which started on the backup and whose backup request is rate limited
// reports the live primary cooldown cause rather than an unavailable cause,
// and cools the backup for other Workers.
func TestPiFallbackBackupLimitDeclinesWhilePrimaryCooling(t *testing.T) {
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		t.Error("cooling primary must not be consulted")
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiJSONError(w, http.StatusTooManyRequests, `{"error":{"code":"1302","message":"busy"}}`)
	})
	newPiFallbackFixture(t, zai, deepseek)

	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	document := fmt.Sprintf(`{"entries":{"zai-coding-cn/glm-5.3-flash":{"until":%d,"cause":"HTTP 429 provider rate limit after 4 attempts"}}}`,
		time.Now().Add(time.Minute).UnixMilli())
	if err := os.WriteFile(shared, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err == nil {
		t.Fatalf("turn = %+v", ev)
	}
	cause := ev.Err.Error()
	for _, want := range []string{"deepseek/deepseek-flash", "provider rate limit", "zai-coding-cn/glm-5.3-flash", "cooling"} {
		if !strings.Contains(cause, want) {
			t.Fatalf("failure cause missing %s: %q", want, cause)
		}
	}
	if strings.Contains(cause, "unavailable") {
		t.Fatalf("live primary cooldown must be reported, not unavailable: %q", cause)
	}
	if zaiCapture.count() != 0 || deepseekCapture.count() != 1 {
		t.Fatalf("attempts zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
	data, err := os.ReadFile(shared)
	if err != nil || !strings.Contains(string(data), "deepseek/deepseek-flash") {
		t.Fatalf("cooldown file = %s, %v", data, err)
	}
}

// TestPiCooldownBoundsStorageAndFiltersExpired verifies that shared cooldown
// storage stays bounded: expired entries are dropped before any cap, the
// bound keeps the latest-expiring evidence, extend-only updates survive, and
// persisted files never carry expired entries.
func TestPiCooldownBoundsStorageAndFiltersExpired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi-cooldown.json")
	c := newPiCooldown(path)
	for i := 0; i < piCooldownMaxEntries+28; i++ {
		c.cool(fmt.Sprintf("provider/model-%03d", i), time.Now().Add(time.Duration(i+1)*time.Minute), "HTTP 429 provider rate limit")
	}
	if len(c.entries) != piCooldownMaxEntries {
		t.Fatalf("entries = %d, want bounded %d", len(c.entries), piCooldownMaxEntries)
	}
	if _, ok := c.entries["provider/model-000"]; ok {
		t.Fatal("bound dropped the latest-expiring entry instead of the earliest")
	}
	if _, ok := c.entries[fmt.Sprintf("provider/model-%03d", piCooldownMaxEntries+27)]; !ok {
		t.Fatal("latest entry was dropped by the bound")
	}
	// An expired entry never survives persistence or a reload.
	c.entries["provider/expired"] = piCooldownEntry{Until: time.Now().Add(-time.Minute).UnixMilli(), Cause: "stale"}
	c.cool("provider/fresh", time.Now().Add(2*time.Hour), "HTTP 429 provider rate limit")
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "provider/expired") {
		t.Fatalf("persisted file kept an expired entry: %s, %v", data, err)
	}
	reloaded := newPiCooldown(path)
	if len(reloaded.entries) != piCooldownMaxEntries {
		t.Fatalf("reloaded entries = %d, want bounded %d", len(reloaded.entries), piCooldownMaxEntries)
	}
	if _, ok := reloaded.entries["provider/fresh"]; !ok {
		t.Fatal("fresh live entry lost across reload")
	}
	if _, ok := reloaded.entries["provider/expired"]; ok {
		t.Fatal("expired entry was adopted from the file")
	}
}

// TestPiFallbackChainBoundedToTwoAttempts verifies that one retry chain
// keeps its attempt evidence across consecutive failed models even when the
// first model's cooldown expires during the second request: the route
// declines after exactly two attempts, naming each model's own rate-limit
// evidence rather than a cooling or unavailable placeholder. The launcher
// cooldown TTL is shortened through the daemon's own knob so the first
// model's evidence genuinely expires before the second verdict arrives.
func TestPiFallbackChainBoundedToTwoAttempts(t *testing.T) {
	originalTTL := piCooldownTTL
	piCooldownTTL = 400 * time.Millisecond
	t.Cleanup(func() { piCooldownTTL = originalTTL })
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiJSONError(w, http.StatusTooManyRequests, `{"error":{"code":"1302","message":"busy"}}`)
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		// Hold the backup verdict until the primary's short cooldown expires.
		time.Sleep(900 * time.Millisecond)
		writePiStatus(w, http.StatusTooManyRequests, "text/plain; charset=utf-8", "Too many requests")
	})
	newPiFallbackFixture(t, zai, deepseek)

	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err == nil {
		t.Fatalf("turn = %+v", ev)
	}
	cause := ev.Err.Error()
	for _, want := range []string{"zai-coding-cn/glm-5.3-flash", "deepseek/deepseek-flash"} {
		if !strings.Contains(cause, want) {
			t.Fatalf("failure cause missing %s: %q", want, cause)
		}
	}
	if got := strings.Count(cause, "provider rate limit"); got != 2 {
		t.Fatalf("failure cause must carry both attempts' rate-limit evidence, got %d: %q", got, cause)
	}
	if strings.Contains(cause, "cooling") || strings.Contains(cause, "unavailable") {
		t.Fatalf("both attempts have evidence; cause must not use placeholders: %q", cause)
	}
	if zaiCapture.count() != 1 || deepseekCapture.count() != 1 {
		t.Fatalf("retry chain must be bounded to two attempts: zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
	data, err := os.ReadFile(shared)
	if err != nil || !strings.Contains(string(data), "deepseek/deepseek-flash") {
		t.Fatalf("cooldown file = %s, %v", data, err)
	}
}

// runDegradedBackupTurn drives one degraded backup configuration (catalog or
// credentials missing) and asserts the configured physical primary keeps
// serving with legacy single-model behavior across a fresh turn and a
// resumed session, while the backup is never contacted.
func runDegradedBackupTurn(t *testing.T, cfg SessionConfig, cli CLI, zaiCapture *piProviderCapture, deepseekCapture *piProviderCapture, shared string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	d := NewSessionDriverWithCLI(cli)
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ev := runFallbackTurn(t, d, ctx, "Use the model fixture.")
	if ev.Err != nil || ev.Text != "fixture success" || ev.PiModelRef != "zai-coding-cn/glm-5.3-flash" {
		t.Fatalf("degraded turn = %+v", ev)
	}
	if zaiCapture.count() != 1 || deepseekCapture.count() != 0 {
		t.Fatalf("degraded requests zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
	if _, err := os.Stat(shared); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("degraded setup recorded cooldown: %v", err)
	}
	// A resumed session keeps the physical primary on the same degraded setup.
	resumed := NewSessionDriverWithCLI(cli)
	defer resumed.Close()
	resumedCfg := cfg
	resumedCfg.SessionID = ev.SessionID
	if err := resumed.Start(ctx, resumedCfg); err != nil {
		t.Fatal(err)
	}
	ev = runFallbackTurn(t, resumed, ctx, "Follow up on the model fixture.")
	if ev.Err != nil || ev.Text != "fixture success" || ev.PiModelRef != "zai-coding-cn/glm-5.3-flash" {
		t.Fatalf("resumed degraded turn = %+v", ev)
	}
	if zaiCapture.count() != 2 || deepseekCapture.count() != 0 {
		t.Fatalf("resumed degraded requests zai=%d deepseek=%d", zaiCapture.count(), deepseekCapture.count())
	}
}

// TestPiFallbackDegradedWithoutBackupCredentials verifies that a configured
// backup without credentials degrades to the correct physical primary with
// legacy behavior, including across resume.
func TestPiFallbackDegradedWithoutBackupCredentials(t *testing.T) {
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		t.Error("degraded backup without credentials must not be contacted")
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	// Same loopback providers as the armed fixture, but without any
	// DeepSeek credential so the shipped provider stays unconfigured.
	if os.Getenv("CLICKVIBE_TEST_PI_RUNTIME") == "" {
		t.Skip("set CLICKVIBE_TEST_PI_RUNTIME=1 with the supported Pi package on PATH")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("no pi executable on PATH")
	}
	t.Setenv("PI_OFFLINE", "1")
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-key")
	previousKey, hadKey := os.LookupEnv("DEEPSEEK_API_KEY")
	if err := os.Unsetenv("DEEPSEEK_API_KEY"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadKey {
			_ = os.Setenv("DEEPSEEK_API_KEY", previousKey)
		}
	})
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Pi attempted a non-loopback request")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(proxy.Close)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(name, proxy.URL)
	}
	zaiServer := httptest.NewServer(zai)
	t.Cleanup(zaiServer.Close)
	deepseekServer := httptest.NewServer(deepseek)
	t.Cleanup(deepseekServer.Close)
	agentDir := t.TempDir()
	models := fmt.Sprintf(`{"providers":{"zai-coding-cn":{"baseUrl":%q,"apiKey":"fixture-key"},"deepseek":{"baseUrl":%q}}}`,
		zaiServer.URL+"/v1", deepseekServer.URL+"/v1")
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)

	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	runDegradedBackupTurn(t, cfg, cli, zaiCapture, deepseekCapture, shared)
}

// TestPiFallbackDegradedWithUnknownBackupModel verifies that a configured
// backup missing from the Pi catalog degrades to the correct physical
// primary with legacy behavior, including across resume.
func TestPiFallbackDegradedWithUnknownBackupModel(t *testing.T) {
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		t.Error("degraded backup not in the catalog must not be contacted")
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	})
	newPiFallbackFixture(t, zai, deepseek)

	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	cfg := fallbackSessionConfig()
	cfg.WorkDir, cfg.SessionDir = t.TempDir(), t.TempDir()
	cfg.Role.FallbackModel = "deepseek/no-such-model"
	runDegradedBackupTurn(t, cfg, cli, zaiCapture, deepseekCapture, shared)
}
