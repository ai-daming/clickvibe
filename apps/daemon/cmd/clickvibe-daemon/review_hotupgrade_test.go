package main

// End-to-end hot-upgrade matrix cases from docs/design/hot-upgrade.md §11:
//   case 1: reviewer live takeover (SIGTERM mid-turn, new daemon re-attaches)
//   case 2: reviewer exits during the downtime window (exit.json consumed)
//   case 4: merge critical section protects SIGTERM (flock held, no reconcile)
//   case 5: true crash recovery (SIGKILL shim+child, and merge pending effect)
//
// The tests drive the REAL built daemon binary with a REAL shim subcommand,
// a REAL git executable (local bare origin via HOME-scoped url insteadOf)
// and a fake gh CLI speaking the exact JSON shapes from internal/github.
// The reviewer agent is the test binary itself behind a "codex" shim script
// (mode CV_TEST_REVIEW_AGENT), gated by files so detach timing is
// deterministic instead of sleep-based.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

const (
	reviewAgentEnv   = "CV_TEST_REVIEW_AGENT"
	reviewRepo       = "fixture/dynamic"
	reviewBranch     = "clickvibe/issue-1"
	reviewNode       = "review-hot"
	reviewToken      = "review-hot-upgrade-token"
	reviewWaitLimit  = 20 * time.Second
	reviewPoll       = 25 * time.Millisecond
	gateTimeoutTicks = 800 // 0.05s per tick inside the fake gh/agent
)

// ---------------------------------------------------------------------------
// child entrypoint: fake codex app-server used as the detached reviewer
// ---------------------------------------------------------------------------

// TestReviewHotUpgradeAgentProcess turns the test binary into the fake
// reviewer agent (never selected in the parent test process).
func TestReviewHotUpgradeAgentProcess(t *testing.T) {
	if os.Getenv(reviewAgentEnv) == "" {
		return
	}
	runFakeReviewAgent()
	syscall.Exit(0)
}

// publishStartedMarker lands the marker by rename. The test reads it as
// soon as the file exists, so a marker created first and written afterwards
// is read empty whenever the writer loses the CPU in between. The temporary
// name carries the writer's pid, so two agents never share one. A failure
// leaves no temporary file behind and is returned, so the test log names
// the cause instead of a marker that never appeared.
func publishStartedMarker(path, content string) error {
	if path == "" {
		return nil
	}
	temporary := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	defer os.Remove(temporary)
	if err := os.WriteFile(temporary, []byte(content), 0600); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

func runFakeReviewAgent() {
	var wire sync.Mutex
	out := bufio.NewWriter(os.Stdout)
	send := func(value map[string]any) {
		data, err := json.Marshal(value)
		if err != nil {
			syscall.Exit(3)
		}
		wire.Lock()
		defer wire.Unlock()
		out.Write(data)
		out.WriteByte('\n')
		out.Flush()
	}
	reply := func(id json.RawMessage, result any) {
		send(map[string]any{"id": id, "result": result})
	}
	logLine := func(line []byte) {
		if log := os.Getenv("CV_TEST_PROMPT_LOG"); log != "" {
			f, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err == nil {
				f.Write(append(append([]byte{}, line...), '\n'))
				f.Close()
			}
		}
	}
	candidate := os.Getenv("CV_TEST_CANDIDATE")
	gate := os.Getenv("CV_TEST_GATE")
	started := os.Getenv("CV_TEST_STARTED_MARKER")
	exitAfter := os.Getenv("CV_TEST_EXIT_AFTER") != ""
	reviewed := make(chan bool, 1)
	submit := func() {
		send(map[string]any{"method": "item/tool/call", "id": "fixture-review", "params": map[string]any{
			"tool": "submit_review", "threadId": "sess-review-fixture", "turnId": "turn-1", "callId": "fixture-call",
			"arguments": map[string]string{"decision": "APPROVE", "baseline": candidate, "breakerState": "NORMAL", "scopeAudit": "NOT_REQUIRED", "summary": "Fixture approve", "decisionBrief": "Approved"},
		}})
		select {
		case accepted := <-reviewed:
			if !accepted {
				syscall.Exit(5)
			}
		case <-time.After(reviewWaitLimit):
			syscall.Exit(6)
		}
	}

	var hasReviewTool bool
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		logLine(line)
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				DynamicTools []struct {
					Name string `json:"name"`
				} `json:"dynamicTools"`
			} `json:"params"`
		}
		if json.Unmarshal(line, &frame) != nil || len(frame.ID) == 0 {
			continue
		}
		if string(frame.ID) == `"fixture-review"` {
			var ack struct {
				Result struct {
					Success bool `json:"success"`
				} `json:"result"`
			}
			reviewed <- json.Unmarshal(line, &ack) == nil && ack.Result.Success
			continue
		}
		switch frame.Method {
		case "thread/start":
			for _, tool := range frame.Params.DynamicTools {
				if tool.Name == "submit_review" {
					hasReviewTool = true
				}
			}
			reply(frame.ID, map[string]any{"thread": map[string]string{"id": "sess-review-fixture"}})
		case "turn/start":
			native := hasReviewTool
			reply(frame.ID, map[string]any{"turn": map[string]string{"id": "turn-1"}})
			go func() {
				// For an offline finish obtain the receipt before disconnect.
				// In the live case the replacement daemon serves the tool call.
				if exitAfter && native {
					submit()
				}
				if err := publishStartedMarker(started, fmt.Sprintf("%d %s", os.Getpid(), candidate)); err != nil {
					logLine([]byte("fake reviewer could not publish its started marker: " + err.Error()))
				}
				waitGateFile(gate)
				if os.Getenv("CV_TEST_REVIEW_POLICY") != "" {
					send(map[string]any{"method": "item/completed", "params": map[string]any{
						"threadId": "sess-review-fixture", "turnId": "turn-1",
						"item": map[string]string{"type": "agentMessage", "text": "I have started reviewing the diff."}}})
					send(map[string]any{"method": "turn/completed", "params": map[string]any{
						"threadId": "sess-review-fixture", "turn": map[string]any{
							"id": "turn-1", "status": "failed",
							"error": map[string]string{"message": "cyberPolicy: fixture reviewer stopped before a verdict\nAuthorization: Bearer reviewer-fixture-secret"},
						},
					}})
					return
				}
				text := "Review completed."
				if !native {
					// CI handoff recovery seeds a v1 journal with no client
					// tool support and a result already frozen in the sidecar.
					text = fmt.Sprintf(`{"decision":"APPROVE","baseline":%q,"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"Fixture approve"}`, candidate)
				} else if !exitAfter {
					submit()
				}
				send(map[string]any{"method": "item/completed", "params": map[string]any{
					"threadId": "sess-review-fixture", "turnId": "turn-1",
					"item": map[string]string{"type": "agentMessage", "text": text}}})
				send(map[string]any{"method": "turn/completed", "params": map[string]any{
					"threadId": "sess-review-fixture",
					"turn":     map[string]string{"id": "turn-1", "status": "completed"}}})
				if exitAfter {
					syscall.Exit(0)
				}
			}()
		default: // initialize and anything else
			reply(frame.ID, map[string]any{})
		}
	}
	// stdin closed (shim gone): linger briefly in case a gated turn still
	// needs to finish, then leave without ever printing test-framework noise.
	time.Sleep(2 * time.Second)
}

