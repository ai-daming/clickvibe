package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/api"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/worker"
)

const fixtureRepo = "fixture/dynamic"
const fixtureBranch = "clickvibe/issue-1"

type deliveryHost struct {
	origin            string
	pr                merge.PullRequest
	checksPendingPoll int
	created           int
	merged            int
}

func (h *deliveryHost) GetIssue(_ context.Context, repo config.Repo, _ string) (discovery.Issue, error) {
	return discovery.Issue{Repo: repo.Repo, Number: 1, Title: "Update two files", State: "open"}, nil
}

func (h *deliveryHost) GetPR(ctx context.Context, repo config.Repo, _ int) (merge.PullRequest, error) {
	sha, exists, err := h.GetBranchSHA(ctx, repo, fixtureBranch)
	if err != nil || !exists {
		return merge.PullRequest{}, errors.Join(errors.New("no candidate branch"), err)
	}
	pr := h.pr
	pr.HeadSHA = sha
	if h.checksPendingPoll > 0 {
		h.checksPendingPoll--
		pr.MergeStatus, pr.ChecksGreen, pr.ChecksPending = "UNSTABLE", false, true
		pr.Checks = []merge.CheckEvidence{{Name: "daemon", Status: "IN_PROGRESS"}}
	}
	return pr, nil
}

func (h *deliveryHost) FindPR(ctx context.Context, repo config.Repo, _ string) (merge.PullRequest, bool, error) {
	if h.pr.Number == 0 {
		return merge.PullRequest{}, false, nil
	}
	pr, err := h.GetPR(ctx, repo, h.pr.Number)
	return pr, err == nil, err
}

func (h *deliveryHost) CreatePR(ctx context.Context, repo config.Repo, branch, _, _ string) (merge.PullRequest, error) {
	h.created++
	h.pr.Number, h.pr.BaseBranch, h.pr.HeadBranch = 17, repo.BaseBranch, branch
	h.pr.URL, h.pr.State, h.pr.ChecksGreen = "https://example.test/pull/17", "open", true
	h.pr.Mergeable, h.pr.MergeStatus = "MERGEABLE", "CLEAN"
	h.pr.Checks = []merge.CheckEvidence{{Name: "daemon", Status: "COMPLETED", Conclusion: "SUCCESS"}}
	return h.GetPR(ctx, repo, 17)
}

func (h *deliveryHost) GetBranchSHA(ctx context.Context, _ config.Repo, branch string) (string, bool, error) {
	out, err := deliveryGit(ctx, h.origin, "rev-parse", "refs/heads/"+branch)
	if _, ok := err.(*exec.ExitError); ok {
		return "", false, nil
	}
	return out, err == nil, err
}

func (h *deliveryHost) MergePR(ctx context.Context, repo config.Repo, number int, expectedSHA string) error {
	got, err := h.GetPR(ctx, repo, number)
	if err != nil || got.HeadSHA != expectedSHA || got.State != "open" {
		return errors.Join(errors.New("merge candidate was not pinned"), err)
	}
	h.merged++
	h.pr.State = "merged"
	return nil
}

func deliveryGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

type deliveryAgent struct {
	root    string
	binary  string
	started int
	mu      sync.Mutex
	gate    chan struct{}
}

