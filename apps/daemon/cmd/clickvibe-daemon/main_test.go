package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	smokeProcessEnv = "CLICKVIBE_TEST_DAEMON_PROCESS"
	smokeTokenEnv   = "CLICKVIBE_DAEMON_TOKEN"
	smokeToken      = "clickvibe-fixture-token"
	smokeRepo       = "fixture/daemon"
	smokeEffect     = "push:0123456789012345678901234567890123456789"
	smokeNode       = "smoke-test"
	smokeTimeout    = 10 * time.Second
)

// TestDaemonProcess runs the real CLI entrypoint in a child of the test binary.
func TestDaemonProcess(t *testing.T) {
	mode := os.Getenv(smokeProcessEnv)
	if mode == "" {
		return
	}
	start := slices.Index(os.Args, "--")
	if start < 0 {
		t.Fatal("daemon process arguments missing")
	}
	args := os.Args[start+1:]
	switch mode {
	case "daemon":
		if err := run(args); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	case "seed":
		if len(args) != 2 {
			t.Fatal("seeder requires database and readiness marker paths")
		}
		seedAndHold(t, args[0], args[1])
	default:
		t.Fatalf("unknown daemon test process mode %q", mode)
	}
}

func seedAndHold(t *testing.T, database, marker string) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(database, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, smokeRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, smokeRepo, now, []store.Task{{
		IssueKey: smokeRepo + "#1", Repo: smokeRepo, Title: "Interrupted issue",
		IssueNumber: 1, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{smokeRepo})
	if err != nil || !ok {
		t.Fatalf("seed claim: claimed=%t, err=%v", ok, err)
	}
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.State = store.Running
		task.PendingEffect = smokeEffect
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte(task.ID), 0600); err != nil {
		t.Fatal(err)
	}
	// Keep the write lock and WAL open so the parent can simulate a hard crash.
	time.Sleep(2 * smokeTimeout)
	t.Fatal("seeder waited too long for SIGKILL")
}

type smokeConfig struct {
	path, database, baseURL, nodeID string
}

func newSmokeConfig(t *testing.T) smokeConfig {
	t.Helper()
	dir := t.TempDir()
	fixture := smokeConfig{
		path: filepath.Join(dir, "config.json"), database: filepath.Join(dir, "daemon.sqlite"),
		nodeID: newSmokeNodeID(t),
	}
	writeSmokeConfig(t, &fixture)
	return fixture
}

// newSmokeNodeID returns an identity shared by no other fixture. Every
// fixture once announced the same node ID, so the startup readiness
// observation could accept a foreign fixture daemon that won the race to
// bind the probe port while the daemon under test exited with a listener
// conflict (CI run 48349202823): the probe then reported ready before the
// daemon under test ever settled the store.
func newSmokeNodeID(t *testing.T) string {
	t.Helper()
	var random [4]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s-%x", smokeNode, random)
}