func waitGateFile(path string) {
	deadline := time.Now().Add(gateTimeoutTicks * 50 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	syscall.Exit(1)
}

// ---------------------------------------------------------------------------
// shared fixture
// ---------------------------------------------------------------------------

type reviewFixture struct {
	root, stateDir, workRoot, configPath, dbPath string
	binary, fakeBin, logPath                     string
	baseURL, nodeID                              string
	candidate, base                              string
	runtimeDir                                   string
	ghLog, promptLog, startedMarker              string
	gate, mergeEntered, mergeRelease, mergedFlag string
	exitAfter                                    bool
	policyFailure                                bool
	freeTextVerification                         bool
	shimCleanupRegistered                        bool
}

func buildReviewDaemon(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "clickvibe-daemon")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	prepareDaemonFixture(t, ctx, binary)
	return binary
}

func prepareDaemonFixture(t *testing.T, ctx context.Context, binary string) {
	t.Helper()
	if built := os.Getenv("CLICKVIBE_TEST_DAEMON"); built != "" {
		// Each test retains its own executable path for process and upgrade checks.
		contents, err := os.ReadFile(built)
		if err != nil {
			t.Fatalf("read daemon fixture: %v", err)
		}
		if err := os.WriteFile(binary, contents, 0o755); err != nil {
			t.Fatalf("copy daemon fixture: %v", err)
		}
		return
	}
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v\n%s", err, output)
	}
}

