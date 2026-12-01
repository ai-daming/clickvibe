package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	smokeProcessEnv = "CLICKVIBE_TEST_DAEMON_PROCESS"
	smokeTokenEnv   = "CLICKVIBE_TEST_DAEMON_TOKEN"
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
	task, ok, err := db.Claim(ctx, 1, []store.RepoLimit{{Repo: smokeRepo, Limit: 1}})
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
	path, database, baseURL string
}

func newSmokeConfig(t *testing.T) smokeConfig {
	t.Helper()
	dir := t.TempDir()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(dir, "skills")
	reviewer := filepath.Join(skills, "clickvibe-pr-analyze")
	if err := os.MkdirAll(reviewer, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reviewer, "SKILL.md"), []byte("# Test reviewer\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture := smokeConfig{
		path: filepath.Join(dir, "config.json"), database: filepath.Join(dir, "daemon.sqlite"),
		baseURL: fmt.Sprintf("http://127.0.0.1:%d", port),
	}
	data, err := json.Marshal(map[string]any{
		"node_id": smokeNode, "database": fixture.database, "work_root": filepath.Join(dir, "work"),
		"skills_dir": skills, "workers": 1, "poll_interval_seconds": 1,
		"control_api": map[string]any{
			"enabled": true, "host": "127.0.0.1", "port": port, "token_env": smokeTokenEnv, "event_retention": 100,
		},
		"repos": []map[string]any{{"repo": smokeRepo, "enabled": false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return fixture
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
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ready(ctx) {
			return
		}
		select {
		case <-child.done:
			log, _ := os.ReadFile(child.log)
			t.Fatalf("child exited during startup: %v\n%s", child.err, log)
		case <-ctx.Done():
			log, _ := os.ReadFile(child.log)
			t.Fatalf("child did not become ready: %v\n%s", ctx.Err(), log)
		case <-ticker.C:
		}
	}
}

func startSmokeDaemon(t *testing.T, fixture smokeConfig) *smokeChild {
	t.Helper()
	child := startSmokeChild(t, "daemon", "--config", fixture.path)
	child.await(t, func(ctx context.Context) bool {
		response, err := smokeGET(ctx, fixture.baseURL+"/api/v1/node/info", smokeToken)
		if err != nil {
			return false
		}
		defer response.Body.Close()
		var node struct {
			ID string `json:"node_id"`
		}
		return response.StatusCode == http.StatusOK && json.NewDecoder(response.Body).Decode(&node) == nil && node.ID == smokeNode
	})
	return child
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
	if status := readSmokeStatus(t, fixture); status.NodeID != smokeNode {
		t.Fatalf("--status node identity = %q", status.NodeID)
	}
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
		t.Fatalf("daemon did not exit gracefully: %v", daemon.err)
	}
}

func TestDaemonRestartReconcilesPendingEffectAfterSIGKILL(t *testing.T) {
	fixture := newSmokeConfig(t)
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
	daemon := startSmokeDaemon(t, fixture)
	status := readSmokeStatus(t, fixture)
	if len(status.Tasks) != 1 || len(status.Reconcile) != 1 {
		t.Fatalf("restart changed the number of tasks or reconciliation entries: %+v", status)
	}
	task := status.Tasks[0]
	if task.ID != string(taskID) || task.State != store.Reconcile || task.PendingEffect != smokeEffect ||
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
	task, found, err := db.Claim(ctx, 1, []store.RepoLimit{{Repo: smokeRepo, Limit: 1}})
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