// writeSmokeConfig allocates a fresh probe port, records its URL, and
// persists the fixture config. Spawning a daemon right after the allocation
// keeps the port free for the shortest possible window; a lost bind race
// surfaces as the daemon's bounded listener-conflict startup exit.
func writeSmokeConfig(t *testing.T, fixture *smokeConfig) {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	fixture.baseURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	data, err := json.Marshal(map[string]any{
		"node_id": fixture.nodeID, "state_dir": filepath.Dir(fixture.path),
		"max_concurrent_tasks": 1, "listen": net.JoinHostPort("127.0.0.1", fmt.Sprint(port)),
		"repos": []map[string]any{{"repo": smokeRepo, "enabled": false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func smokeCommand(t *testing.T, ctx context.Context, mode, token string, args ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	arguments := append([]string{"-test.run=^TestDaemonProcess$", "--"}, args...)
	cmd := exec.CommandContext(ctx, executable, arguments...)
	cmd.Env = append(os.Environ(), smokeProcessEnv+"="+mode, smokeTokenEnv+"="+token)
	return cmd
}

type smokeChild struct {
	cmd  *exec.Cmd
	done chan struct{}
	log  string
	err  error
}

func startSmokeChild(t *testing.T, mode string, args ...string) *smokeChild {
	t.Helper()
	output, err := os.Create(filepath.Join(t.TempDir(), mode+".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	cmd := smokeCommand(t, context.Background(), mode, smokeToken, args...)
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child := &smokeChild{cmd: cmd, done: make(chan struct{}), log: output.Name()}
	go func() {
		child.err = cmd.Wait()
		close(child.done)
	}()
	t.Cleanup(func() {
		select {
		case <-child.done:
			return
		default:
			_ = cmd.Process.Kill()
		}
		child.wait(t)
	})
	return child
}

func (child *smokeChild) wait(t *testing.T) {
	t.Helper()
	select {
	case <-child.done:
	case <-time.After(smokeTimeout):
		log, _ := os.ReadFile(child.log)
		t.Fatalf("child process failed to exit within %s\n%s", smokeTimeout, log)
	}
}

func (child *smokeChild) await(t *testing.T, ready func(context.Context) bool) {
	t.Helper()
	if ready, cause := child.awaitCause(t, ready); !ready {
		t.Fatal(cause)
	}
}

// awaitCause polls until ready reports true and reports a bounded cause
// covering the child log when startup fails: an early exit or the deadline.
func (child *smokeChild) awaitCause(t *testing.T, ready func(context.Context) bool) (bool, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ready(ctx) {
			return true, ""
		}
		select {
		case <-child.done:
			log, _ := os.ReadFile(child.log)
			return false, fmt.Sprintf("child exited during startup: %v\n%s", child.err, log)
		case <-ctx.Done():
			log, _ := os.ReadFile(child.log)
			return false, fmt.Sprintf("child did not become ready: %v\n%s", ctx.Err(), log)
		case <-ticker.C:
		}
	}
}

func startSmokeDaemon(t *testing.T, fixture smokeConfig) *smokeChild {
	t.Helper()
	child := startSmokeChild(t, "daemon", "--config", fixture.path)
	child.await(t, func(ctx context.Context) bool {
		return smokeNodeReady(ctx, fixture.baseURL, fixture.nodeID)
	})
	return child
}

// smokeNodeReady reports whether the daemon serving the fixture config
// answers the readiness endpoint with the fixture's own node identity.
func smokeNodeReady(ctx context.Context, baseURL, nodeID string) bool {
	response, err := smokeGET(ctx, baseURL+"/api/v1/node/info", smokeToken)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	var node struct {
		ID string `json:"node_id"`
	}
	return response.StatusCode == http.StatusOK && json.NewDecoder(response.Body).Decode(&node) == nil && node.ID == nodeID
}

// smokeStartupAttempts bounds the recovery from a lost probe-port bind race.
const smokeStartupAttempts = 3

// startRecoveringSmokeDaemon starts the daemon and returns it once its own
// listener serves the fixture identity. Only a bounded listener-conflict
// startup exit is recoverable — another fixture won the race to bind the
// probe port — and each retry re-allocates a fresh port; every other
// startup failure stays fatal with its bounded cause and the child log.
func startRecoveringSmokeDaemon(t *testing.T, fixture *smokeConfig) *smokeChild {
	t.Helper()
	var cause string
	for attempt := 1; ; attempt++ {
		if attempt > 1 {
			t.Logf("daemon startup attempt %d lost the probe port to a foreign listener; retrying on a fresh port", attempt-1)
			writeSmokeConfig(t, fixture)
		}
		child := startSmokeChild(t, "daemon", "--config", fixture.path)
		var ready bool
		ready, cause = child.awaitCause(t, func(ctx context.Context) bool {
			return smokeNodeReady(ctx, fixture.baseURL, fixture.nodeID)
		})
		if ready {
			return child
		}
		if attempt == smokeStartupAttempts || !smokeListenerConflict(cause) {
			t.Fatalf("daemon startup failed on attempt %d of %d: %s", attempt, smokeStartupAttempts, cause)
		}
	}
}

// smokeListenerConflict recognizes the daemon's bounded single-line cause
// for a lost bind race; no other startup failure is recoverable.
func smokeListenerConflict(cause string) bool {
	return strings.Contains(cause, "control API TCP listener") && strings.Contains(cause, "address already in use")
}

func smokeGET(ctx context.Context, path, token string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return http.DefaultClient.Do(request)
}

type smokeStatus struct {
	NodeID    string       `json:"node_id"`
	Tasks     []store.Task `json:"tasks"`
	Reconcile []store.Task `json:"reconcile"`
}

func readSmokeStatus(t *testing.T, fixture smokeConfig) smokeStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	cmd := smokeCommand(t, ctx, "daemon", "", "--config", fixture.path, "--status")
	data, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("--status failed: %v\n%s\n%s", err, data, exit.Stderr)
		}
		t.Fatal(err)
	}
	var status smokeStatus
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatalf("decode --status: %v\n%s", err, data)
	}
	return status
}

func TestDaemonBearerStatusAndSIGTERM(t *testing.T) {
	fixture := newSmokeConfig(t)
	daemon := startSmokeDaemon(t, fixture)
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	for _, token := range []string{"", "incorrect-token"} {
		response, err := smokeGET(ctx, fixture.baseURL+"/api/v1/node/info", token)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("invalid credentials: status = %d", response.StatusCode)
		}
	}
	if status := readSmokeStatus(t, fixture); status.NodeID != fixture.nodeID {
		t.Fatalf("--status node identity = %q", status.NodeID)
	}
	idle, err := (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(fixture.baseURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	stream, err := smokeGET(ctx, fixture.baseURL+"/api/v1/events/stream", smokeToken)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusOK || stream.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("SSE response: status %d, content type %q", stream.StatusCode, stream.Header.Get("Content-Type"))
	}
	lines := bufio.NewScanner(stream.Body)
	for lines.Scan() && lines.Text() != "event: node.heartbeat" {
	}
	if lines.Text() != "event: node.heartbeat" {
		t.Fatalf("SSE heartbeat missing: %v", lines.Err())
	}
	if err := daemon.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for lines.Scan() {
	}
	if err := lines.Err(); err != nil {
		t.Fatalf("SSE did not end with EOF after SIGTERM: %v", err)
	}
	daemon.wait(t)
	if daemon.err != nil {
		log, _ := os.ReadFile(daemon.log)
		t.Fatalf("daemon did not exit gracefully: %v\n%s", daemon.err, log)
	}
}

// seedInterruptedTask leaves a claimed Running task with a pending push
// effect in the fixture store by killing the seeder mid-flight, simulating
// a daemon SIGKILL between the durable write and the remote push.
func seedInterruptedTask(t *testing.T, fixture smokeConfig) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "task-id")
	seeder := startSmokeChild(t, "seed", fixture.database, marker)
	var taskID []byte
	seeder.await(t, func(_ context.Context) bool {
		taskID, _ = os.ReadFile(marker)
		return len(taskID) > 0
	})
	if err := seeder.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	seeder.wait(t)
	var exit *exec.ExitError
	if !errors.As(seeder.err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("seeder did not exit from SIGKILL: %v", seeder.err)
	}
	return string(taskID)
}