func newReviewFixture(t *testing.T, exitAfter bool) *reviewFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the daemon command and uses local Git processes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	binary := buildReviewDaemon(t)
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")

	// Local bare origin + branch topology via the real git executable.
	seed := filepath.Join(root, "seed")
	origin := filepath.Join(root, "origin.git")
	gitEnv := append(os.Environ(), "HOME="+root, "GIT_CONFIG_NOSYSTEM=1")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main", seed)
	writeFile(t, filepath.Join(seed, "a.txt"), "original\n")
	git("-C", seed, "add", ".")
	git("-C", seed, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", "base")
	git("-C", seed, "checkout", "-b", reviewBranch)
	writeFile(t, filepath.Join(seed, "a.txt"), "candidate\n")
	git("-C", seed, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-am", "candidate")
	git("clone", "--bare", seed, origin)
	base := git("-C", origin, "rev-parse", "main")
	candidate := git("-C", origin, "rev-parse", reviewBranch)
	// HOME-scoped url rewrite (daemon env also carries HOME=root); the user's
	// own git config is never touched.
	writeFile(t, filepath.Join(root, ".gitconfig"),
		fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/%s.git\n", origin, reviewRepo))

	// Fake gh CLI.
	fakeBin := filepath.Join(root, "bin")
	if err := os.MkdirAll(fakeBin, 0700); err != nil {
		t.Fatal(err)
	}
	gh := filepath.Join(fakeBin, "gh")
	writeFile(t, gh, reviewFakeGHScript())
	if err := os.Chmod(gh, 0700); err != nil {
		t.Fatal(err)
	}
	// Fake reviewer agent: the test binary behind a codex shim script.
	codex := filepath.Join(fakeBin, "codex")
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, codex, fmt.Sprintf("#!/bin/sh\nexec %q -test.run='^TestReviewHotUpgradeAgentProcess$'\n", testBinary))
	if err := os.Chmod(codex, 0700); err != nil {
		t.Fatal(err)
	}

	fx := &reviewFixture{
		root: root, stateDir: stateDir, workRoot: filepath.Join(stateDir, "worktrees"),
		dbPath: filepath.Join(stateDir, "daemon.sqlite"), binary: binary, fakeBin: fakeBin,
		nodeID:    newFixtureNodeID(t, reviewNode),
		candidate: candidate, base: base,
		runtimeDir:    filepath.Join(stateDir, "runtime"),
		ghLog:         filepath.Join(root, "gh-calls.log"),
		promptLog:     filepath.Join(root, "review-prompts.log"),
		startedMarker: filepath.Join(root, "agent-started.marker"),
		gate:          filepath.Join(root, "approve.gate"),
		mergeEntered:  filepath.Join(root, "merge.entered"),
		mergeRelease:  filepath.Join(root, "merge.release"),
		mergedFlag:    filepath.Join(root, "gh-merged.flag"),
		exitAfter:     exitAfter,
	}
	fx.configPath = filepath.Join(root, "config.json")
	fx.logPath = filepath.Join(root, "daemon.log")

	// Managed worktree at the exact candidate head, created through the
	// production Worktrees implementation so the layout matches the daemon.
	repoCfg := config.Repo{Repo: reviewRepo, BaseBranch: "main"}
	wt := &runner.Worktrees{Root: fx.workRoot, Env: func(config.Repo) []string {
		return append(os.Environ(), "HOME="+root, "GIT_CONFIG_NOSYSTEM=1")
	}}
	ws, err := wt.Prepare(context.Background(), repoCfg, 1, 1)
	if err != nil {
		t.Fatalf("prepare managed worktree: %v", err)
	}
	git("-C", ws.Dir, "fetch", origin, "refs/heads/"+reviewBranch)
	git("-C", ws.Dir, "reset", "--hard", "FETCH_HEAD")
	if head, err := wt.Head(context.Background(), ws); err != nil || head != candidate {
		t.Fatalf("worktree head %s != candidate %s (err %v)", head, candidate, err)
	}

	// Seed the task rows while no daemon is running.
	db, err := store.Open(fx.dbPath, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, reviewRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, reviewRepo, now, []store.Task{{
		IssueKey: reviewRepo + "#1", Repo: reviewRepo, IssueNumber: 1,
		Title: "Fixture issue", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Release the fixture's gated child processes.
		if _, err := os.Stat(fx.mergeEntered); err == nil {
			_ = os.WriteFile(fx.mergeRelease, nil, 0600)
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(fx.mergedFlag); err == nil {
					break
				}
				time.Sleep(reviewPoll)
			}
		}
		_ = os.WriteFile(fx.gate, nil, 0600)
	})
	writeReviewConfig(t, fx)
	return fx
}

func writeReviewConfig(t *testing.T, fx *reviewFixture) {
	t.Helper()
	address := newFixtureListenAddress(t)
	fx.baseURL = "http://" + address
	configData, err := json.Marshal(map[string]any{
		"node_id": fx.nodeID, "state_dir": fx.stateDir, "max_concurrent_tasks": 1,
		"listen": address,
		"repos": []map[string]any{{
			"repo": reviewRepo, "enabled": true, "base_branch": "main",
			"merge_policy": "manual", "max_workers_per_task": 2,
			"worker_turn_timeout_minutes": 5, "max_review_rounds": 3,
			"roles": map[string]any{
				"lead":     map[string]string{"backend": "codex", "model": "fixture-lead"},
				"worker":   map[string]string{"backend": "pi", "model": "fixture-worker"},
				"reviewer": map[string]string{"backend": "codex", "model": "fixture-reviewer"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, fx.configPath, string(configData))
}

func (fx *reviewFixture) seedTask(t *testing.T, state string, approved bool) store.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := store.Open(fx.dbPath, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, ok, err := db.Claim(ctx, 1, []string{reviewRepo})
	if err != nil || !ok {
		t.Fatalf("seed claim: ok=%t err=%v", ok, err)
	}
	updated, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.State, task.ResumeState = store.Queued, state
		task.Branch = reviewBranch
		task.PRNumber = 17
		task.PRURL = "https://example.test/pull/17"
		task.ReviewedBaseSHA = fx.base
		if approved {
			task.ReviewedSHA = fx.candidate
			task.ApprovedSHA = fx.candidate
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

func (fx *reviewFixture) env() []string {
	env := make([]string, 0, len(os.Environ())+16)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case name == "HOME" || name == "PATH" || name == "CLICKVIBE_DAEMON_TOKEN":
		case strings.HasPrefix(name, "CV_TEST_"), strings.HasPrefix(name, "GH_"),
			strings.HasPrefix(name, "GITHUB_"), strings.HasPrefix(name, "GIT_CONFIG_"):
		default:
			env = append(env, kv)
		}
	}
	if fx.policyFailure {
		env = append(env, "CV_TEST_REVIEW_POLICY=1")
	}
	if fx.freeTextVerification {
		env = append(env, "CV_TEST_FREE_TEXT_VERIFICATION=1")
	}
	if fx.exitAfter {
		env = append(env, "CV_TEST_EXIT_AFTER=1")
	}
	return append(env,
		"HOME="+fx.root,
		"PATH="+fx.fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"CLICKVIBE_DAEMON_TOKEN="+reviewToken,
		"CV_TEST_CANDIDATE="+fx.candidate,
		"CV_TEST_BASE="+fx.base,
		"CV_TEST_GH_LOG="+fx.ghLog,
		"CV_TEST_MERGE_ENTERED="+fx.mergeEntered,
		"CV_TEST_MERGE_RELEASE="+fx.mergeRelease,
		"CV_TEST_MERGED_FLAG="+fx.mergedFlag,
		"CV_TEST_STARTED_MARKER="+fx.startedMarker,
		"CV_TEST_GATE="+fx.gate,
		"CV_TEST_PROMPT_LOG="+fx.promptLog,
		"CV_TEST_REVIEW_AGENT=codex",
	)
}

func reviewFakeGHScript() string {
	return `#!/bin/sh
args="$*"
printf '%s\n' "$args" >> "$CV_TEST_GH_LOG"
case "$# $args" in
*" api --hostname github.com repos/fixture/dynamic/issues/1/dependencies/blocked_by --method GET "*)
  printf '[[]]'
  ;;
"10 api --hostname github.com repos/fixture/dynamic/issues/1 --method PATCH -f state=closed -f state_reason=completed")
  if [ ! -f "$CV_TEST_MERGED_FLAG" ] || [ -f "$CV_TEST_MERGED_FLAG.issue-closed" ]; then
    echo "fixture issue closure requires a confirmed merge and an open issue" >&2
    exit 1
  fi
  : > "$CV_TEST_MERGED_FLAG.issue-closed"
  printf '{"number":1,"state":"closed","state_reason":"completed"}'
  ;;
"6 api --hostname github.com repos/fixture/dynamic/issues/1 --method GET")
  if [ -f "$CV_TEST_MERGED_FLAG.issue-closed" ]; then state=closed; else state=open; fi
  body=""
  if [ -n "${CV_TEST_REVIEW_POLICY:-}" ]; then body='## Verification\n- Manual: latency | ./measure'; fi
  if [ -n "${CV_TEST_FREE_TEXT_VERIFICATION:-}" ]; then body='## Verification\n- 运行 ./measure 并保留报告'; fi
  printf '{"number":1,"title":"Fixture issue","body":"%s","state":"%s","repository_url":"","url":"","labels":[],"created_at":"2026-01-01T00:00:00Z"}' "$body" "$state"
  ;;
*" api --hostname github.com repos/fixture/dynamic/issues --method GET "*)
  printf '[]'
  ;;
*"pulls/17/merge"*)
  : > "$CV_TEST_MERGE_ENTERED"
  i=0
  while [ ! -f "$CV_TEST_MERGE_RELEASE" ]; do
    sleep 0.05
    i=$((i+1))
    if [ "$i" -gt ` + fmt.Sprint(gateTimeoutTicks) + ` ]; then echo "fixture merge gate timeout" >&2; exit 1; fi
  done
  sha=$(printf '%s' "$args" | sed -n 's/.*-f sha=\([0-9a-f]*\).*/\1/p')
  : > "$CV_TEST_MERGED_FLAG"
  # Mint the deterministic merge commit GitHub would report: derived from
  # the frozen base and the merged head so the exact commit GET below can
  # serve its real ordered parents.
  oid=$(printf '%s %s' "$CV_TEST_BASE" "$sha" | git hash-object --stdin)
  printf '%s' "$oid" > "$CV_TEST_MERGED_FLAG.merge-oid"
  printf '{"sha":"%s","merged":true}' "$sha"
  ;;
*"git/commits/"*)
  if [ ! -f "$CV_TEST_MERGED_FLAG.merge-oid" ]; then
    echo "fixture has no merged commit before the acknowledged merge" >&2
    exit 1
  fi
  oid=$(cat "$CV_TEST_MERGED_FLAG.merge-oid")
  printf '{"sha":"%s","parents":[{"sha":"%s"},{"sha":"%s"}]}' "$oid" "$CV_TEST_BASE" "$CV_TEST_CANDIDATE"
  ;;
*"pr view 17"*)
  if [ -f "$CV_TEST_MERGED_FLAG" ]; then
    state=merged
    mergeCommit=",\"mergeCommit\":{\"oid\":\"$(cat "$CV_TEST_MERGED_FLAG.merge-oid")\"}"
  else
    state=open
    mergeCommit=",\"mergeCommit\":null"
  fi
  printf '{"number":17,"url":"https://example.test/pull/17","title":"Fixture PR","body":"Fixture body","state":"%s","headRefName":"clickvibe/issue-1","headRefOid":"%s","baseRefName":"main","baseRefOid":"%s","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","isDraft":false,"isCrossRepository":false%s,"statusCheckRollup":[]}' "$state" "$CV_TEST_CANDIDATE" "$CV_TEST_BASE" "$mergeCommit"
  ;;
*"pr checks 17"*)
  printf '[]'
  ;;
*)
  printf 'unexpected gh invocation: %s\n' "$args" >&2
  exit 1
  ;;
esac
`
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// daemon child management
// ---------------------------------------------------------------------------

type reviewDaemon struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
	log  string
}

func startReviewDaemon(t *testing.T, fx *reviewFixture) *reviewDaemon {
	t.Helper()
	for attempt := 1; ; attempt++ {
		child := launchReviewDaemon(t, fx)
		err := child.awaitHealthy(t.Context(), fx)
		if err == nil {
			return child
		}
		if attempt == fixtureStartupAttempts || !fixtureListenerConflict(err.Error()) {
			t.Fatalf("review daemon startup failed on attempt %d of %d: %v", attempt, fixtureStartupAttempts, err)
		}
		t.Logf("review daemon startup attempt %d lost the probe port to a foreign listener; retrying on a fresh port", attempt)
		writeReviewConfig(t, fx)
	}
}

func launchReviewDaemon(t *testing.T, fx *reviewFixture) *reviewDaemon {
	t.Helper()
	cmd := exec.Command(fx.binary, "--config", fx.configPath)
	cmd.Env = fx.env()
	output, err := os.Create(fx.logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = output, output
	if !fx.shimCleanupRegistered {
		shimtest.RegisterRuntime(t, fx.runtimeDir)
		fx.shimCleanupRegistered = true
	}
	if err := cmd.Start(); err != nil {
		_ = output.Close()
		t.Fatal(err)
	}
	child := &reviewDaemon{cmd: cmd, done: make(chan struct{}), log: fx.logPath}
	go func() {
		child.err = cmd.Wait()
		output.Close()
		close(child.done)
	}()
	t.Cleanup(func() {
		select {
		case <-child.done:
			return
		default:
		}
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("stop review fixture daemon: %v", err)
		}
		select {
		case <-child.done:
		case <-time.After(10 * time.Second):
			t.Errorf("review fixture daemon %d did not exit during teardown", cmd.Process.Pid)
		}
	})
	return child
}

func (d *reviewDaemon) awaitHealthy(ctx context.Context, fx *reviewFixture) error {
	ctx, cancel := context.WithTimeout(ctx, reviewWaitLimit)
	defer cancel()
	ticker := time.NewTicker(reviewPoll)
	defer ticker.Stop()
	for {
		if fixtureNodeReady(ctx, fx.baseURL, reviewToken, fx.nodeID) {
			return nil
		}
		select {
		case <-d.done:
			log, _ := os.ReadFile(d.log)
			return fmt.Errorf("daemon exited during startup: %v\n%s", d.err, log)
		case <-ctx.Done():
			log, _ := os.ReadFile(d.log)
			return fmt.Errorf("daemon never became healthy: %w\n%s", ctx.Err(), log)
		case <-ticker.C:
		}
	}
}

func (d *reviewDaemon) exited() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

func (d *reviewDaemon) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := d.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signal daemon %v: %v", sig, err)
	}
}

func (d *reviewDaemon) waitExit(t *testing.T, limit time.Duration) {
	t.Helper()
	select {
	case <-d.done:
	case <-time.After(limit):
		log, _ := os.ReadFile(d.log)
		t.Fatalf("daemon did not exit within %s\n%s", limit, log)
	}
	if d.err != nil {
		log, _ := os.ReadFile(d.log)
		t.Fatalf("daemon exited with error: %v\n%s", d.err, log)
	}
}

// ---------------------------------------------------------------------------
// observation helpers
// ---------------------------------------------------------------------------

func waitFile(t *testing.T, path string, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(reviewPoll)
	}
	t.Fatalf("file %s never appeared within %s", path, limit)
}

func awaitTaskState(t *testing.T, fx *reviewFixture, id, want string) store.Task {
	t.Helper()
	deadline := time.Now().Add(reviewWaitLimit)
	for time.Now().Before(deadline) {
		detail, err := getTaskOverHTTP(fx, id)
		if err == nil && detail.State == want {
			return detail.Task
		}
		time.Sleep(reviewPoll)
	}
	detail, err := getTaskOverHTTP(fx, id)
	if err != nil {
		t.Fatalf("task state never reached %s: %v", want, err)
	}
	t.Fatalf("task state = %q, want %q (task=%+v)", detail.State, want, detail.Task)
	return store.Task{}
}

type taskDetail struct {
	store.Task
	Runs      []store.Run `json:"runs"`
	Attention *struct {
		store.Attention
		Takeover *store.ReviewTakeover `json:"review_takeover"`
	} `json:"attention"`
	HumanReview *store.HumanReview `json:"human_review"`
}

func getTaskOverHTTP(fx *reviewFixture, id string) (taskDetail, error) {
	var zero taskDetail
	req, err := http.NewRequest(http.MethodGet, fx.baseURL+"/api/v1/tasks/"+url.PathEscape(id), nil)
	if err != nil {
		return zero, err
	}
	req.Header.Set("Authorization", "Bearer "+reviewToken)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return zero, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("task api status %d", response.StatusCode)
	}
	var detail taskDetail
	if err := json.NewDecoder(response.Body).Decode(&detail); err != nil {
		return zero, err
	}
	return detail, nil
}

func awaitShimMeta(t *testing.T, fx *reviewFixture) shim.Meta {
	t.Helper()
	root := filepath.Join(fx.runtimeDir, "shims")
	deadline := time.Now().Add(reviewWaitLimit)
	var lastErr error
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(root)
		if err == nil {
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				meta, err := shim.ReadMeta(filepath.Join(root, entry.Name()))
				if err == nil && meta.Role == "reviewer" && meta.ChildPID > 0 {
					return meta
				}
				lastErr = err
			}
		}
		time.Sleep(reviewPoll)
	}
	t.Fatalf("reviewer shim meta never appeared: %v", lastErr)
	return shim.Meta{}
}

