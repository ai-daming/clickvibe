package server

// Issue #1090 capability-failure end-to-end acceptance (worker chain).
//
// Two independent scenarios run over the production handlers and a real
// local HTTP listener:
//
//  1. A real node.Serve process runs the actual #1079 CLI probe against a
//     controlled fixture codex that the platform sandbox cannot launch.
//     The probe result travels on the real heartbeat-paths /
//     heartbeat-capabilities routes into the real Server registry; the
//     Server exposes the online Runner as cli-unavailable/sandbox-refused
//     and refuses its claim without a lease, wait or failure.
//  2. A sole healthy Runner is registered through the real capability
//     heartbeat route, the project model is saved through the real
//     configuration API, then the Runner loses its heartbeat. Web Console
//     /api/status and the real Feishu connector both observe the blocked
//     project. The controlled Feishu provider rejects the first alert
//     attempt, forcing the Server to retry the same episode request ID;
//     after the provider recovers the alert is confirmed once and further
//     sampling rounds send no duplicate. Bringing the Runner back clears
//     the block and the next real HTTP claim receives work automatically.
//
// Declared substitutions (kept outside the production chain):
//   - the external Codex CLI is a deterministic shell fixture; the one
//     sandbox-refused case goes through node.Serve's real probe and real
//     sandbox wrapper. Linux uses real bwrap when present; if it is absent
//     the shared transparent stand-in replaces only the launcher. Darwin
//     runs real sandbox-exec in a normal native terminal; the shared
//     UseIfNestedDenied helper probes sandbox-exec once, and only when that
//     probe is denied replaces the launcher with the stand-in for the
//     probe run itself (in that case sandbox-exec was triggered only for
//     the denial check, not for the codex probe command);
//   - the Feishu provider is a local HTTP fake that records top-level
//     messages/history and can refuse a send without recording history;
//   - the Runner in scenario 2 reports a fully concluded capability block
//     through the real heartbeat HTTP route (its liveness/capability state
//     is controlled directly, while scenario 1 exercises the actual probe);
//   - the Server clock is the package's existing fake clock so heartbeat
//     expiry and retention are deterministic without sleeping 35 seconds.
//
// Run on Linux or native macOS from apps/:
//   go test ./internal/server -run 'TestCapabilityE2E1090' -count=1 -v

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	capE2ERunnerBootstrap = "aaaaaaaaaaaaaaaa"
	capE2ERunnerB         = "bbbbbbbbbbbbbbbb"
)

func capE2EServerURL(t *testing.T, s *Server, desk http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(s.Handler("exec-secret", "admin", "pass", desk))
	t.Cleanup(srv.Close)
	return srv.URL
}

func capE2EHTTP(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, url, err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	if _, err := out.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read %s %s: %v", method, url, err)
	}
	return resp, out.Bytes()
}

func capE2EBeat(t *testing.T, url, runnerID string, caps *p.RunnerCapabilities) {
	t.Helper()
	snap := p.RunnerSnapshot{
		ID: runnerID, Version: "dev", Capacity: 1,
		StartedAt:    time.Now().UTC(),
		Capabilities: caps,
	}
	resp, raw := capE2EHTTP(t, http.MethodPost, url+"/api/v1/exec/heartbeat-capabilities", snap,
		map[string]string{"Authorization": "Bearer exec-secret"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat-capabilities %s: %d %s", runnerID, resp.StatusCode, raw)
	}
}

func capE2ESetProjectModel(t *testing.T, url, project string, m *p.IdentityModel) ModelsConfigResult {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, url+"/api/models/config/project/"+project,
		bytes.NewReader(mustJSON(t, map[string]any{"model": m})))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "pass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out ModelsConfigResult
	if resp.StatusCode != http.StatusOK {
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(resp.Body)
		t.Fatalf("save project model %s: %d %s", project, resp.StatusCode, raw.String())
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode model save result: %v", err)
	}
	return out
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func capE2EStatus(t *testing.T, url string) statusView {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url+"/api/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "pass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var view statusView
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status: %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	return view
}

func capE2EProject(t *testing.T, url, name string) projectView {
	t.Helper()
	for _, pv := range capE2EStatus(t, url).Projects {
		if pv.Name == name {
			return pv
		}
	}
	t.Fatalf("project %q missing from /api/status", name)
	return projectView{}
}

func capE2EClaim(t *testing.T, url, runnerID string) (int, p.Job) {
	t.Helper()
	resp, raw := capE2EHTTP(t, http.MethodPost, url+"/api/v1/exec/"+p.ClaimAny, map[string]any{},
		map[string]string{
			"Authorization":         "Bearer exec-secret",
			"X-ClickVibe-Runner-ID": runnerID,
		})
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		t.Fatalf("claim %s: %d %s", runnerID, resp.StatusCode, raw)
	}
	var job p.Job
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &job); err != nil {
			t.Fatalf("decode job: %v (%s)", err, raw)
		}
	}
	return resp.StatusCode, job
}