func (a *deliveryAgent) Run(ctx context.Context, req runner.AgentRequest, hooks runner.Hooks) (runner.Result, error) {
	if req.Role.Model == "fixture-reviewer" {
		sha, err := deliveryGit(ctx, req.WorkDir, "rev-parse", "HEAD")
		if err != nil || !req.ReadOnly || req.Resume {
			return runner.Result{}, errors.New("review must be a separate read-only fresh run")
		}
		if !strings.Contains(req.Prompt, "Frozen head SHA: "+sha) ||
			!strings.Contains(req.Prompt, "mergeStateStatus=CLEAN") ||
			!strings.Contains(req.Prompt, `"name":"daemon"`) ||
			!strings.Contains(req.Prompt, `"conclusion":"SUCCESS"`) ||
			!strings.Contains(req.Prompt, `"role":"worker","model":"fixture-worker","status":"done"`) {
			return runner.Result{}, errors.New("reviewer did not receive live green CI and completed Worker evidence for the candidate")
		}
		return runner.Result{Text: fmt.Sprintf(`{"passed":true,"baseline":%q,"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"Reviewed"}`, sha),
			Usage: runner.Usage{In: 5, Out: 2}}, nil
	}
	if req.Role.Model == "fixture-lead" {
		const id = "ed459600-2210-4660-bbe6-00b51ed43392"
		if hooks.Session != nil {
			if err := hooks.Session(id); err != nil {
				return runner.Result{}, err
			}
		}
		if req.Resume {
			if req.SessionID != id || !strings.Contains(req.Prompt, "Please refine the copy") {
				return runner.Result{}, errors.New("manual feedback did not resume the original Lead with steering")
			}
			job := filepath.Join(a.root, "rework.md")
			if err := os.WriteFile(job, []byte("refine fixture a.txt"), 0600); err != nil {
				return runner.Result{}, err
			}
			var result worker.Result
			if err := a.workerCLI(ctx, req, false, &result, "run", "--label", "refine", "--task-file", job, "--files", "a.txt"); err != nil {
				return runner.Result{}, err
			}
			if result.Status != "done" {
				return runner.Result{}, fmt.Errorf("rework failed: %s", result.Summary)
			}
		} else if err := a.parallelWorkers(ctx, req); err != nil {
			return runner.Result{}, err
		}
		return runner.Result{Text: `{"status":"ready","summary":"Checks completed"}`,
			SessionID: id, Usage: runner.Usage{In: 10, Out: 4}}, nil
	}
	if strings.Contains(req.Prompt, "parallel fixture") && !req.Resume {
		a.mu.Lock()
		a.started++
		if a.started == 2 {
			close(a.gate)
		}
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return runner.Result{}, ctx.Err()
		case <-a.gate:
		}
	}
	file, content := "a.txt", "new a\n"
	switch {
	case strings.Contains(req.Prompt, "refine fixture"):
		content = "refined a\n"
	case req.Resume:
		file, content = "b.txt", "repaired b\n"
		data, err := os.ReadFile(filepath.Join(req.WorkDir, file))
		if err != nil || string(data) != "partial b\n" {
			return runner.Result{}, errors.New("Worker resume did not retain the failed workspace")
		}
	case strings.Contains(req.Prompt, "b.txt"):
		file, content = "b.txt", "partial b\n"
	}
	if err := os.WriteFile(filepath.Join(req.WorkDir, file), []byte(content), 0600); err != nil {
		return runner.Result{}, err
	}
	if content == "partial b\n" {
		if err := hooks.Trace(runlog.Entry{Type: "stderr", Detail: "fixture assertion failed"}); err != nil {
			return runner.Result{}, err
		}
		return runner.Result{SessionID: req.SessionID, Usage: runner.Usage{In: 7, Out: 3}}, errors.New("fixture tool error")
	}
	return runner.Result{SessionID: req.SessionID, Text: "Files updated", Usage: runner.Usage{In: 7, Out: 3}}, nil
}

func (a *deliveryAgent) workerCLI(ctx context.Context, req runner.AgentRequest, explicit bool, into any, args ...string) error {
	path := filepath.Join(strings.Split(req.Env["PATH"], string(os.PathListSeparator))[0], "cv-worker")
	if explicit {
		path = a.binary
		args = append([]string{"worker"}, args...)
	}
	if os.Getenv("CLICKVIBE_TEST_CODEX_SANDBOX") == "1" {
		root := req.Env["CLICKVIBE_WORKER_ROOT"]
		if root == "" {
			return errors.New("Lead has no task worker root")
		}
		args = append([]string{"sandbox", "-c", `sandbox_mode="workspace-write"`,
			"-c", "sandbox_workspace_write.network_access=false",
			"-c", fmt.Sprintf("sandbox_workspace_write.writable_roots=[%q]", root), "--", path}, args...)
		path = "codex"
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = req.WorkDir
	cmd.Env = append([]string(nil), os.Environ()...)
	for key, value := range req.Env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("%v: %w: %s", args, err, exit.Stderr)
		}
		return err
	}
	if raw, ok := into.(*string); ok {
		*raw = string(out)
		return nil
	}
	return json.Unmarshal(out, into)
}

