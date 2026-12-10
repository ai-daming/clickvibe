package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

const (
	actorHotRepo    = "fixture/hot"
	actorHotGap     = 30 * time.Second
	actorHotRootEnv = "CV_ACTOR_HOT_ROOT"
)

// TestActorHotPiChild is the fake duplex `pi` backend, launched through a sh
// wrapper so CV_ACTOR_HOT_ROOT survives the agent environment sanitizer.
// Every prompt reply carries disposition "queued" and the turn stays open;
// only an abort emits agent_settled, and the process keeps serving frames
// afterwards. It journals each inbound frame to <root>/pi-<pid>.log, and on
// its first prompt as Lead (detected by the worker context env, which only
// the Lead receives) it atomically captures the task's worker IPC variables.
func TestActorHotPiChild(t *testing.T) {
	root := os.Getenv(actorHotRootEnv)
	if root == "" {
		fmt.Fprintln(os.Stderr, "fake pi: missing "+actorHotRootEnv)
		return
	}
	log, err := os.OpenFile(filepath.Join(root, "pi-"+strconv.Itoa(os.Getpid())+".log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake pi: open log: %v\n", err)
		return
	}
	defer log.Close()
	entry := func(format string, args ...any) { fmt.Fprintf(log, format+"\n", args...) }
	role := "worker"
	if os.Getenv("CLICKVIBE_WORKER_CONTEXT") != "" {
		role = "lead"
	}
	entry("start role=%s", role)
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	reply := func(id, kind, extra string) {
		fmt.Fprintf(out, `{"id":%q,"type":%q,"success":true%s}`+"\n", id, kind, extra)
		out.Flush()
	}
	leadEnv := filepath.Join(root, "lead.env")
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		var frame struct{ ID, Type, Message string }
		if json.Unmarshal(scanner.Bytes(), &frame) != nil || frame.ID == "" {
			continue
		}
		msg := frame.Message
		if len(msg) > 160 {
			msg = msg[:160]
		}
		entry("%s id=%s msg=%s", frame.Type, frame.ID, msg)
		switch frame.Type {
		case "prompt":
			if role == "lead" {
				if _, err := os.Lstat(leadEnv); err != nil {
					var lines []string
					for _, kv := range os.Environ() {
						if strings.HasPrefix(kv, "CLICKVIBE_WORKER_") {
							lines = append(lines, kv)
						}
					}
					tmp := leadEnv + ".tmp"
					if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err == nil {
						_ = os.Rename(tmp, leadEnv)
					}
				}
			}
			reply(frame.ID, "prompt_result", `,"data":{"disposition":"queued"}`)
		case "get_state":
			reply(frame.ID, "get_state", fmt.Sprintf(`,"data":{"sessionId":"fixture-%d"}`, os.Getpid()))
		case "steer", "follow_up", "clear_queue":
			reply(frame.ID, frame.Type, "")
		case "abort":
			reply(frame.ID, "abort", "")
			entry("settled")
			fmt.Fprint(out, `{"type":"agent_settled"}`+"\n")
			out.Flush()
		}
	}
}

// fakeGHScript: discovery list stays empty (tasks come from the seeded
// store), single issue reads return canned open issues, dependencies empty.
const fakeGHScript = `#!/bin/sh
set -u
path=""
for a in "$@"; do
  case "$a" in repos/*) path="$a" ;; esac
done
base='"labels":[],"state":"open","created_at":"2024-01-01T00:00:00Z"'
case "$path" in
repos/fixture/hot/issues) echo "[]" ;;
*dependencies/blocked_by) echo "[]" ;;
repos/fixture/hot/issues/1) printf '{"number":1,"title":"First change","body":"change a.txt",%s}\n' "$base" ;;
repos/fixture/hot/issues/2) printf '{"number":2,"title":"Second change","body":"change b.txt",%s}\n' "$base" ;;
*) echo "fake gh: unsupported path $path" >&2; exit 1 ;;
esac
`

func actorHotWait(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not happen within %s", what, within)
}

func actorHotTasks(t *testing.T, dbPath string) []store.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	db, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: actorHotRepo})
	if err != nil {
		t.Fatal(err)
	}
	return tasks
}