func capE2ELeases(s *Server) int {
	s.leases.Lock()
	defer s.leases.Unlock()
	return len(s.active)
}

func capE2EDecisionNoWait(t *testing.T, pr p.Project, id string) {
	t.Helper()
	d := readDecisionOr(t, t.Context(), pr, id)
	if d.Wait != nil || d.Hold != "" || d.Lane != nil {
		t.Fatalf("capability refusal must leave no wait/hold/lane on %s: %+v", id, d)
	}
}

// capE2ECodexFixture writes a deterministic codex CLI. healthy answers the
// metadata login query and prints a version; refused answers the login query
// but exits nonzero for the sandbox launch self-check, which the actual node
// probe reports as unavailable/sandbox-refused.
func capE2ECodexFixture(t *testing.T, healthy bool) (bin, codexHome string) {
	t.Helper()
	bin = t.TempDir()
	codexHome = t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"login\" ] && [ \"$2\" = \"status\" ]; then echo 'Logged in using ChatGPT'; exit 0; fi\n"
	if healthy {
		script += "if [ \"$1\" = \"--version\" ]; then echo 'codex 0.99.0 fixture'; exit 0; fi\n"
	}
	script += "exit 3\n"
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("model = \"gpt-x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Keep the CLI probe deterministic (no ambient claude/codex/pi on PATH)
	// while leaving the Server's own git executable reachable.
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git for the server harness: %v", err)
	}
	if err := os.Symlink(gitPath, filepath.Join(bin, "git")); err != nil {
		t.Fatalf("link git into fixture PATH: %v", err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_API_KEY"} {
		t.Setenv(key, "")
	}
	return bin, codexHome
}

func capE2EWaitCapability(t *testing.T, s *Server, runnerID string, match func(*p.RunnerCapabilities) bool) *p.RunnerCapabilities {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		s.runnersMu.Lock()
		rec, ok := s.runners[runnerID]
		s.runnersMu.Unlock()
		if ok && rec.snap.Capabilities != nil && match(rec.snap.Capabilities) {
			return rec.snap.Capabilities
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("runner %s did not report the expected capability state within 15s", runnerID)
	return nil
}

// TestCapabilityE2E1090SandboxRefusedProbeBlocksDispatch drives the actual
// node probe through node.Serve against the live Server. The controlled
// codex cannot be launched under the Runner's real sandbox, so the probe
// reports unavailable/sandbox-refused over HTTP; the Server keeps the Runner
// online, exposes the diagnostic on /api/status, sends one deduped gap alert,
// and refuses its claim without a lease or wait.
func TestCapabilityE2E1090SandboxRefusedProbeBlocksDispatch(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	url := capE2EServerURL(t, s, &deskProbe{})

	// A bootstrap capable Runner lets the real config-time gate accept the
	// project requirement. It then ages out of the registry before the
	// sandbox-refused Runner registers, so only the probed Runner is online.
	capE2EBeat(t, url, capE2ERunnerBootstrap, fullCLICaps(map[string][]string{p.CLIToolCodex: {"gpt-x"}}))
	saved := capE2ESetProjectModel(t, url, pr.Name, &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"})
	if len(saved.MatchedRunners) != 1 || saved.MatchedRunners[0] != capE2ERunnerBootstrap {
		t.Fatalf("config gate matched runners = %v, want bootstrap %s", saved.MatchedRunners, capE2ERunnerBootstrap)
	}
	clock.Add(runnerRetention + time.Minute)

	capabilityE2ESandboxReady(t)
	bin, _ := capE2ECodexFixture(t, false)
	runtime := t.TempDir()
	runnerID := node.RunnerID(runtime)
	if runnerID == capE2ERunnerBootstrap {
		t.Fatal("fixture collision: probed runner reused bootstrap runner id")
	}
	// A controlled delayed toolchain path forces one prompt path-probe
	// nudge after the local CLI probe completes, so the second real
	// heartbeat carries the completed capability block without waiting the
	// production 10s beat interval.
	delayed := t.TempDir()
	delayedScript := "#!/bin/sh\nsleep 2\necho 'go1.99 delayed fixture'\n"
	if err := os.WriteFile(filepath.Join(delayed, "go"), []byte(delayedScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetRunnerPaths(context.Background(), runnerID, []RunnerPathInput{{Kind: p.PathKindToolchain, Path: delayed}}); err != nil {
		t.Fatalf("seed path probe nudge: %v", err)
	}

	cfg := node.Config{
		Name: "capability-e2e", Server: url, Runtime: runtime, Capacity: 1, PollSeconds: 1,
		Models: p.Models{
			Lead: []string{bin + "/codex"}, Worker: []string{bin + "/codex"}, Reviewer: []string{bin + "/codex"},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- node.Serve(ctx, cfg, "exec-secret", "", false, nil) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-serveErr:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("node.Serve exited: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Errorf("node.Serve did not stop within 4s")
		}
	}
	t.Cleanup(stop)

	caps := capE2EWaitCapability(t, s, runnerID, func(c *p.RunnerCapabilities) bool {
		for _, tool := range c.CLITools {
			if tool.Name == p.CLIToolCodex && tool.State == p.ObservationUnavailable && tool.Reason == p.CLIReasonSandboxRefused {
				return true
			}
		}
		return false
	})
	var observed *p.CLIToolObservation
	for i := range caps.CLITools {
		if caps.CLITools[i].Name == p.CLIToolCodex {
			observed = &caps.CLITools[i]
		}
	}
	if observed == nil || observed.Version != "" || observed.Sandbox == nil ||
		observed.Sandbox.State != p.ObservationUnavailable || observed.Sandbox.Reason != p.CLIReasonSandboxRefused {
		t.Fatalf("probed codex = %+v, want unavailable/sandbox-refused without a version in both blocks", observed)
	}
	stop()

	// The real Server exposes the online-but-refused Runner on /api/status.
	pv := capE2EProject(t, url, pr.Name)
	rc := pv.RuntimeCapability
	if rc == nil || !rc.Blocked || rc.Error != nil {
		t.Fatalf("status runtime_capability = %+v, want blocked without error", rc)
	}
	if len(rc.Requirements) == 0 || rc.Requirements[0].CLI != p.CLIToolCodex || rc.Requirements[0].Model != "gpt-x" {
		t.Fatalf("status requirements = %+v, want codex/gpt-x", rc.Requirements)
	}
	runnerFact, ok := rc.Runner(runnerID)
	if !ok || !runnerFact.Online || runnerFact.Satisfied {
		t.Fatalf("status runner %s = %+v (found=%v), want online/unsatisfied", runnerID, runnerFact, ok)
	}
	diag, ok := runtimeDiagnosticFor(runnerFact.Diagnostics, "", RuntimeCapabilityReasonCLIUnavailable)
	if !ok || diag.Cause != p.CLIReasonSandboxRefused || diag.State != p.ObservationUnavailable ||
		!strings.Contains(diag.Message, "sandbox-refused") {
		t.Fatalf("status diagnostic = %+v (found=%v), want cli-unavailable/sandbox-refused", runnerFact.Diagnostics, ok)
	}

	// The real claim route refuses the online sandbox-refused Runner: no
	// lease, no wait/hold/lane movement.
	code, _ := capE2EClaim(t, url, runnerID)
	if code != http.StatusNoContent {
		t.Fatalf("sandbox-refused runner claim = %d, want 204 no work", code)
	}
	if capE2ELeases(s) != 0 {
		t.Fatalf("refused claim created a lease: %d", capE2ELeases(s))
	}
	capE2EDecisionNoWait(t, pr, "opaque")

	// One deduped business-readable gap alert is generated for the blocked
	// project and repeats of the unchanged sampling round send nothing.
	var projects, requests, texts []string
	s.OnRuntimeAlert(func(project string) bool { return project == pr.Name },
		func(ctx context.Context, project, requestID, text string) p.NoticeReceiptStatus {
			projects = append(projects, project)
			requests = append(requests, requestID)
			texts = append(texts, text)
			return p.ReceiptConfirmed
		})
	s.runtimeAlertRound(context.Background())
	s.runtimeAlertRound(context.Background())
	if len(projects) != 1 || projects[0] != pr.Name || requests[0] == "" {
		t.Fatalf("alert attempts = %v / %v, want one confirmed deduped alert", projects, requests)
	}
	for _, want := range []string{pr.Name, "codex / gpt-x", runnerID, "sandbox-refused", "在线"} {
		if !strings.Contains(texts[0], want) {
			t.Fatalf("alert text missing %q:\n%s", want, texts[0])
		}
	}
}

// capE2EFeishu is a controlled local Feishu provider. It records every
// top-level send attempt and, when failSend is set, answers HTTP 500 without
// recording the message in history: the connector's reconciliation then
// proves the message absent and reports a definite non-send, so the Server
// keeps the episode unarmed and retries the same request ID.
type capE2EFeishu struct {
	mu         sync.Mutex
	failSend   bool
	nextID     int
	attempts   []capE2EFeishuAttempt
	history    []capE2EFeishuHistory
	tokenCalls int
}

type capE2EFeishuAttempt struct {
	chat, uuid, text, content string
	status                    int
}

type capE2EFeishuHistory struct {
	id, content string
}

func (f *capE2EFeishu) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.tokenCalls++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"tok-e2e","expire":7200}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("receive_id_type") != "chat_id" {
			http.Error(w, "want chat_id", http.StatusBadRequest)
			return
		}
		var req struct {
			ReceiveID string `json:"receive_id"`
			UUID      string `json:"uuid"`
			MsgType   string `json:"msg_type"`
			Content   string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode feishu send: %v", err)
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		var body struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(req.Content), &body); err != nil {
			t.Errorf("decode feishu content: %v", err)
			http.Error(w, "bad content", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		fail := f.failSend
		idx := len(f.attempts)
		f.attempts = append(f.attempts, capE2EFeishuAttempt{
			chat: req.ReceiveID, uuid: req.UUID, text: body.Text, content: req.Content,
		})
		f.mu.Unlock()
		if fail {
			f.mu.Lock()
			f.attempts[idx].status = http.StatusInternalServerError
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":99991672,"msg":"controlled feishu send failure"}`)
			return
		}
		f.mu.Lock()
		f.nextID++
		id := fmt.Sprintf("om_e2e_%d", f.nextID)
		f.history = append(f.history, capE2EFeishuHistory{id: id, content: req.Content})
		f.attempts[idx].status = http.StatusOK
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
	})
	mux.HandleFunc("GET /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		type histItem struct {
			MessageID string `json:"message_id"`
			RootID    string `json:"root_id,omitempty"`
			MsgType   string `json:"msg_type"`
			Body      struct {
				Content string `json:"content"`
			} `json:"body"`
			Sender struct {
				ID         string `json:"id"`
				SenderType string `json:"sender_type"`
			} `json:"sender"`
		}
		f.mu.Lock()
		rawHistory := append([]capE2EFeishuHistory(nil), f.history...)
		f.mu.Unlock()
		items := make([]histItem, 0, len(rawHistory))
		for _, h := range rawHistory {
			var it histItem
			it.MessageID = h.id
			it.MsgType = "text"
			it.Body.Content = h.content
			it.Sender.ID = "cli_e2e"
			it.Sender.SenderType = "app"
			items = append(items, it)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"items": items, "has_more": false},
		})
	})
	return mux
}