// assertReconciledInterruptedTask keeps the strong restart observations: the
// exact interrupted task and its pending effect survive the SIGKILL, the
// restarted daemon preserves both for reconciliation, and the daemon still
// exits gracefully on SIGTERM.
func assertReconciledInterruptedTask(t *testing.T, fixture smokeConfig, daemon *smokeChild, taskID string) {
	t.Helper()
	status := readSmokeStatus(t, fixture)
	if len(status.Tasks) != 1 || len(status.Reconcile) != 1 {
		t.Fatalf("restart changed the number of tasks or reconciliation entries: %+v", status)
	}
	task := status.Tasks[0]
	if task.ID != taskID || task.State != store.Reconcile || task.PendingEffect != smokeEffect ||
		status.Reconcile[0].ID != task.ID {
		t.Fatalf("the interrupted task was not preserved for reconciliation: %+v", task)
	}
	if err := daemon.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	daemon.wait(t)
	if daemon.err != nil {
		t.Fatalf("restarted daemon did not exit gracefully: %v", daemon.err)
	}
}

func TestDaemonRestartReconcilesPendingEffectAfterSIGKILL(t *testing.T) {
	fixture := newSmokeConfig(t)
	taskID := seedInterruptedTask(t, fixture)
	daemon := startRecoveringSmokeDaemon(t, &fixture)
	assertReconciledInterruptedTask(t, fixture, daemon, taskID)
}

