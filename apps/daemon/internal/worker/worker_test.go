package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/budget"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type fakeAgent func(context.Context, runner.AgentRequest, runner.Hooks) (runner.Result, error)

func (f fakeAgent) Run(ctx context.Context, req runner.AgentRequest, hooks runner.Hooks) (runner.Result, error) {
	return f(ctx, req, hooks)
}

type fixture struct {
	ctx     context.Context
	db      *store.Store
	repo    config.Repo
	task    store.Task
	lead    store.Run
	wt      runner.Workspace
	manager *Manager
	logRoot string
}

func setup(t *testing.T, calls int, agent fakeAgent) fixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	root := t.TempDir()
	seed, origin := filepath.Join(root, "seed"), filepath.Join(root, "origin.git")
	gitCommand(t, root, "init", "-b", "main", seed)
	write(t, filepath.Join(seed, "seed.txt"), "seed")
	gitCommand(t, seed, "add", ".")
	gitCommand(t, seed, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", "seed")
	gitCommand(t, root, "clone", "--bare", seed, origin)
	write(t, filepath.Join(root, ".gitconfig"), fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/test/worker.git\n", origin))
	trees := &runner.Worktrees{
		Root: filepath.Join(root, "work"),
		Env:  func(config.Repo) []string { return append(os.Environ(), "HOME="+root) },
	}
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 500)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := config.Repo{Repo: "test/worker", BaseBranch: "main", MaxWorkersPerTask: 2,
		MaxWorkerCallsPerTask: calls, Roles: config.Roles{Worker: config.Role{Backend: "pi", Model: "mock"}}}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{
		{Repo: repo.Repo, IssueKey: repo.Repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []store.RepoLimit{{Repo: repo.Repo, Limit: 1}})
	if !ok || err != nil {
		t.Fatalf("claim: %v", err)
	}
	wt, err := trees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		t.Fatal(err)
	}
	lead, err := db.StartRun(ctx, store.Run{TaskID: task.ID, Role: "lead"})
	if err != nil {
		t.Fatal(err)
	}
	logRoot := filepath.Join(root, "logs")
	m, err := Listen(ctx, Options{Store: db, Worktrees: trees, Agent: agent, LogRoot: logRoot})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return fixture{ctx: ctx, db: db, repo: repo, task: task, lead: lead, wt: wt, manager: m, logRoot: logRoot}
}

func (f fixture) register(t *testing.T, ctx context.Context) (map[string]string, func() error) {
	t.Helper()
	env, cleanup, err := f.manager.LeadEnvironment(ctx, f.task, f.repo, f.wt, f.lead)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cleanup() })
	return env, cleanup
}