func (f *capE2EFeishu) attemptsSnapshot() []capE2EFeishuAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capE2EFeishuAttempt(nil), f.attempts...)
}

func (f *capE2EFeishu) setFail(v bool) {
	f.mu.Lock()
	f.failSend = v
	f.mu.Unlock()
}

func capE2EReplyUUID(key string) string {
	sum := sha256.Sum256([]byte(key))
	out := hex.EncodeToString(sum[:])
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}

// TestCapabilityE2E1090OfflineAlertDedupFailureRecovery covers the sole
// healthy Runner going offline: Web Console status and the real Feishu
// connector both show the clear gap, the alert is retried identically after
// a controlled provider failure and then deduped, and a returning Runner
// receives the next claim automatically.
func TestCapabilityE2E1090OfflineAlertDedupFailureRecovery(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now

	provider := &capE2EFeishu{failSend: true}
	providerSrv := httptest.NewServer(provider.handler(t))
	t.Cleanup(providerSrv.Close)

	connectorDir := t.TempDir()
	writeWorkFile(t, connectorDir, "connector-state.json", `{"next_conv":1,"convs":{
		"c1":{"id":"c1","kind":"feishu","user":"feishu:group:oc_group:om_topic:ou_e2e","project":"demo","chat":"oc_group","root":"om_topic","bot":"cli_e2e"}
	}}`)
	ui, err := connector.New(s, connector.Config{
		DataDir: connectorDir,
		Feishu: connector.FeishuConfig{
			BaseURL: providerSrv.URL, AppID: "cli_e2e", AppSecret: "fs-secret-e2e",
			VerificationToken: "verify-e2e", Project: pr.Name, AllowedUsers: []string{"ou_e2e"},
		},
	})
	if err != nil {
		t.Fatalf("connector.New: %v", err)
	}
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for !ui.FeishuDrained() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		drainReworkNotices761(t, s)
	})
	url := capE2EServerURL(t, s, ui)

	// Save the project model through the real config-time gate with one
	// healthy Runner online.
	capE2EBeat(t, url, capE2ERunnerB, fullCLICaps(map[string][]string{p.CLIToolCodex: {"gpt-x"}}))
	model := &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}
	saved := capE2ESetProjectModel(t, url, pr.Name, model)
	if len(saved.MatchedRunners) != 1 || saved.MatchedRunners[0] != capE2ERunnerB {
		t.Fatalf("config gate matched runners = %v, want %s", saved.MatchedRunners, capE2ERunnerB)
	}
	healthy := capE2EProject(t, url, pr.Name).RuntimeCapability
	if healthy == nil || healthy.Blocked || healthy.Required() == false {
		t.Fatalf("healthy status = %+v, want required and unblocked", healthy)
	}

	// The sole healthy Runner misses its heartbeat window. The real status
	// route and the claim gate must both expose the gap immediately.
	clock.Add(runnerOfflineAfter + time.Second)
	blocked := capE2EProject(t, url, pr.Name).RuntimeCapability
	if blocked == nil || !blocked.Blocked || blocked.Error != nil {
		t.Fatalf("offline status = %+v, want blocked without error", blocked)
	}
	runnerFact, ok := blocked.Runner(capE2ERunnerB)
	if !ok || runnerFact.Online || runnerFact.Satisfied {
		t.Fatalf("offline runner fact = %+v (found=%v), want offline/unsatisfied", runnerFact, ok)
	}
	diag, ok := runtimeDiagnosticFor(runnerFact.Diagnostics, "", RuntimeCapabilityReasonRunnerOffline)
	if !ok || diag.State != "offline" || !strings.Contains(diag.Message, "Runner 离线") {
		t.Fatalf("offline diagnostic = %+v (found=%v)", runnerFact.Diagnostics, ok)
	}
	code, _ := capE2EClaim(t, url, capE2ERunnerB)
	if code != http.StatusNoContent || capE2ELeases(s) != 0 {
		t.Fatalf("offline claim = %d leases=%d, want 204 and no lease", code, capE2ELeases(s))
	}
	capE2EDecisionNoWait(t, pr, "opaque")

	// Round 1: the provider refuses without recording history. The real
	// connector classifies it as a definite non-send; the Server keeps the
	// episode unarmed with one stable request ID.
	s.runtimeAlertRound(context.Background())
	attempts := provider.attemptsSnapshot()
	if len(attempts) != 1 || attempts[0].status != http.StatusInternalServerError {
		t.Fatalf("failed alert attempt = %+v, want one controlled HTTP 500", attempts)
	}
	st := s.readRuntimeAlertState(pr.Name)
	if st.RequestID == "" || st.Signature != blocked.Signature || st.Attempts != 1 ||
		st.ArmedAt != "" || st.Outcome != "not_sent" || st.Unresolved {
		t.Fatalf("state after controlled failure = %+v", st)
	}
	requestID := st.RequestID

	// Round 2: the provider recovers; the retry reuses the same episode
	// request ID (same provider uuid) and is confirmed once.
	provider.setFail(false)
	s.runtimeAlertRound(context.Background())
	attempts = provider.attemptsSnapshot()
	if len(attempts) != 2 {
		t.Fatalf("retry attempts = %d, want 2", len(attempts))
	}
	if attempts[1].uuid != attempts[0].uuid ||
		attempts[0].uuid != capE2EReplyUUID("runtime-alert/"+requestID) {
		t.Fatalf("retry uuid changed: first=%q second=%q want episode %q",
			attempts[0].uuid, attempts[1].uuid, capE2EReplyUUID("runtime-alert/"+requestID))
	}
	if attempts[1].status != http.StatusOK {
		t.Fatalf("retry status = %d, want 200", attempts[1].status)
	}
	delivered := attempts[1].text
	for _, want := range []string{
		"运行期能力失配", pr.Name, "codex / gpt-x", capE2ERunnerB, "离线", "Runner 离线",
		"告警回执编号 " + requestID,
	} {
		if !strings.Contains(delivered, want) {
			t.Fatalf("delivered alert missing %q:\n%s", want, delivered)
		}
	}
	for _, secret := range []string{"exec-secret", "fs-secret-e2e", "verify-e2e"} {
		if strings.Contains(delivered, secret) {
			t.Fatalf("delivered alert leaked %q:\n%s", secret, delivered)
		}
	}
	st = s.readRuntimeAlertState(pr.Name)
	if st.RequestID != requestID || st.Attempts != 2 || st.Outcome != "confirmed" || st.ArmedAt == "" {
		t.Fatalf("state after confirmed retry = %+v", st)
	}

	// Repeated unchanged sampling must not post a duplicate; the Web status
	// keeps the same clear blocked fact and signature.
	s.runtimeAlertRound(context.Background())
	s.runtimeAlertRound(context.Background())
	if len(provider.attemptsSnapshot()) != 2 {
		t.Fatalf("unchanged mismatch must stay deduped, attempts=%d", len(provider.attemptsSnapshot()))
	}
	stillBlocked := capE2EProject(t, url, pr.Name).RuntimeCapability
	if stillBlocked == nil || !stillBlocked.Blocked || stillBlocked.Signature != blocked.Signature {
		t.Fatalf("blocked status drifted across alert dedup: %+v (want signature %s)", stillBlocked, blocked.Signature)
	}

	// Recovery: the same Runner returns with the exact required capability;
	// Web status clears, the alert episode clears, and the next real claim
	// is admitted automatically with no cleanup.
	capE2EBeat(t, url, capE2ERunnerB, fullCLICaps(map[string][]string{p.CLIToolCodex: {"gpt-x"}}))
	recovered := capE2EProject(t, url, pr.Name).RuntimeCapability
	if recovered == nil || recovered.Blocked || recovered.Error != nil {
		t.Fatalf("recovered status = %+v, want unblocked", recovered)
	}
	rf, ok := recovered.Runner(capE2ERunnerB)
	if !ok || !rf.Online || !rf.Satisfied {
		t.Fatalf("recovered runner fact = %+v (found=%v)", rf, ok)
	}
	s.runtimeAlertRound(context.Background())
	if len(provider.attemptsSnapshot()) != 2 {
		t.Fatal("recovery must not send an alert")
	}
	if cleared := s.readRuntimeAlertState(pr.Name); cleared.Signature != "" || cleared.RequestID != "" {
		t.Fatalf("recovery must clear the alert episode, got %+v", cleared)
	}
	code, job := capE2EClaim(t, url, capE2ERunnerB)
	if code != http.StatusOK || job.Claim == "" || job.Project.Name != pr.Name || job.Issue.ID != "opaque" {
		t.Fatalf("recovered claim = %d %+v, want work for %s/opaque", code, job, pr.Name)
	}
}
