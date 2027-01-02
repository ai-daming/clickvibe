package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// TestHelperLaunchService is the re-exec'd test binary used as the fake
// prebuilt services. It is inert unless CV_LAUNCH_HELPER is set. The mode
// comes from CV_LAUNCH_HELPER for Server stand-ins; a program named
// clickvibe-runner* always runs as the long-running Runner stand-in.
//
//	server-badtoken  healthz ok, verify always 401.
//	server-oldbuild  healthz ok, verify 404 (no identity probe).
//	server-ok        healthz ok, authenticated verify, /api/status with the
//	                 imported project, per-project task summary and the
//	                 optional Runner row; serves until CV_HELPER_DONE exists.
//	exit-fast        writes one log line and exits non-zero immediately.
//	runner-loop      touches CV_HELPER_STARTED, polls CV_HELPER_DONE.
//
// TestMain routes the re-exec'd test binary into the fake prebuilt-service
// helper when CV_LAUNCH_HELPER is set: the helper never runs the package
// tests and never parses test flags. In a normal run it is inert.
func TestMain(m *testing.M) {
	if os.Getenv("CV_LAUNCH_HELPER") != "" {
		runHelperService()
	}
	os.Exit(m.Run())
}

func runHelperService() {
	mode := os.Getenv("CV_LAUNCH_HELPER")
	base := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if strings.Contains(base, "clickvibe-runner") {
		mode = "runner-loop"
	}
	switch mode {
	case "exit-fast":
		fmt.Fprintln(os.Stderr, "exit-fast: refusing to serve")
		os.Exit(3)
	case "runner-loop":
		_ = os.WriteFile(os.Getenv("CV_HELPER_STARTED"), []byte("started\n"), 0o600)
		deadline := time.Now().Add(2 * time.Minute)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(os.Getenv("CV_HELPER_DONE")); err == nil {
				os.Exit(0)
			}
			time.Sleep(50 * time.Millisecond)
		}
		os.Exit(1)
	case "server-ok", "server-badtoken", "server-oldbuild":
		runHelperServer(mode)
	}
	os.Exit(0)
}