func processAlive(pid int, marker string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	live, err := sysproc.ProcessMatches(ctx, pid, marker)
	return err == nil && live
}

func awaitReviewCompleted(t *testing.T, fx *reviewFixture, id string, meta shim.Meta) {
	t.Helper()
	deadline := time.Now().Add(reviewWaitLimit)
	var last taskDetail
	for time.Now().Before(deadline) {
		detail, err := getTaskOverHTTP(fx, id)
		if err == nil {
			last = detail
			for _, run := range detail.Runs {
				if detail.State == store.ReadyToMerge && run.Role == "reviewer" &&
					fmt.Sprint(run.ID) == meta.RunID && run.PID == meta.ChildPID && run.Status == "done" {
					return
				}
			}
			if detail.State == store.Reconcile {
				t.Fatalf("Reviewer entered reconcile: %s", detail.ReconcileReason)
			}
		}
		time.Sleep(reviewPoll)
	}
	t.Fatalf("original Reviewer run %s (PID %d) did not complete: %+v", meta.RunID, meta.ChildPID, last)
}

func countPrompts(t *testing.T, fx *reviewFixture) int {
	t.Helper()
	data, err := os.ReadFile(fx.promptLog)
	if err != nil {
		t.Fatalf("read prompt log: %v", err)
	}
	return bytes.Count(data, []byte(`turn/start`))
}