// blockFixturePortWithForeignListener reproduces the CI bind race behind
// run 48349202823: another fixture's daemon wins the race to bind the probe
// port and serves the readiness endpoint with the shared legacy node
// identity. Readiness must stay bound to the daemon under test, which
// recovers by binding a fresh port, and the restart scenario must still
// observe the settled state afterwards.
func blockFixturePortWithForeignListener(t *testing.T, fixture smokeConfig) {
	t.Helper()
	listener, err := net.Listen("tcp", strings.TrimPrefix(fixture.baseURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+smokeToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "{\"node_id\":%q}\n", smokeNode)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

// TestSmokeListenerConflictClassification pins the retry boundary: the
// daemon's bounded listener-conflict cause is the only recoverable startup
// failure, so every unrelated startup exit (config, store, deadline) is
// surfaced immediately with its own bounded cause instead of being retried.
func TestSmokeListenerConflictClassification(t *testing.T) {
	bind := "clickvibe-daemon: control API TCP listener: listen tcp 127.0.0.1:41000: bind: address already in use"
	if !smokeListenerConflict(bind) {
		t.Fatalf("lost probe-port bind race must stay recoverable: %q", bind)
	}
	for _, cause := range []string{
		"config: node_id is required",
		"sqlite did not enter WAL mode: delete",
		"child did not become ready: context deadline exceeded",
		"clickvibe-daemon: control API TCP listener: listen tcp 127.0.0.1:1: permission denied",
	} {
		if smokeListenerConflict(cause) {
			t.Fatalf("unrelated startup failure must not be retried: %q", cause)
		}
	}
}

func TestDaemonRestartIgnoresForeignListenerOnProbePort(t *testing.T) {
	fixture := newSmokeConfig(t)
	blockFixturePortWithForeignListener(t, fixture)
	taskID := seedInterruptedTask(t, fixture)
	daemon := startRecoveringSmokeDaemon(t, &fixture)
	assertReconciledInterruptedTask(t, fixture, daemon, taskID)
}

func TestDaemonCancelReconcileWaitsForPreviousProcess(t *testing.T) {
	fixture := newSmokeConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	old := exec.CommandContext(ctx, "sleep", "30")
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Process.Kill(); _ = old.Wait() })
	marker, err := runner.ProcessMarker(ctx, old.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(fixture.database, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, smokeRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, smokeRepo, now, []store.Task{{
		IssueKey: smokeRepo + "#2", Repo: smokeRepo, IssueNumber: 2, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, found, err := db.Claim(ctx, 1, []string{smokeRepo})
	if err != nil || !found {
		t.Fatalf("claim fixture task: found=%t, err=%v", found, err)
	}
	prior, err := db.StartRun(ctx, store.Run{TaskID: task.ID, Role: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProcess(ctx, prior.ID, old.Process.Pid, marker); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Re-allocate the probe port after the store seeding so the daemon
	// binds right after the allocation and the port stays free for the
	// shortest possible window.
	writeSmokeConfig(t, &fixture)
	_ = startSmokeDaemon(t, fixture)
	path := fixture.baseURL + "/api/v1/tasks/" + task.ID
	requestCancel := func(want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, path+"/actions/cancel", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+smokeToken)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("cancel status = %d, want %d", response.StatusCode, want)
		}
	}
	requestCancel(http.StatusConflict)
	if err := old.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = old.Wait()
	requestCancel(http.StatusOK)
	response, err := smokeGET(ctx, path, smokeToken)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var detail struct {
		store.Task
		Runs      []store.Run      `json:"runs"`
		Attention *store.Attention `json:"attention"`
	}
	if err := json.NewDecoder(response.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	if detail.State != store.Cancelled || detail.Attention != nil || len(detail.Runs) != 1 ||
		detail.Runs[0].ID != prior.ID || detail.Runs[0].Status != "interrupted" {
		t.Fatalf("cancel did not close the attention and finish the old run: %+v", detail)
	}
}