func TestLeadWorkerRootSurvivesDaemonRestart(t *testing.T) {
	f := setup(t, 15, func(context.Context, runner.AgentRequest, runner.Hooks) (runner.Result, error) {
		return runner.Result{}, errors.New("fixture does not start a worker")
	})
	first, closeFirst := f.register(t, f.ctx)
	if err := errors.Join(closeFirst(), f.manager.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first[envEndpoint]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first lease should be removed: %v", err)
	}
	restarted, err := Listen(f.ctx, f.manager.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	f.manager = restarted
	second, _ := f.register(t, f.ctx)
	if first["CLICKVIBE_WORKER_ROOT"] != second["CLICKVIBE_WORKER_ROOT"] ||
		filepath.Dir(first[envEndpoint]) != filepath.Dir(second[envEndpoint]) || first[envEndpoint] == second[envEndpoint] {
		t.Fatal("the resumed Lead must retain the writable root while receiving a new mailbox")
	}
}

func TestWorkerCLIParallelFailureLogsAndResume(t *testing.T) {
	started := make(chan struct{}, 2)
	unblock := make(chan struct{})
	f := setup(t, 15, func(ctx context.Context, req runner.AgentRequest, hooks runner.Hooks) (runner.Result, error) {
		switch {
		case strings.HasPrefix(req.Prompt, "A first attempt"):
			if err := os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("unfinished"), 0o600); err != nil {
				return runner.Result{}, err
			}
			if err := hooks.Trace(runlog.Entry{Type: "message", Detail: "A retained failure evidence"}); err != nil {
				return runner.Result{}, err
			}
			for range 2000 {
				if err := hooks.Trace(runlog.Entry{Type: "message", Action: "message_update",
					Detail: json.RawMessage(`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"REASONING_NOISE"}}`)}); err != nil {
					return runner.Result{}, err
				}
			}
			if err := hooks.Trace(runlog.Entry{Type: "bash", Detail: json.RawMessage(
				`{"type":"tool_execution_start","toolName":"bash","toolCallId":"test-a","args":{"command":"npm run build"}}`)}); err != nil {
				return runner.Result{}, err
			}
			if err := hooks.Trace(runlog.Entry{Type: "bash", Detail: json.RawMessage(
				`{"type":"tool_execution_end","toolName":"bash","toolCallId":"test-a","isError":false,"result":{"content":[{"text":"build passed"}]}}`)}); err != nil {
				return runner.Result{}, err
			}
			if err := hooks.Trace(runlog.Entry{Type: "bash", Detail: json.RawMessage(
				`{"type":"tool_execution_start","toolName":"bash","toolCallId":"failed-a","args":{"command":"npm test"}}`)}); err != nil {
				return runner.Result{}, err
			}
			if err := hooks.Trace(runlog.Entry{Type: "bash", Detail: map[string]any{
				"type": "tool_execution_end", "toolCallId": "failed-a", "toolName": "bash", "isError": true,
				"result": map[string]any{"content": []map[string]string{{"text": "A compile error " + strings.Repeat("太长的输出", 60000)}}},
			}}); err != nil {
				return runner.Result{}, err
			}
			started <- struct{}{}
			select {
			case <-unblock:
				return runner.Result{}, errors.New("fixture failed")
			case <-ctx.Done():
				return runner.Result{}, ctx.Err()
			}
		case strings.HasPrefix(req.Prompt, "B independent attempt"):
			if err := hooks.Trace(runlog.Entry{Type: "stderr", Detail: "other worker evidence"}); err != nil {
				return runner.Result{}, err
			}
			started <- struct{}{}
			select {
			case <-unblock:
			case <-ctx.Done():
				return runner.Result{}, ctx.Err()
			}
			return runner.Result{Text: "finished B"}, os.WriteFile(filepath.Join(req.WorkDir, "b.txt"), []byte("B"), 0o600)
		case strings.HasPrefix(req.Prompt, "fix A"):
			data, err := os.ReadFile(filepath.Join(req.WorkDir, "a.txt"))
			if err != nil || string(data) != "unfinished" || !req.Resume {
				return runner.Result{}, fmt.Errorf("resume lost failed workspace or model session")
			}
			if !strings.Contains(req.Prompt, "preserve fixture data") {
				return runner.Result{}, errors.New("resume missed current steering")
			}
			return runner.Result{Text: "fixed A"}, os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("fixed"), 0o600)
		default:
			return runner.Result{}, errors.New("unexpected assignment")
		}
	})
	env, cleanup := f.register(t, f.ctx)
	t.Setenv(envEndpoint, env[envEndpoint])
	t.Setenv(envToken, env[envToken])
	prompts := t.TempDir()
	for k, content := range map[string]string{"a": "A first attempt", "b": "B independent attempt"} {
		write(t, filepath.Join(prompts, k), content)
	}
	runCLI := func(args ...string) string {
		t.Helper()
		var stdout bytes.Buffer
		if err := CLI(f.ctx, args, &stdout); err != nil {
			t.Fatal(err)
		}
		return stdout.String()
	}
	decode := func(raw string) Result {
		t.Helper()
		var decoded Result
		if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	a := decode(runCLI("start", "--label", "A", "--task-file", filepath.Join(prompts, "a"), "--files", "a.txt"))
	var discarded bytes.Buffer
	err := CLI(f.ctx, []string{"start", "--label", "overlap", "--task-file", filepath.Join(prompts, "a"), "--files", "a.txt"}, &discarded)
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("overlapping worker was accepted: %v", err)
	}
	b := decode(runCLI("start", "--label", "B", "--task-file", filepath.Join(prompts, "b"), "--files", "b.txt"))
	for range 2 {
		select {
		case <-started:
		case <-f.ctx.Done():
			t.Fatal("both disjoint workers did not run concurrently")
		}
	}
	close(unblock)
	var results []Result
	if err := json.Unmarshal([]byte(runCLI("wait", fmt.Sprint(a.RunID), fmt.Sprint(b.RunID))), &results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].Status != "failed" || results[1].Status != "done" {
		t.Fatalf("unexpected initial work results: %+v", results)
	}
	if results[0].Summary != "fixture failed" || results[0].LogPath == "" || len(results[0].ChangedFiles) != 1 ||
		len(runCLI("status", fmt.Sprint(a.RunID))) > 2048 {
		t.Fatalf("wait/status lost the short receipt: %+v", results[0])
	}
	if _, err := os.Stat(filepath.Join(f.wt.Dir, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed changes leaked into Lead worktree: %v", err)
	}
	if got := runCLI("logs", fmt.Sprint(a.RunID), "--tail", "3"); !strings.Contains(got, "A compile error") ||
		!strings.Contains(got, "build passed") || !strings.Contains(got, "fixture failed") ||
		!strings.Contains(got, "omitted") || strings.Contains(got, "REASONING_NOISE") || len(got) > runlog.WorkerOutputBytes {
		t.Fatalf("default logs lost bounded failure or verification evidence: %.200s", got)
	}
	if got := runCLI("logs", fmt.Sprint(a.RunID), "--type", "tool_error"); !strings.Contains(got, "A compile error") ||
		strings.Contains(got, "build passed") || strings.Contains(got, "other worker evidence") || len(got) > runlog.WorkerOutputBytes {
		t.Fatalf("filtered logs leaked other records: %.200s", got)
	}
	if got := runCLI("logs", fmt.Sprint(a.RunID), "--type", "verification"); !strings.Contains(got, "build passed") ||
		!strings.Contains(got, "A compile error") || strings.Contains(got, "fixture failed") {
		t.Fatalf("verification filter lost the failed check: %.200s", got)
	}
	if got := runCLI("logs", fmt.Sprint(a.RunID), "--type", "message"); !strings.Contains(got, "A retained failure evidence") {
		t.Fatal("explicit message filter lost the selected record")
	}
	if got := runCLI("logs", fmt.Sprint(a.RunID), "--raw"); !strings.Contains(got, "REASONING_NOISE") ||
		!strings.Contains(got, "--raw --offset") || len(got) > runlog.WorkerOutputBytes {
		t.Fatalf("raw log paging failed: %.200s", got)
	}
	if _, err := f.db.UpdateTask(f.ctx, f.task.ID, store.Running, func(task *store.Task) error {
		task.Steering = append(task.Steering, "preserve fixture data")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	resumed := decode(runCLI("resume", "--session", a.SessionID, "--prompt", "fix A"))
	if resumed.Status != "done" || resumed.SessionID != a.SessionID || resumed.RunID == a.RunID {
		t.Fatalf("unexpected resume result: %+v", resumed)
	}
	run, err := f.db.Run(f.ctx, f.task.ID, resumed.RunID)
	if err != nil || run.ResumedFrom == nil || *run.ResumedFrom != a.RunID || run.ParentRunID == nil ||
		*run.ParentRunID != f.lead.ID || run.Attempt != 2 {
		t.Fatalf("missing worker ancestry: %+v, %v", run, err)
	}
	for name, want := range map[string]string{"a.txt": "fixed", "b.txt": "B"} {
		got, err := os.ReadFile(filepath.Join(f.wt.Dir, name))
		if err != nil || string(got) != want {
			t.Fatalf("Lead worktree missing %s: %q %v", name, got, err)
		}
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.dispatch(f.ctx, env[envToken], Request{Op: "status", IDs: []int64{a.RunID}}); !errors.Is(err, errUnauthorized) {
		t.Fatalf("completed Lead's context was not revoked: %v", err)
	}
}

func TestWorkerBudgetConcurrentAdmissionStopsActiveWorker(t *testing.T) {
	f := setup(t, 1, func(ctx context.Context, _ runner.AgentRequest, _ runner.Hooks) (runner.Result, error) {
		<-ctx.Done()
		return runner.Result{}, ctx.Err()
	})
	taskCtx, cancel := budget.Start(f.ctx, time.Minute)
	t.Cleanup(cancel)
	env, cleanup := f.register(t, taskCtx)
	type outcome struct {
		resp Response
		err  error
	}
	outputs := make(chan outcome, 2)
	var wg sync.WaitGroup
	for _, file := range []string{"a.txt", "b.txt"} {
		wg.Go(func() {
			resp, err := f.manager.dispatch(f.ctx, env[envToken], Request{Op: "start", Label: file, Files: []string{file}, Prompt: "block"})
			outputs <- outcome{resp, err}
		})
	}
	wg.Wait()
	close(outputs)
	var accepted, rejected int
	for got := range outputs {
		if got.err != nil {
			t.Fatal(got.err)
		}
		switch {
		case len(got.resp.Results) == 1:
			accepted++
		case strings.Contains(got.resp.Error, budget.ErrWorkerCalls.Error()):
			rejected++
		default:
			t.Fatalf("unexpected submission: %+v", got.resp)
		}
	}
	if accepted != 1 || rejected != 1 || !errors.Is(budget.Exceeded(taskCtx), budget.ErrWorkerCalls) {
		t.Fatalf("admission did not stop at the quota: accepted=%d rejected=%d cause=%v", accepted, rejected, budget.Exceeded(taskCtx))
	}
	_ = cleanup()
	runs, err := f.db.Runs(f.ctx, f.task.ID, false)
	if err != nil || len(runs) != 2 || runs[1].Status != "stopped" {
		t.Fatalf("quota trip did not finish the existing worker: %+v %v", runs, err)
	}
}

func TestWorkerRunStopAndFileBoundary(t *testing.T) {
	started := make(chan struct{})
	f := setup(t, 15, func(ctx context.Context, req runner.AgentRequest, _ runner.Hooks) (runner.Result, error) {
		if strings.HasPrefix(req.Prompt, "unauthorized edit") {
			return runner.Result{Text: "incorrectly changed an off-target file"},
				os.WriteFile(filepath.Join(req.WorkDir, "private.txt"), []byte("not assigned"), 0o600)
		}
		close(started)
		<-ctx.Done()
		return runner.Result{}, ctx.Err()
	})
	env, cleanup := f.register(t, f.ctx)
	dispatch := func(req Request) Result {
		t.Helper()
		resp, err := f.manager.dispatch(f.ctx, env[envToken], req)
		if err != nil || resp.Error != "" || len(resp.Results) != 1 {
			t.Fatalf("unexpected %s reply: %+v, %v", req.Op, resp, err)
		}
		return resp.Results[0]
	}
	bad := dispatch(Request{Op: "run", Label: "constrained", Prompt: "unauthorized edit", Files: []string{"allowed.txt"}})
	if bad.Status != "failed" || len(bad.ChangedFiles) != 1 || bad.ChangedFiles[0] != "private.txt" {
		t.Fatalf("out-of-scope edits must fail and remain visible in worker evidence: %+v", bad)
	}
	if _, err := os.Stat(filepath.Join(f.wt.Dir, "private.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("out-of-scope file reached the parent: %v", err)
	}
	queued := dispatch(Request{Op: "start", Label: "stop me", Prompt: "blocking job"})
	select {
	case <-started:
	case <-f.ctx.Done():
		t.Fatal("background worker did not start")
	}
	if current := dispatch(Request{Op: "status", IDs: []int64{queued.RunID}}); !active(current.Status) {
		t.Fatalf("active worker was not observable: %+v", current)
	}
	if stopped := dispatch(Request{Op: "stop", IDs: []int64{queued.RunID}}); stopped.Status != "stopped" {
		t.Fatalf("stop did not await worker exit: %+v", stopped)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func gitCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, data)
	}
}