func (a *deliveryAgent) parallelWorkers(ctx context.Context, req runner.AgentRequest) error {
	var ids []string
	for _, file := range []string{"a.txt", "b.txt"} {
		job := filepath.Join(a.root, file+".md")
		if err := os.WriteFile(job, []byte("parallel fixture "+file), 0600); err != nil {
			return err
		}
		var started worker.Result
		if err := a.workerCLI(ctx, req, false, &started, "start", "--label", file, "--task-file", job, "--files", file); err != nil {
			return err
		}
		ids = append(ids, strconv.FormatInt(started.RunID, 10))
	}
	var results []worker.Result
	if err := a.workerCLI(ctx, req, false, &results, append([]string{"wait"}, ids...)...); err != nil {
		return err
	}
	if len(results) != 2 || results[0].Status != "done" || results[1].Status != "failed" {
		return fmt.Errorf("unexpected parallel worker results: %+v", results)
	}
	var logs string
	if err := a.workerCLI(ctx, req, true, &logs, "logs", ids[1], "--tail", "20"); err != nil {
		return err
	}
	if !strings.Contains(logs, "fixture assertion failed") {
		return fmt.Errorf("failure is missing from worker log: %s", logs)
	}
	var repaired worker.Result
	if err := a.workerCLI(ctx, req, false, &repaired, "resume", "--session", results[1].SessionID, "--prompt", "repair b.txt"); err != nil {
		return err
	}
	if repaired.Status != "done" {
		return fmt.Errorf("resume failed: %s", repaired.Summary)
	}
	return nil
}