func openStoreOffline(t *testing.T, fx *reviewFixture) *store.Store {
	t.Helper()
	db, err := store.Open(fx.dbPath, 100)
	if err != nil {
		t.Fatalf("offline store open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func taskByID(t *testing.T, db *store.Store, id string) store.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, err := db.Task(ctx, id)
	if err != nil {
		t.Fatalf("read task %s: %v", id, err)
	}
	return task
}

// seedReviewFixture prepares the git/store topology and starts the first
// daemon; it returns the seeded task and the first daemon process.
func seedReviewFixture(t *testing.T, state string, approved bool) (*reviewFixture, store.Task, *reviewDaemon) {
	fx := newReviewFixture(t, false)
	task := fx.seedTask(t, state, approved)
	daemon := startReviewDaemon(t, fx)
	return fx, task, daemon
}

// ---------------------------------------------------------------------------
// case 1: Reviewer hot-restart takeover (live turn, new daemon re-attaches)
// ---------------------------------------------------------------------------

func TestReviewHotUpgradeLiveTakeover(t *testing.T) {
	fx := newReviewFixture(t, false)
	fx.freeTextVerification = true
	seed := fx.seedTask(t, store.Reviewing, false)
	daemon := startReviewDaemon(t, fx)

	// Wait until the detached reviewer turn is anchored: shim meta published,
	// agent started marker written with its real PID, child verified alive.
	meta := awaitShimMeta(t, fx)
	waitFile(t, fx.startedMarker, reviewWaitLimit)
	data, err := os.ReadFile(fx.startedMarker)
	if err != nil {
		t.Fatal(err)
	}
	var childPID int
	if _, err := fmt.Sscanf(string(data), "%d", &childPID); err != nil {
		t.Fatalf("started marker %q: %v", data, err)
	}
	if childPID != meta.ChildPID {
		t.Fatalf("agent pid %d does not match the shim meta %d", childPID, meta.ChildPID)
	}
	if !processAlive(childPID, meta.ChildStartTime) {
		t.Fatalf("agent child %d is not live before the restart", childPID)
	}

	// Install the candidate atomically while the old executable is still running.
	binary, err := os.ReadFile(fx.binary)
	if err != nil {
		t.Fatal(err)
	}
	candidateBinary := fx.binary + ".new"
	if err := os.WriteFile(candidateBinary, binary, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(candidateBinary, fx.binary); err != nil {
		t.Fatal(err)
	}
	restartStarted := time.Now()
	daemon.signal(t, syscall.SIGTERM)
	daemon.waitExit(t, 30*time.Second)
	if !processAlive(childPID, meta.ChildStartTime) {
		t.Fatal("old reviewer child was killed by the daemon restart")
	}

	// Start the new daemon BEFORE releasing the gate; it must re-attach.
	next := startReviewDaemon(t, fx)
	t.Logf("control plane ready after %s", time.Since(restartStarted).Round(time.Millisecond))
	if !processAlive(childPID, meta.ChildStartTime) {
		t.Fatal("reviewer child died while the new daemon attached")
	}
	if err := os.WriteFile(fx.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}

	awaitReviewCompleted(t, fx, seed.ID, meta)
	next.signal(t, syscall.SIGTERM)
	next.waitExit(t, 30*time.Second)

	// Offline verification: exact reviewed SHA, single review, no reconcile.
	db := openStoreOffline(t, fx)
	final := taskByID(t, db, seed.ID)
	if final.ReviewedSHA != fx.candidate || final.State != store.ReadyToMerge {
		t.Fatalf("final task = %+v, want ReadyToMerge at %s", final, fx.candidate)
	}
	if final.ReconcileReason != "" || final.PendingEffect != "" {
		t.Fatalf("hot takeover produced reconcile bookkeeping: %+v", final)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runs, err := db.Runs(ctx, final.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	reviews := 0
	for _, run := range runs {
		if run.Role == "reviewer" {
			reviews++
			if run.Status != "done" || run.PID != childPID {
				t.Fatalf("reviewer run = %+v, want done at pid %d", run, childPID)
			}
		}
	}
	if reviews != 1 {
		t.Fatalf("reviewer run count = %d, want exactly 1 (no duplicate review)", reviews)
	}
	if n := countPrompts(t, fx); n != 1 {
		t.Fatalf("reviewer prompt count = %d, want 1", n)
	}
	prompt, err := os.ReadFile(fx.promptLog)
	if err != nil || !bytes.Contains(prompt, []byte("运行 ./measure 并保留报告")) || bytes.Contains(prompt, []byte("free-text-verification")) {
		t.Fatalf("reviewer prompt did not keep the Issue guidance as prose: %v", err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range tasks {
		if entry.State == store.Reconcile {
			t.Fatalf("unexpected reconcile task: %+v", entry)
		}
	}
}

// ---------------------------------------------------------------------------
// case 2: reviewer exits during the downtime window (exit.json consumed)
// ---------------------------------------------------------------------------

func TestReviewHotUpgradeExitDuringDowntime(t *testing.T) {
	fx := newReviewFixture(t, true) // agent exits cleanly after the verdict
	seed := fx.seedTask(t, store.Reviewing, false)
	daemon := startReviewDaemon(t, fx)

	meta := awaitShimMeta(t, fx)
	waitFile(t, fx.startedMarker, reviewWaitLimit)
	daemon.signal(t, syscall.SIGTERM)
	daemon.waitExit(t, 30*time.Second)
	if !processAlive(meta.ChildPID, meta.ChildStartTime) {
		t.Fatal("agent must still be gated when the old daemon is gone")
	}

	// The agent finishes and exits while NO daemon is running.
	if err := os.WriteFile(fx.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(reviewWaitLimit)
	for {
		if !processAlive(meta.ChildPID, meta.ChildStartTime) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent did not exit after the gate was released")
		}
		time.Sleep(reviewPoll)
	}
	// The shim journals the clean exit before the new daemon starts.
	exitPath := filepath.Join(meta.Dir, "exit.json")
	waitFile(t, exitPath, reviewWaitLimit)
	exit, err := shim.ReadExit(meta.Dir)
	if err != nil || exit.ExitCode != 0 || exit.Signal != "" || exit.LastSeq == 0 {
		t.Fatalf("previous shim did not journal the clean exit: %+v (%v)", exit, err)
	}

	next := startReviewDaemon(t, fx)
	awaitReviewCompleted(t, fx, seed.ID, meta)
	next.signal(t, syscall.SIGTERM)
	next.waitExit(t, 30*time.Second)

	db := openStoreOffline(t, fx)
	final := taskByID(t, db, seed.ID)
	if final.ReviewedSHA != fx.candidate || final.State != store.ReadyToMerge {
		t.Fatalf("final task = %+v, want ReadyToMerge at %s", final, fx.candidate)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runs, err := db.Runs(ctx, final.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	reviews := 0
	for _, run := range runs {
		if run.Role == "reviewer" {
			reviews++
			if run.Status != "done" || fmt.Sprint(run.ID) != meta.RunID || run.PID != meta.ChildPID {
				t.Fatalf("offline reviewer run = %+v, want original run %s PID %d marked done", run, meta.RunID, meta.ChildPID)
			}
		}
	}
	if reviews != 1 || countPrompts(t, fx) != 1 {
		t.Fatalf("review count %d, prompt count %d, want 1/1", reviews, countPrompts(t, fx))
	}
	for _, entry := range mustTasks(t, db) {
		if entry.State == store.Reconcile {
			t.Fatalf("unexpected reconcile task: %+v", entry)
		}
	}
}

func mustTasks(t *testing.T, db *store.Store) []store.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	return tasks
}

// ---------------------------------------------------------------------------
// case 4: merge critical section protects SIGTERM (flock held, no reconcile)
// ---------------------------------------------------------------------------

func TestReviewHotUpgradeMergeCriticalSection(t *testing.T) {
	fx := newReviewFixture(t, false)
	seed := fx.seedTask(t, store.Merging, true)
	blockFixturePortWithForeignListener(t, fx.baseURL, reviewToken, reviewNode)
	daemon := startReviewDaemon(t, fx)

	// The guarded merge entered its remote-write critical section: the
	// pending effect is durably recorded before the mutating call.
	waitFile(t, fx.mergeEntered, reviewWaitLimit)
	detail, err := getTaskOverHTTP(fx, seed.ID)
	if err != nil || detail.PendingEffect != "merge:"+fx.candidate {
		t.Fatalf("guarded merge was entered without its recorded pending effect: %+v (%v)", detail, err)
	}

	// While the critical section is in flight the old daemon must keep the
	// database lock and refuse a second instance.
	daemon.signal(t, syscall.SIGTERM)
	time.Sleep(1500 * time.Millisecond) // bounded: gate not yet released
	if daemon.exited() {
		log, _ := os.ReadFile(daemon.log)
		t.Fatalf("daemon exited during the merge critical section\n%s", log)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	contender := exec.CommandContext(ctx, fx.binary, "--config", fx.configPath)
	contender.Env = fx.env()
	if output, err := contender.CombinedOutput(); err == nil || !strings.Contains(string(output), store.ErrLocked.Error()) {
		t.Fatalf("second daemon during critical section: %v\n%s", err, output)
	}

	// Release the mock remote write; the daemon settles the merge and exits.
	if err := os.WriteFile(fx.mergeRelease, nil, 0600); err != nil {
		t.Fatal(err)
	}
	daemon.waitExit(t, 60*time.Second)

	db := openStoreOffline(t, fx)
	final := taskByID(t, db, seed.ID)
	if final.State != store.Merged || final.PendingEffect != "" {
		t.Fatalf("final task = %+v, want Merged with the pending effect cleared", final)
	}
	if final.ReconcileReason != "" {
		t.Fatalf("merge critical section produced reconcile: %+v", final)
	}
	runs, err := db.Runs(t.Context(), final.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	merges := 0
	for _, run := range runs {
		if run.Role == "merge" {
			merges++
			if run.Status != "done" {
				t.Fatalf("merge run = %+v, want done", run)
			}
		}
	}
	if merges != 1 {
		t.Fatalf("merge run count = %d, want 1", merges)
	}
	for _, entry := range mustTasks(t, db) {
		if entry.State == store.Reconcile {
			t.Fatalf("unexpected reconcile task: %+v", entry)
		}
	}
	if _, err := os.Stat(fx.mergedFlag); err != nil {
		t.Fatalf("mock remote merge never confirmed: %v", err)
	}
	calls, err := os.ReadFile(fx.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	var issueCalls []string
	mergeEntered := false
	commitReads := 0
	for _, call := range strings.Split(string(calls), "\n") {
		if strings.Contains(call, "pulls/17/merge") {
			mergeEntered = true
		}
		if mergeEntered && strings.Contains(call, "git/commits/") {
			commitReads++
			if !strings.Contains(call, "--method GET") {
				t.Fatalf("the merged commit proof must be a repo-scoped GET: %s", call)
			}
		}
		if mergeEntered && strings.HasPrefix(call, "api --hostname github.com repos/fixture/dynamic/issues/1 --method ") {
			issueCalls = append(issueCalls, call)
		}
	}
	const issueAPI = "api --hostname github.com repos/fixture/dynamic/issues/1 --method "
	want := []string{issueAPI + "GET", issueAPI + "PATCH -f state=closed -f state_reason=completed", issueAPI + "GET"}
	if !slices.Equal(issueCalls, want) {
		t.Fatalf("source issue calls after merge = %q, want %q", issueCalls, want)
	}
	if commitReads != 1 {
		t.Fatalf("the finalization proof fetched the merged commit %d times before any issue I/O, want exactly 1", commitReads)
	}
}

// ---------------------------------------------------------------------------
// case 5: true crash recovery (SIGKILL, no exit.json / pending merge effect)
// ---------------------------------------------------------------------------

func TestReviewHotUpgradeTrueCrashReviewingRequeue(t *testing.T) {
	fx := newReviewFixture(t, false)
	seed := fx.seedTask(t, store.Reviewing, false)
	daemon := startReviewDaemon(t, fx)

	meta := awaitShimMeta(t, fx)
	waitFile(t, fx.startedMarker, reviewWaitLimit)
	daemon.signal(t, syscall.SIGTERM)
	daemon.waitExit(t, 30*time.Second)

	// True crash: SIGKILL the shim, then the agent child; no exit.json.
	for _, victim := range []struct {
		pid    int
		marker string
	}{{meta.ShimPID, meta.ShimStartTime}, {meta.ChildPID, meta.ChildStartTime}} {
		if !processAlive(victim.pid, victim.marker) {
			t.Fatalf("victim pid %d not live before the crash injection", victim.pid)
		}
		if err := syscall.Kill(victim.pid, syscall.SIGKILL); err != nil {
			t.Fatalf("SIGKILL %d: %v", victim.pid, err)
		}
	}
	deadline := time.Now().Add(30 * time.Second)
	for processAlive(meta.ChildPID, meta.ChildStartTime) && time.Now().Before(deadline) {
		time.Sleep(reviewPoll)
	}
	if _, err := os.Stat(filepath.Join(meta.Dir, "exit.json")); !os.IsNotExist(err) {
		t.Fatalf("crashed shim must not publish exit.json: %v", err)
	}

	// Drain keeps the requeued task observable instead of instantly re-claimed.
	db := openStoreOffline(t, fx)
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := db.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeDrain(store.DrainStage) })
		if err != nil {
			t.Fatal(err)
		}
	}()
	db.Close()

	next := startReviewDaemon(t, fx)
	awaitTaskState(t, fx, seed.ID, store.Queued)
	next.signal(t, syscall.SIGTERM)
	next.waitExit(t, 30*time.Second)

	db = openStoreOffline(t, fx)
	final := taskByID(t, db, seed.ID)
	if final.State != store.Queued || final.ResumeState != store.Reviewing {
		t.Fatalf("crashed review = %+v, want queued with resume_state=reviewing", final)
	}
	if final.PendingEffect != "" {
		t.Fatalf("side-effect-free review requeue kept %q", final.PendingEffect)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runs, err := db.Runs(ctx, final.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	interrupted := 0
	for _, run := range runs {
		if run.Role == "reviewer" && run.Status == "interrupted" {
			interrupted++
		}
	}
	if interrupted != 1 {
		t.Fatalf("interrupted reviewer runs = %d, want 1", interrupted)
	}
	for _, entry := range mustTasks(t, db) {
		if entry.State == store.Reconcile {
			t.Fatalf("side-effect-free reviewing must never reconcile: %+v", entry)
		}
	}
}

func TestReviewHotUpgradeTrueCrashMergingReconcile(t *testing.T) {
	fx := newReviewFixture(t, false)
	seed := fx.seedTask(t, store.Merging, true)
	daemon := startReviewDaemon(t, fx)

	waitFile(t, fx.mergeEntered, reviewWaitLimit)
	if err := daemon.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-daemon.done:
		if daemon.err == nil {
			t.Fatal("SIGKILLed daemon reported a clean exit")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SIGKILLed daemon did not exit")
	}
	// Observe the orphaned mock remote write finish before restarting and
	// removing its fixture directory. The prior daemon could not record it.
	writeFile(t, fx.mergeRelease, "")
	waitFile(t, fx.mergedFlag, reviewWaitLimit)

	next := startReviewDaemon(t, fx)
	awaitTaskState(t, fx, seed.ID, store.Reconcile)
	next.signal(t, syscall.SIGTERM)
	next.waitExit(t, 30*time.Second)

	db := openStoreOffline(t, fx)
	final := taskByID(t, db, seed.ID)
	if final.State != store.Reconcile || final.PendingEffect != "merge:"+fx.candidate {
		t.Fatalf("crashed merge = %+v, want reconcile with pending_effect merge:<sha>", final)
	}
	if !strings.Contains(final.ReconcileReason, "merging") ||
		!strings.Contains(final.ReconcileReason, "durable operation was still pending") {
		t.Fatalf("reconcile reason lost phase or cause: %s", final.ReconcileReason)
	}
	for _, command := range []string{"resume", "resolve_unmerged", "/resolve-unmerged", "approve_merge", "retry_review"} {
		if strings.Contains(final.ReconcileReason, command) {
			t.Fatalf("persisted reconcile reason contains command %q: %s", command, final.ReconcileReason)
		}
	}
	attention, err := db.OpenAttention(t.Context(), seed.ID)
	if err != nil || attention.Kind != "reconcile_required" || attention.Prompt != final.ReconcileReason {
		t.Fatalf("reconcile attention = %+v (%v)", attention, err)
	}
	calls, err := os.ReadFile(fx.ghLog)
	if err != nil || bytes.Count(calls, []byte("pulls/17/merge")) != 1 {
		t.Fatalf("unexpected retries of the uncertain merge: %v\n%s", err, calls)
	}
}