func helperServerHandler(mode string) http.Handler {
	token := os.Getenv("CV_SERVER_TOKEN")
	project := os.Getenv("CV_HELPER_PROJECT")
	runnerID := os.Getenv("CV_HELPER_RUNNER_ID")
	onlineMarker := os.Getenv("CV_HELPER_RUNNER_ONLINE_MARKER")
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/api/v1/exec/verify", func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "server-badtoken":
			w.WriteHeader(http.StatusUnauthorized)
			return
		case "server-oldbuild":
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"projects":1,"issues":0}`))
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, _ *http.Request) {
		runners := []map[string]any{}
		online := runnerID != ""
		if online && onlineMarker != "" {
			data, err := os.ReadFile(onlineMarker)
			online = err == nil && string(data) == "started\n"
		}
		if online {
			runner := map[string]any{"id": runnerID, "online": true}
			if caps := os.Getenv("CV_HELPER_RUNNER_CAPS"); caps != "" {
				runner["capabilities"] = json.RawMessage(caps)
			}
			runners = append(runners, runner)
		}
		avail := 0
		if v := os.Getenv("CV_HELPER_AVAILABLE"); v != "" {
			fmt.Sscanf(v, "%d", &avail)
		}
		a := avail
		_ = json.NewEncoder(w).Encode(map[string]any{
			"runners":       runners,
			"projects":      []map[string]any{{"name": project}},
			"channels":      map[string]any{"intake": map[string]any{"state": "enabled"}},
			"project_tasks": []map[string]any{{"project": project, "running": 0, "available": &a}},
		})
	})
	return mux
}

func runHelperServer(mode string) {
	listen := os.Getenv("CV_HELPER_LISTEN")
	// Count real process starts so the single-writer assertions observe the
	// actual subprocess lifecycle, not an internal flag.
	if countFile := os.Getenv("CV_HELPER_COUNT"); countFile != "" {
		_ = os.WriteFile(countFile, []byte("started\n"), 0o600)
	}
	srv := &http.Server{Addr: listen, Handler: helperServerHandler(mode), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		os.Exit(2)
	}
	go func() { _ = srv.Serve(ln) }()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(os.Getenv("CV_HELPER_DONE")); err == nil {
			_ = srv.Close()
			os.Exit(0)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = srv.Close()
	os.Exit(0)
}

// launchTestHarness builds a confirmed root with the fake prebuilt programs
// (the re-exec'd test binary), the choice record and the service
// configuration, all through the entry's real resolution paths.
type launchTestHarness struct {
	t    *testing.T
	root string
	bin  string
	port string
	out  bytes.Buffer
	mode string
}

func newLaunchTestHarness(t *testing.T, mode string) *launchTestHarness {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().String()
	ln.Close()
	return &launchTestHarness{t: t, root: root, bin: bin,
		port: port[strings.LastIndex(port, ":")+1:], mode: mode}
}

// install copies the test binary as the named prebuilt program: the launch
// resolves and starts the real file, exactly as with a shipped artifact.
func (h *launchTestHarness) install(name string) string {
	h.t.Helper()
	target := filepath.Join(h.bin, name)
	src, err := os.Executable()
	if err != nil {
		h.t.Fatal(err)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0o755); err != nil {
		h.t.Fatal(err)
	}
	return target
}

func (h *launchTestHarness) serverConfigPath() string { return filepath.Join(h.root, "server.json") }
func (h *launchTestHarness) runnerConfigPath() string { return filepath.Join(h.root, "runner.json") }

func (h *launchTestHarness) writeServerConfig() {
	h.t.Helper()
	data, _ := json.Marshal(map[string]any{
		"listen":   "127.0.0.1:" + h.port,
		"data_dir": filepath.Join(h.root, "data"),
	})
	if err := os.WriteFile(h.serverConfigPath(), data, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *launchTestHarness) writeIntakeConfig(addr string) {
	h.t.Helper()
	data, _ := json.Marshal(map[string]any{
		"listen": addr,
		"server": "http://127.0.0.1:9",
		"model":  []string{"pi"},
	})
	if err := os.WriteFile(filepath.Join(h.root, "intake.json"), data, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *launchTestHarness) writeRunnerConfig(runtimeDir string) {
	h.t.Helper()
	data, _ := json.Marshal(map[string]any{
		"server":       "http://127.0.0.1:" + h.port,
		"runtime":      runtimeDir,
		"capacity":     1,
		"poll_seconds": 2,
		"models":       map[string]any{"lead": []any{}, "worker": []any{}, "reviewer": []any{}},
	})
	if err := os.WriteFile(h.runnerConfigPath(), data, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// serveRunningServer keeps the test Server's listener bound for the whole
// launch, including the Runner's status polling.
func (h *launchTestHarness) serveRunningServer() {
	h.t.Helper()
	server := httptest.NewServer(helperServerHandler(h.mode))
	h.t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		h.t.Fatal(err)
	}
	h.port = port
	h.writeServerConfig()
	h.writeRunnerConfig(filepath.Join(h.root, "runtime"))
}

func (h *launchTestHarness) postReady(services ServiceSet) *PostReadyContext {
	h.t.Helper()
	choices := Choices{Mode: ModeNew, Services: services, Hosting: HostingLocal}
	if services.Runner || services.Intake {
		choices.ModelCLI = "pi"
	}
	return NewPostReadyContext(NewContext(h.root, choices), nil)
}

func (h *launchTestHarness) entry() *Terminal { return &Terminal{Out: &h.out} }

func (h *launchTestHarness) serverURL() string { return "http://127.0.0.1:" + h.port }

// helperEnv sets the ambient environment the helper processes and the
// launch share, credentials included, exactly as a real run would carry
// them; the child service receives only its granted subset.
func (h *launchTestHarness) helperEnv(t *testing.T, extra map[string]string) {
	t.Helper()
	t.Setenv("CV_LAUNCH_HELPER", h.mode)
	t.Setenv("CV_HELPER_DONE", filepath.Join(h.root, "helper.done"))
	t.Setenv("CV_HELPER_LISTEN", "127.0.0.1:"+h.port)
	t.Setenv("CV_HELPER_PROJECT", "demo")
	t.Setenv("CV_HELPER_RUNNER_ONLINE_MARKER", "")
	t.Setenv("CV_SERVER_TOKEN", "tok-server")
	t.Setenv("CV_ADMIN_PASSWORD", "pw-admin")
	for k, v := range extra {
		t.Setenv(k, v)
	}
}

// shortenLaunchWaits bounds the launch waits for the test run and restores
// them afterwards.
func shortenLaunchWaits(t *testing.T) {
	t.Helper()
	savedPoll, savedStart, savedRunner, savedIntake, savedProbe := launchPollInterval, launchStartWait, launchRunnerWait, launchIntakeWait, launchProbeTimeout
	launchPollInterval = 50 * time.Millisecond
	launchStartWait = 5 * time.Second
	launchRunnerWait = 5 * time.Second
	launchIntakeWait = 5 * time.Second
	launchProbeTimeout = 500 * time.Millisecond
	t.Cleanup(func() {
		launchPollInterval, launchStartWait, launchRunnerWait, launchIntakeWait, launchProbeTimeout = savedPoll, savedStart, savedRunner, savedIntake, savedProbe
	})
}

// stopHelpers flips every helper's done file at cleanup and holds the
// window open briefly, so the detached helpers' 50ms poll observes it
// before t.TempDir removes the directory; no fake service outlives the
// test.
func stopHelpers(t *testing.T, h *launchTestHarness) {
	t.Helper()
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(h.root, "helper.done"), []byte("bye"), 0o600)
		_ = os.WriteFile(filepath.Join(h.root, "helper2.done"), []byte("bye"), 0o600)
		time.Sleep(700 * time.Millisecond)
	})
}

func TestLaunchEntryStartsServerAndReusesIt(t *testing.T) {
	shortenLaunchWaits(t)
	h := newLaunchTestHarness(t, "server-ok")
	h.install("clickvibe-server")
	h.writeServerConfig()
	stopHelpers(t, h)
	h.helperEnv(t, map[string]string{
		"CV_HELPER_COUNT": filepath.Join(h.root, "server.count"),
		"CV_HELPER_DONE":  filepath.Join(h.root, "helper.done"),
	})

	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res.Status != StatusReady {
		t.Fatalf("status = %s (%s / %s)", res.Status, res.Detail, res.RecoveryHint)
	}
	if res.ConsoleURL != h.serverURL()+"/?project=demo" {
		t.Fatalf("console URL = %q", res.ConsoleURL)
	}
	for _, want := range []string{"console: " + h.serverURL(), "project: demo", "logging out", "not unattended"} {
		if !strings.Contains(h.out.String(), want) {
			t.Fatalf("handoff output missing %q:\n%s", want, h.out.String())
		}
	}
	if !strings.Contains(h.out.String(), "no eligible issues yet") {
		t.Fatalf("creation entrance note missing:\n%s", h.out.String())
	}
	// The started instance is real and still serving after the entry returned.
	if ok, err := probeHealthz(context.Background(), h.serverURL()); !ok || err != nil {
		t.Fatalf("started server not reachable after entry returned: %v", err)
	}
	// A second run recognizes the running instance instead of starting a
	// second writer.
	h.out.Reset()
	res2 := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res2.Status != StatusReady {
		t.Fatalf("re-entry status = %s (%s)", res2.Status, res2.Detail)
	}
	if data, err := os.ReadFile(filepath.Join(h.root, "server.count")); err != nil {
		t.Fatalf("server never recorded a real start: %v", err)
	} else if starts := strings.Count(string(data), "started"); starts != 1 {
		t.Fatalf("second entry started another server process (starts = %d)", starts)
	}
}

func TestLaunchEntryRefusesOccupiedAddressWithWrongToken(t *testing.T) {
	shortenLaunchWaits(t)
	occupied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte("ok\n"))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer occupied.Close()
	h := newLaunchTestHarness(t, "server-badtoken")
	h.install("clickvibe-server")
	h.port = strings.TrimPrefix(occupied.URL, "http://127.0.0.1:")
	h.writeServerConfig()
	h.helperEnv(t, nil)

	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res.Status != StatusFailed {
		t.Fatalf("status = %s (%s)", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "rejects this installation") {
		t.Fatalf("detail = %q", res.Detail)
	}
	// No second writer was started: the fake program never ran.
	if entries, _ := os.ReadDir(filepath.Join(h.root, "logs")); len(entries) != 0 {
		t.Fatalf("a service was started anyway: %v", entries)
	}
}

func TestLaunchEntryRefusesUnverifiableRunningInstance(t *testing.T) {
	shortenLaunchWaits(t)
	occupied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte("ok\n"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer occupied.Close()
	h := newLaunchTestHarness(t, "server-oldbuild")
	h.install("clickvibe-server")
	h.port = strings.TrimPrefix(occupied.URL, "http://127.0.0.1:")
	h.writeServerConfig()
	h.helperEnv(t, nil)

	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res.Status != StatusFailed {
		t.Fatalf("status = %s (%s)", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "identity is unverified") {
		t.Fatalf("detail = %q", res.Detail)
	}
}

func TestLaunchEntryReportsFastExit(t *testing.T) {
	shortenLaunchWaits(t)
	h := newLaunchTestHarness(t, "exit-fast")
	h.install("clickvibe-server")
	h.writeServerConfig()
	h.helperEnv(t, nil)

	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res.Status != StatusFailed {
		t.Fatalf("status = %s (%s)", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "exited during startup") || !strings.Contains(res.Detail, "refusing to serve") {
		t.Fatalf("detail = %q", res.Detail)
	}
}

func TestLaunchEntryMissingProgram(t *testing.T) {
	h := newLaunchTestHarness(t, "server-ok")
	h.writeServerConfig()
	h.helperEnv(t, nil)
	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res.Status != StatusMissing {
		t.Fatalf("status = %s (%s)", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "clickvibe-server") {
		t.Fatalf("detail = %q", res.Detail)
	}
}

func TestLaunchEntryRunnerOnlineAssociationAndUnavailableNote(t *testing.T) {
	shortenLaunchWaits(t)
	h := newLaunchTestHarness(t, "server-ok")
	h.install("clickvibe-server")
	h.install("clickvibe-runner")
	stopHelpers(t, h)
	runnerID := node.RunnerID(filepath.Join(h.root, "runtime"))
	h.helperEnv(t, map[string]string{
		"CV_HELPER_RUNNER_ID":   runnerID,
		"CV_HELPER_RUNNER_CAPS": `{"model_logins":[{"id":"pi","state":"unavailable"}]}`,
	})

	h.serveRunningServer()
	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true, Runner: true}), h.entry(), "demo")
	if res.Status != StatusReady {
		t.Fatalf("status = %s (%s / %s)", res.Status, res.Detail, res.RecoveryHint)
	}
	// The Runner is recognized online through the Server's status view, so
	// no runner process was started; the explicitly observed unavailable
	// capability is stated, never absorbed into ready.
	if !strings.Contains(h.out.String(), "Runner already running and online") {
		t.Fatalf("runner line missing:\n%s", h.out.String())
	}
	if !strings.Contains(h.out.String(), "model login pi observed unavailable") {
		t.Fatalf("explicit unavailable note missing:\n%s", h.out.String())
	}
	if _, err := os.Stat(filepath.Join(h.root, "logs", "clickvibe-runner.log")); err == nil {
		t.Fatal("a runner process was started although the status view showed it online")
	}
}

func TestLaunchEntryStartsRunnerUntilOnline(t *testing.T) {
	shortenLaunchWaits(t)
	h := newLaunchTestHarness(t, "server-ok")
	h.install("clickvibe-server")
	h.install("clickvibe-runner")
	stopHelpers(t, h)
	startedFile := filepath.Join(h.root, "runner.started")
	runnerID := node.RunnerID(filepath.Join(h.root, "runtime"))
	h.helperEnv(t, map[string]string{
		"CV_HELPER_RUNNER_ID":            runnerID,
		"CV_HELPER_RUNNER_ONLINE_MARKER": startedFile,
		"CV_HELPER_STARTED":              startedFile,
	})

	h.serveRunningServer()
	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true, Runner: true}), h.entry(), "demo")
	if res.Status != StatusReady {
		t.Fatalf("status = %s (%s / %s)", res.Status, res.Detail, res.RecoveryHint)
	}
	if data, err := os.ReadFile(startedFile); err != nil {
		t.Fatalf("runner subprocess never started: %v", err)
	} else if !strings.Contains(string(data), "started") {
		t.Fatalf("runner start marker unreadable: %q", string(data))
	}
	if !strings.Contains(h.out.String(), "Runner started and online") {
		t.Fatalf("runner line missing:\n%s", h.out.String())
	}
}

func TestLaunchEntryRunnerNeverComesOnline(t *testing.T) {
	shortenLaunchWaits(t)
	h := newLaunchTestHarness(t, "server-ok")
	h.install("clickvibe-server")
	h.install("clickvibe-runner")
	stopHelpers(t, h)
	startedFile := filepath.Join(h.root, "runner.started")
	h.helperEnv(t, map[string]string{
		"CV_HELPER_RUNNER_ID": "someone-else",
		"CV_HELPER_STARTED":   startedFile,
	})

	h.serveRunningServer()
	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true, Runner: true}), h.entry(), "demo")
	if res.Status != StatusFailed {
		t.Fatalf("status = %s (%s)", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "has not appeared online") {
		t.Fatalf("detail = %q", res.Detail)
	}
	// The real subprocess lifecycle was observed: the Runner stand-in did
	// start and stayed alive past the bounded wait.
	if _, err := os.Stat(startedFile); err != nil {
		t.Fatalf("runner subprocess never started: %v", err)
	}
}

func TestLaunchEntryRunningServerPredatesProject(t *testing.T) {
	shortenLaunchWaits(t)
	h := newLaunchTestHarness(t, "server-ok")
	h.install("clickvibe-server")
	h.writeServerConfig()
	stopHelpers(t, h)
	h.helperEnv(t, map[string]string{"CV_HELPER_PROJECT": "other"})

	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res.Status != StatusFailed {
		t.Fatalf("status = %s (%s)", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "predates the imported project") {
		t.Fatalf("detail = %q", res.Detail)
	}
}

func TestServiceEnvCredentialSeparation(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "st")
	t.Setenv("CV_ADMIN_PASSWORD", "ap")
	t.Setenv("CV_INTAKE_TOKEN", "it")
	t.Setenv("CV_FEISHU_SECRET", "fs")
	t.Setenv("CV_FEISHU_VERIFICATION_TOKEN", "fv")
	t.Setenv("PATH", "/bin")
	get := func(env []string, name string) string {
		for _, kv := range env {
			if n, v, ok := strings.Cut(kv, "="); ok && n == name {
				return v
			}
		}
		return ""
	}
	server := serviceEnv(credentialGrants{serverToken: "st", adminPW: "ap", intakeToken: "it", feishuSecret: true})
	for name, want := range map[string]string{
		"CV_SERVER_TOKEN": "st", "CV_ADMIN_PASSWORD": "ap", "CV_INTAKE_TOKEN": "it",
		"CV_FEISHU_SECRET": "fs", "CV_FEISHU_VERIFICATION_TOKEN": "fv", "PATH": "/bin",
	} {
		if got := get(server, name); got != want {
			t.Fatalf("server env %s = %q", name, got)
		}
	}
	runner := serviceEnv(credentialGrants{serverToken: "st"})
	if get(runner, "CV_SERVER_TOKEN") != "st" {
		t.Fatal("runner env misses CV_SERVER_TOKEN")
	}
	for _, name := range []string{"CV_ADMIN_PASSWORD", "CV_INTAKE_TOKEN", "CV_FEISHU_SECRET"} {
		if get(runner, name) != "" {
			t.Fatalf("runner env carries %s", name)
		}
	}
	intakeEnv := serviceEnv(credentialGrants{intakeToken: "it"})
	if get(intakeEnv, "CV_INTAKE_TOKEN") != "it" {
		t.Fatal("intake env misses CV_INTAKE_TOKEN")
	}
	for _, name := range []string{"CV_SERVER_TOKEN", "CV_ADMIN_PASSWORD", "CV_FEISHU_SECRET"} {
		if get(intakeEnv, name) != "" {
			t.Fatalf("intake env carries %s", name)
		}
	}
}

func TestSafeBrowserURL(t *testing.T) {
	cases := map[string]bool{
		"http://127.0.0.1:8787/?project=demo": true,
		"https://example.invalid/":            true,
		"file:///etc/passwd":                  false,
		"http://user:pw@host/":                false,
		"http://host/ x":                      false,
		"javascript:alert(1)":                 false,
	}
	for raw, want := range cases {
		if got := safeBrowserURL(raw); got != want {
			t.Fatalf("safeBrowserURL(%q) = %v", raw, got)
		}
	}
}

func TestLaunchEntryGuards(t *testing.T) {
	res := launchEntry(context.Background(), nil, &Terminal{Out: &bytes.Buffer{}}, "demo")
	if res.Status != StatusFailed {
		t.Fatalf("nil pctx status = %s", res.Status)
	}
	h := newLaunchTestHarness(t, "server-ok")
	h.helperEnv(t, nil)
	res = launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "")
	if res.Status != StatusFailed || !strings.Contains(res.Detail, "no usable project") {
		t.Fatalf("blank project: status = %s detail = %q", res.Status, res.Detail)
	}
	res = launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res.Status != StatusMissing || !strings.Contains(res.Detail, "clickvibe-server") {
		t.Fatalf("missing program: status = %s detail = %q", res.Status, res.Detail)
	}
}

// stallListener accepts TCP connections and never answers HTTP, so the
// Server liveness probe neither proves a listener (it times out) nor a
// free address.
func stallListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				close(done)
				return
			}
			_ = c
		}
	}()
	t.Cleanup(func() { ln.Close(); <-done })
	return ln.Addr().String()
}

func TestLaunchEntryUnknownAddressStateStartsNothing(t *testing.T) {
	shortenLaunchWaits(t)
	h := newLaunchTestHarness(t, "exit-fast")
	h.install("clickvibe-server")
	port := stallListener(t)
	h.port = strings.TrimPrefix(port, "127.0.0.1:")
	h.writeServerConfig()
	h.helperEnv(t, nil)

	res := launchEntry(context.Background(), h.postReady(ServiceSet{Server: true}), h.entry(), "demo")
	if res.Status != StatusFailed {
		t.Fatalf("status = %s (%s / %s)", res.Status, res.Detail, res.RecoveryHint)
	}
	if !strings.Contains(res.Detail, "unknown before any start") {
		t.Fatalf("detail = %q", res.Detail)
	}
	// No second writer on an unknown answer: nothing was started at all.
	if entries, _ := os.ReadDir(filepath.Join(h.root, "logs")); len(entries) != 0 {
		t.Fatalf("a service was started on an unknown address state: %v", entries)
	}
}

func TestLaunchEntryIntakeOccupiedByNonIntakeIsActionableUnknown(t *testing.T) {
	shortenLaunchWaits(t)
	occupied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer occupied.Close()
	h := newLaunchTestHarness(t, "exit-fast")
	h.install("clickvibe-intake")
	h.writeIntakeConfig(strings.TrimPrefix(occupied.URL, "http://"))
	h.helperEnv(t, map[string]string{"CV_INTAKE_TOKEN": "tok-intake"})

	res := launchEntry(context.Background(), h.postReady(ServiceSet{Intake: true}), h.entry(), "demo")
	if res.Status != StatusFailed {
		t.Fatalf("status = %s (%s / %s)", res.Status, res.Detail, res.RecoveryHint)
	}
	if !strings.Contains(res.Detail, "does not answer the Intake health endpoint") {
		t.Fatalf("detail = %q", res.Detail)
	}
	if entries, _ := os.ReadDir(filepath.Join(h.root, "logs")); len(entries) != 0 {
		t.Fatalf("a second intake was started on an occupied address: %v", entries)
	}
}

func TestLaunchEntryIntakeRecognizedThroughHealthShapeWithLimit(t *testing.T) {
	shortenLaunchWaits(t)
	occupied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer occupied.Close()
	h := newLaunchTestHarness(t, "exit-fast")
	h.install("clickvibe-intake")
	h.writeIntakeConfig(strings.TrimPrefix(occupied.URL, "http://"))
	h.helperEnv(t, map[string]string{"CV_INTAKE_TOKEN": "tok-intake"})

	res := launchEntry(context.Background(), h.postReady(ServiceSet{Intake: true}), h.entry(), "demo")
	if res.Status != StatusReady {
		t.Fatalf("status = %s (%s / %s)", res.Status, res.Detail, res.RecoveryHint)
	}
	// Occupancy is recognized through the health shape, and its limit —
	// no authenticated identity probe — is stated, never absorbed.
	for _, want := range []string{"Intake already listening", "answers the Intake health endpoint", "identity is unverified"} {
		if !strings.Contains(h.out.String(), want) {
			t.Fatalf("handoff output missing %q:\n%s", want, h.out.String())
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(h.root, "logs")); len(entries) != 0 {
		t.Fatalf("a second intake was started on an occupied address: %v", entries)
	}
}

// TestCreationHandoffPerHost verifies the no-eligible-work creation handoff
// names only supported entries: the console requirements discussion with a
// ready Intake, otherwise the project host's native creation entry with the
// project's required label, and never the retired direct Web creation
// entrance.
func TestCreationHandoffPerHost(t *testing.T) {
	cfg := &servercfg.Config{Projects: []protocol.Project{
		{Name: "gh", Kind: "github", Repo: "acme/widgets", RequiredLabel: "clickvibe"},
		{Name: "gh-nolabel", Kind: "github", Repo: "acme/plain"},
		{Name: "loc", Kind: "local", Path: "/repo", RequiredLabel: "clickvibe"},
	}}
	cases := []struct {
		name       string
		cfg        *servercfg.Config
		project    string
		withIntake bool
		want       []string
		not        []string
	}{
		{"intake precedes the host", cfg, "gh", true,
			[]string{"需求会话", "project gh"}, []string{"issues/new"}},
		{"github link and label", cfg, "gh", false,
			[]string{"https://github.com/acme/widgets/issues/new", "required label clickvibe"}, nil},
		{"github link without label", cfg, "gh-nolabel", false,
			[]string{"https://github.com/acme/plain/issues/new"}, []string{"required label"}},
		{"local gitsocial command and label", cfg, "loc", false,
			[]string{"gitsocial pm issue create", "-l clickvibe"}, nil},
		{"unknown host states the gap", cfg, "ghost", false,
			[]string{"no supported creation entry"}, nil},
	}
	for _, tc := range cases {
		got := creationHandoff(tc.cfg, tc.project, tc.withIntake)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q missing %q", tc.name, got, w)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: %q must not contain %q", tc.name, got, n)
			}
		}
	}
	if strings.Contains(creationHandoff(nil, "demo", false), "issues/new") {
		t.Errorf("nil config must not name a host entry")
	}
	// The retired entrance is never reported as usable.
	for _, pr := range cfg.Projects {
		got := creationHandoff(cfg, pr.Name, false)
		if strings.Contains(got, "issue-creation entrance") {
			t.Errorf("project %s: retired console creation entrance reported: %q", pr.Name, got)
		}
	}
}

// TestProjectAvailableCountAuthenticates proves the count probe presents the
// verified console-login Basic pair when the console login gate answers 401:
// the handoff must not downgrade the eligible count to "unknown" solely
// because console login is enabled.
func TestProjectAvailableCountAuthenticates(t *testing.T) {
	var sawAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/status" {
			http.NotFound(w, r)
			return
		}
		sawAuth = append(sawAuth, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		avail := 3
		_ = json.NewEncoder(w).Encode(launchStatusView{ProjectTasks: &[]struct {
			Project        string  `json:"project"`
			Running        int     `json:"running"`
			Available      *int    `json:"available,omitempty"`
			AvailableError *string `json:"available_error,omitempty"`
		}{{Project: "demo", Available: &avail}}})
	}))
	defer srv.Close()

	cred := makeLaunchStatusCredential(&servercfg.Config{ConsoleLogin: true, Admin: "ops"}, "pw")
	n, err := projectAvailableCount(context.Background(), srv.URL, "demo", cred)
	if err != nil {
		t.Fatalf("projectAvailableCount: %v", err)
	}
	if n != 3 {
		t.Fatalf("available = %d, want 3", n)
	}
	if len(sawAuth) != 2 || sawAuth[0] != "" || sawAuth[1] == "" {
		t.Fatalf("auth sequence = %v, want one unauthenticated 401 then one Basic retry", sawAuth)
	}
}