func TestLeadUsesRealWorkerCLIAndReturnsToSameCandidateAfterFeedback(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the daemon command and uses local Git processes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	root := t.TempDir()
	native := filepath.Join(root, "clickvibe-daemon")
	build := exec.CommandContext(ctx, "go", "build", "-o", native, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v\n%s", err, output)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		result, err := deliveryGit(ctx, dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, result)
		}
		return result
	}
	source, origin := filepath.Join(root, "seed"), filepath.Join(root, "origin.git")
	git(root, "init", "-b", "main", source)
	for _, file := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(source, file), []byte("original\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(source, "add", ".")
	git(source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", "initial")
	git(root, "clone", "--bare", source, origin)
	gitConfig := fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/%s.git\n", origin, fixtureRepo)
	if err := os.WriteFile(filepath.Join(root, ".gitconfig"), []byte(gitConfig), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := config.Repo{Repo: fixtureRepo, BaseBranch: "main", MergePolicy: "manual", MaxWorkersPerTask: 2,
		MaxLeadResumes: 5, MaxReviewRounds: 3, MaxWorkerCallsPerTask: 15, MaxTaskDurationMinutes: 45,
		Roles: config.Roles{Lead: config.Role{Backend: "codex", Model: "fixture-lead"},
			Worker: config.Role{Backend: "pi", Model: "fixture-worker"}, Reviewer: config.Role{Backend: "codex", Model: "fixture-reviewer"}}}
	resolve := func(context.Context, string) (config.Repo, error) { return repo, nil }
	worktrees := &runner.Worktrees{Root: filepath.Join(root, "work"), Env: func(config.Repo) []string {
		return append(os.Environ(), "HOME="+root)
	}}
	agents := &deliveryAgent{root: root, binary: native, gate: make(chan struct{})}
	logRoot := filepath.Join(root, "logs")
	control, err := worker.Listen(ctx, worker.Options{Store: db, LogRoot: logRoot,
		Agent: agents, Worktrees: worktrees, ResolveRepo: resolve, Executable: native})
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	host := &deliveryHost{origin: origin, pr: merge.PullRequest{BaseSHA: git(origin, "rev-parse", "main")}, checksPendingPoll: 2}
	engine := &runner.Engine{Store: db, Agent: agents, Worktrees: worktrees, GitHub: host, Guard: merge.New(host),
		SkillsDir: "../../../../skills", LogRoot: logRoot, ResolveRepo: resolve, LeadEnvironment: control.LeadEnvironment,
		CIPollInterval: 5 * time.Millisecond}
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{IssueKey: repo.Repo + "#1", Repo: repo.Repo,
		IssueNumber: 1, Title: "Update two files", State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	dispatch := func() store.Task {
		t.Helper()
		task, ok, err := db.Claim(ctx, 1, []store.RepoLimit{{Repo: fixtureRepo, Limit: 1}})
		if err != nil || !ok {
			t.Fatalf("claim: %v %t", err, ok)
		}
		if err := engine.Run(ctx, task); err != nil {
			t.Fatal(err)
		}
		task, err = db.Task(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	handler := api.New(api.Options{Store: db, Token: "fixture", LogRoot: logRoot,
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, payload []byte) (store.Task, error) {
			return hitl.Apply(ctx, tx, id, action, "control_api", payload)
		},
		Stats: func(ctx context.Context, window time.Duration) (any, error) {
			return db.Statistics(ctx, time.Now().Add(-window))
		}})
	request := func(method, path, body string) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer fixture")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body)
		}
		return response.Body.String()
	}
	first := dispatch()
	if first.State != store.ReadyToMerge || first.ReviewedSHA == "" {
		t.Fatalf("candidate did not reach manual approval: %+v", first)
	}
	route := "/api/v1/tasks/" + first.ID
	request("POST", route+"/reply", `{"text":"Please refine the copy"}`)
	second := dispatch()
	if second.State != store.ReadyToMerge || second.ReviewedSHA == first.ReviewedSHA || second.PRNumber != first.PRNumber {
		t.Fatalf("feedback did not create a new reviewed head on the same PR: %+v", second)
	}
	request("POST", route+"/actions/approve_merge", "{}")
	final := dispatch()
	if final.State != store.Merged || host.created != 1 || host.merged != 1 || git(origin, "show", fixtureBranch+":a.txt") != "refined a" ||
		git(origin, "show", fixtureBranch+":b.txt") != "repaired b" {
		t.Fatalf("wrong delivery outcome: %+v, created=%d, merged=%d", final, host.created, host.merged)
	}
	runs, err := db.Runs(ctx, final.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var failed store.Run
	for _, run := range runs {
		if run.Role == "worker" {
			if run.ParentRunID == nil {
				t.Fatalf("worker run has no parent: %+v", run)
			}
			if run.Status == "failed" {
				failed = run
			}
		}
	}
	if failed.ID == 0 {
		t.Fatal("worker failure does not appear in Run Tree")
	}
	logRoute := fmt.Sprintf("%s/runs/%d/logs", route, failed.ID)
	if logs := request("GET", logRoute+"?offset=0&limit=20", ""); !strings.Contains(logs, "fixture assertion failed") {
		t.Fatalf("HTTP log replay did not match the CLI: %s", logs)
	}
	if prompt := request("GET", logRoute+"?prompt=true", ""); !strings.Contains(prompt, "parallel fixture b.txt") {
		t.Fatalf("HTTP did not return the worker task prompt: %s", prompt)
	}
	if detail := request("GET", route, ""); !strings.Contains(detail, `"run_tree"`) || !strings.Contains(detail, `"role":"worker"`) {
		t.Fatalf("task detail omitted the Run Tree: %s", detail)
	}
	var report struct {
		Stats store.Statistics `json:"stats"`
	}
	if err := json.Unmarshal([]byte(request("GET", "/api/v1/stats?range=7d", "")), &report); err != nil {
		t.Fatal(err)
	}
	var usage []string
	for _, row := range report.Stats.Usage {
		usage = append(usage, fmt.Sprintf("%s/%s: %d in, %d out", row.Role, row.Model, row.TokensIn, row.TokensOut))
	}
	if got := strings.Join(usage, "; "); got != "lead/fixture-lead: 20 in, 8 out; reviewer/fixture-reviewer: 10 in, 4 out; worker/fixture-worker: 28 in, 12 out" {
		t.Fatalf("usage does not match Lead, Reviewer, and all four Worker runs: %s", got)
	}

	server := httptest.NewServer(handler)
	defer server.Close()
	streamCtx, stopStream := context.WithTimeout(ctx, 5*time.Second)
	defer stopStream()
	stream, err := http.NewRequestWithContext(streamCtx, "GET", server.URL+"/api/v1/events/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	stream.Header.Set("Authorization", "Bearer fixture")
	response, err := server.Client().Do(stream)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("event stream: %s %s", response.Status, response.Header.Get("Content-Type"))
	}
	var lifecycle []string
	var event string
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		if name, ok := strings.CutPrefix(scanner.Text(), "event: "); ok {
			event = name
			continue
		}
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok || !strings.HasPrefix(event, "run.") {
			continue
		}
		var payload struct {
			RunID   int64  `json:"run_id"`
			LogType string `json:"type"`
		}
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.RunID != failed.ID {
			continue
		}
		lifecycle = append(lifecycle, strings.TrimSpace(event+" "+payload.LogType))
		if event == "run.finished" {
			break
		}
	}
	if got := strings.Join(lifecycle, ", "); got != "run.started, run.progress stderr, run.finished" {
		t.Fatalf("failed Worker event stream does not match the log lifecycle: %s (read error: %v)", got, scanner.Err())
	}
}