func actorHotTaskByIssue(t *testing.T, dbPath string, number int) store.Task {
	t.Helper()
	for _, task := range actorHotTasks(t, dbPath) {
		if task.IssueNumber == number {
			return task
		}
	}
	t.Fatalf("task for issue %d missing", number)
	return store.Task{}
}

func actorHotLeadEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok && key != "" {
			env[key] = value
		}
	}
	if env["CLICKVIBE_WORKER_SOCKET"] == "" || env["CLICKVIBE_WORKER_CONTEXT"] == "" {
		t.Fatal("lead environment is missing its worker socket or context")
	}
	return env
}

func actorHotCLI(ctx context.Context, alias string, env map[string]string, args ...string) (*bytes.Buffer, *exec.Cmd) {
	cmd := exec.CommandContext(ctx, alias, args...)
	cmd.Env = os.Environ()
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return stdout, cmd
}

func actorHotRunCLI(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Run(); err != nil {
		t.Fatalf("cv-worker %v: %v: %s", cmd.Args[1:], err, cmd.Stderr)
	}
}

// actorHotRunAsync reaps an already-started gap CLI subprocess exactly once,
// feeding the Wait result through a buffered channel, and kills the process
// on cleanup only if it has not been reaped yet.
func actorHotRunAsync(t *testing.T, cmd *exec.Cmd) <-chan error {
	t.Helper()
	reaped := make(chan error, 1)
	t.Cleanup(func() {
		select {
		case <-reaped:
			return
		default:
			_ = cmd.Process.Kill()
			<-reaped
		}
	})
	go func() {
		reaped <- cmd.Wait()
		close(reaped)
	}()
	return reaped
}

// actorHotStartDaemon launches the real built daemon binary against the
// shared actor-hot fixture and waits until its node/info endpoint answers.
func actorHotStartDaemon(t *testing.T, binary string, cfg smokeConfig, root string) *smokeChild {
	t.Helper()
	log, err := os.Create(filepath.Join(t.TempDir(), "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "--config", cfg.path)
	cmd.Env = append(os.Environ(),
		smokeTokenEnv+"="+smokeToken,
		actorHotRootEnv+"="+root,
		"GIT_ALLOW_PROTOCOL=file",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		log.Close()
		t.Fatal(err)
	}
	log.Close()
	child := &smokeChild{cmd: cmd, done: make(chan struct{}), log: log.Name()}
	go func() {
		child.err = cmd.Wait()
		close(child.done)
	}()
	t.Cleanup(func() {
		select {
		case <-child.done:
			return
		default:
		}
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("stop actor fixture daemon: %v", err)
		}
		select {
		case <-child.done:
		case <-time.After(smokeTimeout):
			t.Errorf("actor fixture daemon %d did not exit during teardown", cmd.Process.Pid)
		}
	})
	child.await(t, func(ctx context.Context) bool {
		response, err := smokeGET(ctx, cfg.baseURL+"/api/v1/node/info", smokeToken)
		if err != nil {
			return false
		}
		defer response.Body.Close()
		var node struct {
			ID string `json:"node_id"`
		}
		return response.StatusCode == http.StatusOK &&
			json.NewDecoder(response.Body).Decode(&node) == nil && node.ID == smokeNode
	})
	return child
}

func actorHotMetas(t *testing.T, runtimeDir string) map[string]shim.Meta {
	t.Helper()
	records, err := shimRecords(runtimeDir)
	if err != nil {
		t.Fatalf("read shim records: %v", err)
	}
	metas := map[string]shim.Meta{}
	for _, meta := range records {
		metas[meta.Role] = meta
	}
	return metas
}

func actorHotAssertAlive(t *testing.T, metas map[string]shim.Meta) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, role := range []string{"lead", "worker"} {
		meta, ok := metas[role]
		if !ok {
			t.Fatalf("%s shim meta missing (%d records)", role, len(metas))
		}
		for _, candidate := range []struct {
			pid    int
			marker string
		}{{meta.ShimPID, meta.ShimStartTime}, {meta.ChildPID, meta.ChildStartTime}} {
			live, err := sysproc.ProcessMatches(ctx, candidate.pid, candidate.marker)
			if err != nil || !live {
				t.Fatalf("%s shim process %d is not the same live process: live=%t err=%v", role, candidate.pid, live, err)
			}
		}
	}
}

func TestActorHotUpgradeAcrossDaemonRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the daemon command and drives real processes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	root := t.TempDir()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	state := filepath.Join(root, "state")
	database := filepath.Join(state, "daemon.sqlite")

	prepareDaemonFixture(t, ctx, filepath.Join(root, "clickvibe-daemon"))

	// Seeded local bare origin with two files on main.
	git := func(dir string, args ...string) {
		t.Helper()
		out, err := deliveryGit(ctx, dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	source, origin := filepath.Join(root, "seed"), filepath.Join(root, "origin.git")
	git(root, "init", "-b", "main", source)
	for _, file := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(source, file), []byte("original\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(source, "add", ".")
	git(source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", "initial")
	git(root, "clone", "--bare", source, origin)
	gitConfig := fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/%s.git\n", origin, actorHotRepo)
	if err := os.WriteFile(filepath.Join(root, ".gitconfig"), []byte(gitConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	// The daemon resolves the managed Pi package and launches Node. Stub
	// that last executable boundary with the deterministic RPC fixture.
	testbin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fakebin := filepath.Join(root, "fakebin")
	if err := os.MkdirAll(fakebin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakebin, "gh"), []byte(fakeGHScript), 0o700); err != nil {
		t.Fatal(err)
	}
	piWrapper := fmt.Sprintf("#!/bin/sh\nexec %q -test.run='^TestActorHotPiChild$' -test.timeout=0 -- \"$@\" 2>>%q\n",
		testbin, filepath.Join(root, "pi-child.err"))
	piPackage := filepath.Join(root, "pi-package")
	piBundle := filepath.Join(piPackage, "dist", "bundle")
	if err := os.MkdirAll(piBundle, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piPackage, "package.json"), []byte(`{"name":"@earendil-works/pi-coding-agent","version":"1.7.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// The fake Node executable owns execution. Stub the layout probe's
	// expected files so this test still exercises the managed launch path.
	for _, module := range []string{"main.js", "cli/setup.js", "core/agent-session.js", "core/model-runtime.js", "core/settings-manager.js"} {
		path := filepath.Join(piPackage, "dist", module)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	piEntry := filepath.Join(piBundle, "cli.js")
	if err := os.WriteFile(piEntry, []byte(piWrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(piEntry, filepath.Join(fakebin, "pi")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakebin, "node"), []byte(piWrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, brief := range map[string]string{"impl.md": "implement a.txt", "second.md": "implement b.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(brief), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	configData := fmt.Sprintf(`{
  "node_id": %q, "state_dir": %q, "max_concurrent_tasks": 1, "max_concurrent_pi_turns": 2, "listen": "127.0.0.1:%d",
  "repos": [{"repo": %q, "enabled": true, "base_branch": "main", "merge_policy": "manual",
    "max_workers_per_task": 2, "max_review_rounds": 2, "worker_turn_timeout_minutes": 120,
    "roles": {"lead": {"backend": "pi", "model": "fixture-lead"},
      "worker": {"backend": "pi", "model": "fixture-worker"},
      "reviewer": {"backend": "pi", "model": "fixture-reviewer"}}}]
}`, smokeNode, state, port, actorHotRepo)
	configPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(configPath, []byte(configData), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("PATH", fakebin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Seed discovery before the daemon starts: the store cursor predates the
	// scanner's window, so both queued tasks survive the empty fake gh list.
	db, err := store.Open(database, 1000)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, actorHotRepo, now); err != nil {
		t.Fatal(err)
	}
	seed := []store.Task{
		{IssueKey: actorHotRepo + "#1", Repo: actorHotRepo, IssueNumber: 1, Title: "First change", State: store.Queued, CreatedAt: now},
		{IssueKey: actorHotRepo + "#2", Repo: actorHotRepo, IssueNumber: 2, Title: "Second change", State: store.Queued, CreatedAt: now},
	}
	if err := db.CommitDiscovery(ctx, actorHotRepo, now, seed, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	cfg := smokeConfig{path: configPath, database: database, baseURL: baseURL}
	daemonBinary := filepath.Join(root, "clickvibe-daemon")
	runtimeDir := filepath.Join(state, "runtime")
	shimtest.RegisterRuntime(t, runtimeDir)
	daemon := actorHotStartDaemon(t, daemonBinary, cfg, root)

	// The Lead session goes live and snapshots its task IPC environment.
	leadEnvPath := filepath.Join(root, "lead.env")
	actorHotWait(t, actorHotGap, "lead session with env snapshot", func() bool {
		_, err := os.Stat(leadEnvPath)
		return err == nil && actorHotTaskByIssue(t, database, 1).State == store.Running
	})
	first, second := actorHotTaskByIssue(t, database, 1), actorHotTaskByIssue(t, database, 2)
	if second.State != store.Queued {
		t.Fatalf("expected issue 2 queued, got %+v", second)
	}
	env := actorHotLeadEnv(t, leadEnvPath)
	alias := filepath.Join(runtimeDir, "bin", "cv-worker")
	if _, err := os.Lstat(alias); err != nil {
		t.Fatalf("stable cv-worker alias missing: %v", err)
	}

	// The test (not the fake Lead) spawns the initial worker via the real CLI.
	stdout, cmd := actorHotCLI(ctx, alias, env, "spawn", "--label", "impl",
		"--task-file", filepath.Join(root, "impl.md"), "--files", "a.txt")
	actorHotRunCLI(t, cmd)
	var impl runner.WorkerStatus
	if err := json.Unmarshal(stdout.Bytes(), &impl); err != nil || impl.WorkerID == "" ||
		impl.Label != "impl" || impl.State != "running" {
		t.Fatalf("impl spawn did not produce a running worker: %s", stdout)
	}
	var metas map[string]shim.Meta
	actorHotWait(t, actorHotGap, "impl worker shim meta", func() bool {
		metas = actorHotMetas(t, runtimeDir)
		lead, worker := metas["lead"], metas["worker"]
		if lead.ShimPID == 0 || lead.ChildPID == 0 || worker.ShimPID == 0 || worker.ChildPID == 0 {
			return false
		}
		workerLog := filepath.Join(root, "pi-"+strconv.Itoa(worker.ChildPID)+".log")
		commands, err := os.ReadFile(workerLog)
		return err == nil && strings.Contains(string(commands), "prompt id=")
	})
	actorHotAssertAlive(t, metas)

	// The original worker turn must be anchored to the configured budget
	// before the restart.
	workerLog := filepath.Join(root, "pi-"+strconv.Itoa(metas["worker"].ChildPID)+".log")
	actorHotWait(t, actorHotGap, "initial prompt in the original worker log", func() bool {
		commands, err := os.ReadFile(workerLog)
		return err == nil && strings.Contains(string(commands), "prompt id=") &&
			strings.Contains(string(commands), "implement a.txt")
	})
	roBefore, err := store.OpenReadOnly(database)
	if err != nil {
		t.Fatal(err)
	}
	originalTurn, err := roBefore.ActiveActorTurn(ctx, first.ID, impl.WorkerID)
	roBefore.Close()
	if err != nil {
		t.Fatalf("original active worker turn: %v", err)
	}
	if originalTurn.ExecutionStartedAt.IsZero() || originalTurn.ExecutionDeadline.IsZero() {
		t.Fatalf("original turn lacks execution window: %+v", originalTurn)
	}
	if window := originalTurn.ExecutionDeadline.Sub(originalTurn.ExecutionStartedAt); window != 120*time.Minute {
		t.Fatalf("original turn execution window %s, want 120m: %+v", window, originalTurn)
	}

	// Hot detach: SIGTERM the old daemon; the detached shims must survive.
	if err := daemon.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-daemon.done:
		if daemon.err != nil {
			log, _ := os.ReadFile(daemon.log)
			t.Fatalf("old daemon exited with error on SIGTERM: %v\n%s", daemon.err, log)
		}
	case <-time.After(30 * time.Second):
		log, _ := os.ReadFile(daemon.log)
		t.Fatalf("old daemon did not exit cleanly within 30s\n%s", log)
	}
	actorHotAssertAlive(t, metas)

	// The gap: hold the captured worker socket with a temporary stand-in
	// listener, run status + a gap spawn with a new label against it, capture
	// both request envelopes, and drop them without reply so the CLI's own
	// stable-ID retry carries the requests across the restart.
	gapCtx, gapCancel := context.WithTimeout(context.Background(), actorHotGap)
	defer gapCancel()
	listener, err := sysproc.ListenUnix(env["CLICKVIBE_WORKER_SOCKET"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	gapStatus, statusCmd := actorHotCLI(gapCtx, alias, env, "status", impl.WorkerID)
	gapSpawn, spawnCmd := actorHotCLI(gapCtx, alias, env, "spawn", "--label", "second",
		"--task-file", filepath.Join(root, "second.md"), "--files", "b.txt")
	if err := statusCmd.Start(); err != nil {
		t.Fatal(err)
	}
	statusDone := actorHotRunAsync(t, statusCmd)
	if err := spawnCmd.Start(); err != nil {
		t.Fatal(err)
	}
	spawnDone := actorHotRunAsync(t, spawnCmd)
	_ = listener.SetDeadline(time.Now().Add(5 * time.Second))
	captured := map[string]string{}
	var gapConns []*net.UnixConn
	for i := 0; i < 2; i++ {
		conn, err := listener.AcceptUnix()
		if err != nil {
			t.Fatalf("gap accept %d: %v", i, err)
		}
		defer conn.Close()
		gapConns = append(gapConns, conn)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var envelope struct {
			Request struct {
				Op        string `json:"op"`
				RequestID string `json:"request_id"`
			} `json:"request"`
		}
		err = json.NewDecoder(conn).Decode(&envelope)
		if err != nil {
			t.Fatalf("gap envelope %d: %v", i, err)
		}
		if len(envelope.Request.RequestID) != 36 {
			t.Fatalf("gap request id is not a stable UUID: %+v", envelope.Request)
		}
		captured[envelope.Request.Op] = envelope.Request.RequestID
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	for _, conn := range gapConns {
		_ = conn.Close()
	}
	gapSpawnID := captured["spawn"]
	if _, ok := captured["status"]; !ok {
		t.Fatalf("gap status envelope missing: %v", captured)
	}
	if gapSpawnID == "" {
		t.Fatalf("gap spawn envelope missing: %v", captured)
	}

	// The new daemon re-attaches the live sessions and drains the gap.
	daemon = actorHotStartDaemon(t, daemonBinary, cfg, root)
	if err := <-statusDone; err != nil {
		t.Fatalf("gap status: %v: %s", err, statusCmd.Stderr)
	}
	if err := <-spawnDone; err != nil {
		t.Fatalf("gap spawn: %v: %s", err, spawnCmd.Stderr)
	}
	var implStatus, secondSpawn runner.WorkerStatus
	if err := json.Unmarshal(gapStatus.Bytes(), &implStatus); err != nil || implStatus.WorkerID != impl.WorkerID || implStatus.State != "running" {
		t.Fatalf("gap status did not observe the running impl worker: %s", gapStatus)
	}
	if err := json.Unmarshal(gapSpawn.Bytes(), &secondSpawn); err != nil || secondSpawn.Label != "second" ||
		secondSpawn.State != "running" || secondSpawn.WorkerID == impl.WorkerID {
		t.Fatalf("gap spawn did not create a distinct running worker: %s", gapSpawn)
	}

	// The spawn outcome is durable in the per-task journal keyed by the
	// captured request id, with exactly one durable actor for the label.
	donePaths, err := filepath.Glob(filepath.Join(runtimeDir, "tasks", "*", "journal", "done-"+gapSpawnID+".json"))
	if err != nil || len(donePaths) != 1 {
		t.Fatalf("gap spawn request %s: expected one durable outcome, got %v (%v)", gapSpawnID, donePaths, err)
	}
	data, err := os.ReadFile(donePaths[0])
	if err != nil {
		t.Fatalf("spawn outcome journal missing: %v", err)
	}
	var done struct {
		Response struct {
			Results []runner.WorkerStatus `json:"results"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &done); err != nil || len(done.Response.Results) != 1 ||
		done.Response.Results[0].WorkerID != secondSpawn.WorkerID {
		t.Fatalf("spawn journal mismatch: %s err=%v", data, err)
	}
	ro, err := store.OpenReadOnly(database)
	if err != nil {
		t.Fatal(err)
	}
	actors, err := ro.Actors(ctx, first.ID)
	if err != nil {
		ro.Close()
		t.Fatal(err)
	}
	reloadedTurn, err := ro.ActiveActorTurn(ctx, first.ID, impl.WorkerID)
	ro.Close()
	if err != nil {
		t.Fatalf("re-attached active worker turn: %v", err)
	}
	if reloadedTurn.ID != originalTurn.ID ||
		!reloadedTurn.ExecutionStartedAt.Equal(originalTurn.ExecutionStartedAt) ||
		!reloadedTurn.ExecutionDeadline.Equal(originalTurn.ExecutionDeadline) {
		t.Fatalf("re-attached turn %+v differs from original %+v", reloadedTurn, originalTurn)
	}
	durable := 0
	for _, actor := range actors {
		if actor.Label == "second" {
			durable++
			if actor.ID != secondSpawn.WorkerID || actor.State != store.ActorRunning {
				t.Fatalf("durable second actor differs from the spawn response: %+v", actor)
			}
		}
	}
	if durable != 1 {
		t.Fatalf("expected exactly one durable actor labeled second, got %d: %+v", durable, actors)
	}
	if got := actorHotTaskByIssue(t, database, 1); got.State != store.Running {
		t.Fatalf("re-attached task left running state: %+v", got)
	}
	if got := actorHotTaskByIssue(t, database, 2); got.State != store.Queued {
		t.Fatalf("re-attached controller lost the slot: issue 2 state %q", got.State)
	}

	// The adopted Lead and first Worker fill the pinned cap of 2. Spawning
	// the second Worker across the restart must return while its turn waits.
	actorHotWait(t, actorHotGap, "second worker waiting for a Pi slot", func() bool {
		db, err := store.OpenReadOnly(database)
		if err != nil {
			return false
		}
		defer db.Close()
		actor, err := db.Actor(ctx, first.ID, secondSpawn.WorkerID)
		return err == nil && actor.LastAction == "waiting for daemon Pi turn slot"
	})

	// Removing the Pi field from the pinned fixture and signaling the same
	// restarted daemon must wake the queued turn: explicit 2 grows to the
	// omitted default of 4 by SIGHUP alone, before any active turn is
	// released.
	updated, err := os.ReadFile(cfg.path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(updated, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "max_concurrent_pi_turns")
	updated, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	next := cfg.path + ".new"
	if err := os.WriteFile(next, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, cfg.path); err != nil {
		t.Fatal(err)
	}
	if err := daemon.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	actorHotWait(t, actorHotGap, "second worker admitted by the SIGHUP wake", func() bool {
		entries, err := os.ReadDir(root)
		if err != nil {
			return false
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), "pi-") || !strings.HasSuffix(entry.Name(), ".log") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(root, entry.Name()))
			if err == nil && strings.Contains(string(data), "prompt id=") && strings.Contains(string(data), "implement b.txt") {
				return true
			}
		}
		return false
	})

	// Steer reaches the fake backend; abort settles the open turn while the
	// fake process keeps serving.
	_, cmd = actorHotCLI(ctx, alias, env, "send", impl.WorkerID, "--message", "steer: focus a.txt")
	actorHotRunCLI(t, cmd)
	_, cmd = actorHotCLI(ctx, alias, env, "abort", impl.WorkerID)
	actorHotRunCLI(t, cmd)
	commands, err := os.ReadFile(workerLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(commands), "\nprompt id="); got != 1 {
		t.Fatalf("original worker received %d prompts, want 1: %s", got, commands)
	}
	if !strings.Contains(string(commands), "steer id=") || !strings.Contains(string(commands), "msg=steer: focus a.txt") ||
		!strings.Contains(string(commands), "\nabort id=") || !strings.Contains(string(commands), "\nsettled\n") {
		t.Fatalf("the original worker did not receive steer and abort: %s", commands)
	}
	actorHotWait(t, actorHotGap, "worker leaving running state", func() bool {
		stdout, cmd := actorHotCLI(ctx, alias, env, "status", impl.WorkerID)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			return false
		}
		var status runner.WorkerStatus
		return json.Unmarshal(stdout.Bytes(), &status) == nil && status.State == store.ActorFailed
	})
	actorHotAssertAlive(t, metas)
}
