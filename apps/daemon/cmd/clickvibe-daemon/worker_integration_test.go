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
	issueClosed       bool
	branchDeletes     int
}

func (h *deliveryHost) GetIssue(_ context.Context, repo config.Repo, _ string) (discovery.Issue, error) {
	state := "open"
	if h.issueClosed {
		state = "closed"
	}
	return discovery.Issue{Repo: repo.Repo, Number: 1, Title: "Update two files", State: state}, nil
}

func (h *deliveryHost) CloseIssue(_ context.Context, repo config.Repo, number int) error {
	if repo.Repo != fixtureRepo || number != 1 || h.merged != 1 || h.issueClosed {
		return errors.New("unexpected source issue closure")
	}
	h.issueClosed = true
	return nil
}

func (h *deliveryHost) DeleteBranch(_ context.Context, repo config.Repo, branch string) error {
	if repo.Repo != fixtureRepo || branch != fixtureBranch || !h.issueClosed {
		return errors.New("unexpected post-merge branch cleanup")
	}
	h.branchDeletes++
	return nil
}

func (h *deliveryHost) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.GetPR(ctx, repo, number)
}

func (h *deliveryHost) GetPR(ctx context.Context, repo config.Repo, _ int) (merge.PullRequest, error) {
	sha, exists, err := h.GetBranchSHA(ctx, repo, fixtureBranch)
	if err != nil || !exists {
		return merge.PullRequest{}, errors.Join(errors.New("no candidate branch"), err)
	}
	pr := h.pr
	pr.HeadSHA = sha
	pr.SameRepositoryHead = true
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

func (h *deliveryHost) CreatePR(ctx context.Context, repo config.Repo, branch, title, body string) (merge.PullRequest, error) {
	h.created++
	h.pr.Number, h.pr.BaseBranch, h.pr.HeadBranch = 17, repo.BaseBranch, branch
	h.pr.URL, h.pr.State, h.pr.ChecksGreen = "https://example.test/pull/17", "open", true
	h.pr.Title, h.pr.Body = title, body
	h.pr.Mergeable, h.pr.MergeStatus = "MERGEABLE", "CLEAN"
	h.pr.Checks = []merge.CheckEvidence{{Name: "daemon", Status: "COMPLETED", Conclusion: "SUCCESS"}}
	return h.GetPR(ctx, repo, 17)
}

func (h *deliveryHost) UpdatePRBody(_ context.Context, _ config.Repo, _ int, body string) error {
	h.pr.Body = body
	return nil
}

func (h *deliveryHost) GetBranchSHA(ctx context.Context, _ config.Repo, branch string) (string, bool, error) {
	out, err := deliveryGit(ctx, h.origin, "rev-parse", "refs/heads/"+branch)
	if _, ok := err.(*exec.ExitError); ok {
		return "", false, nil
	}
	return out, err == nil, err
}

// GetCommit serves the exact merged-commit evidence from the local origin:
// git rev-list --parents on the exact OID — the commit's identity plus Git's
// own ordered parent list, never a ref or a show-format projection.
func (h *deliveryHost) GetCommit(ctx context.Context, _ config.Repo, oid string) (merge.Commit, error) {
	if oid == "" {
		return merge.Commit{}, errors.New("a merged commit oid is required")
	}
	out, err := deliveryGit(ctx, h.origin, "rev-list", "--parents", "-n", "1", oid)
	if err != nil {
		return merge.Commit{}, fmt.Errorf("read merged commit: %w", err)
	}
	fields := strings.Fields(out)
	return merge.Commit{SHA: fields[0], Parents: fields[1:]}, nil
}

func (h *deliveryHost) MergePR(ctx context.Context, repo config.Repo, number int, expectedSHA string) error {
	got, err := h.GetPR(ctx, repo, number)
	if err != nil || got.HeadSHA != expectedSHA || got.State != "open" {
		return errors.Join(errors.New("merge candidate was not pinned"), err)
	}
	// Materialize GitHub's merge result on the local origin: a real
	// two-parent commit with the pre-merge base first, second the PR head.
	base := got.BaseSHA
	// This fixture never moves the base during review. Its merge must
	// include the entire reviewed candidate, including both Workers' edits.
	if _, err := deliveryGit(ctx, h.origin, "merge-base", "--is-ancestor", base, expectedSHA); err != nil {
		return errors.Join(errors.New("candidate does not descend from the fixture base"), err)
	}
	tree, err := deliveryGit(ctx, h.origin, "rev-parse", expectedSHA+"^{tree}")
	if err != nil {
		return errors.Join(errors.New("merge could not read the reviewed tree"), err)
	}
	oid, err := deliveryGit(ctx, h.origin, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
		"commit-tree", tree, "-p", base, "-p", expectedSHA, "-m", fmt.Sprintf("Merge PR #%d", number))
	if err != nil {
		return errors.Join(errors.New("merge could not create the merge commit"), err)
	}
	if _, err := deliveryGit(ctx, h.origin, "update-ref", "refs/heads/"+got.BaseBranch, oid, base); err != nil {
		return errors.Join(errors.New("merge could not advance the base branch"), err)
	}
	h.merged++
	h.pr.MergeCommitOID, h.pr.State = oid, "merged"
	return nil
}

func deliveryGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

type deliveryAgent struct {
	dispatched chan struct{}
	binary     string
	workers    map[string]string
	repaired   bool
	rework     bool
	reviews    int
}

func (a *deliveryAgent) Run(ctx context.Context, req runner.AgentRequest, _ runner.Hooks) (runner.Result, error) {
	if req.ReadOnly || req.Resume {
		return runner.Result{}, errors.New("review must be a fresh writable run")
	}
	sha, err := deliveryGit(ctx, req.WorkDir, "rev-parse", "HEAD")
	if err != nil {
		return runner.Result{}, err
	}
	branch, err := deliveryGit(ctx, req.WorkDir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || branch != "HEAD" {
		return runner.Result{}, fmt.Errorf("review requires a detached worktree, got %q (%v)", branch, err)
	}
	base := []string{
		"Frozen head SHA: " + sha,
		`"role":"worker","model":"fixture-worker","status":"done"`,
	}
	a.reviews++
	var evidence []string
	if a.reviews == 1 {
		// #380: the first review starts while required CI is still pending, so
		// its prompt must carry the pending premise and the UNSTABLE/IN_PROGRESS
		// snapshot, never the legacy green-CI premise.
		evidence = append(base,
			"mergeStateStatus=UNSTABLE", "requiredChecksGreen=false", "requiredChecksPending=true",
			`"name":"daemon","context":"","status":"IN_PROGRESS"`,
			"the daemon started this review while the hosted CI runs",
			"stays provisional until then")
		for _, banned := range []string{"mergeStateStatus=CLEAN", `"conclusion":"SUCCESS"`, "only after the required checks for"} {
			if strings.Contains(req.Prompt, banned) {
				return runner.Result{}, fmt.Errorf("initial reviewer saw consumed checks despite pending CI: %q", banned)
			}
		}
	} else {
		// After the pending checks were consumed, later reviews must only see
		// the exact green snapshot the daemon finalized against.
		evidence = append(base, "mergeStateStatus=CLEAN", `"name":"daemon"`, `"conclusion":"SUCCESS"`)
	}
	for _, item := range evidence {
		if !strings.Contains(req.Prompt, item) {
			return runner.Result{}, fmt.Errorf("reviewer missing evidence %q", item)
		}
	}
	receipts, err := filepath.Glob(filepath.Join(req.WorkDir, ".cv-review-decision-*.json"))
	if err != nil || len(receipts) != 1 {
		return runner.Result{}, fmt.Errorf("want a single reviewer receipt, got %d: %v", len(receipts), err)
	}
	if err := os.WriteFile(filepath.Join(req.WorkDir, "review.md"), []byte("Reviewed"), 0600); err != nil {
		return runner.Result{}, err
	}
	submit := exec.CommandContext(ctx, a.binary, "worker", "review", "approve", "--to", filepath.Base(receipts[0]), "--head", sha, "--message-file", "review.md", "--breaker", "NORMAL", "--scope-audit", "NOT_REQUIRED")
	submit.Dir = req.WorkDir
	if out, err := submit.CombinedOutput(); err != nil {
		return runner.Result{}, fmt.Errorf("review submission: %w: %s", err, out)
	}
	return runner.Result{Text: "Review completed.", Usage: runner.Usage{In: 5, Out: 2}}, nil
}

func (a *deliveryAgent) runLead(ctx context.Context, req runner.SessionConfig) (string, error) {
	if a.workers == nil {
		// Keep both Workers running until the Lead has actually dispatched both.
		defer close(a.dispatched)
	}
	if a.workers == nil || (strings.Contains(req.Prompt, "Please refine the copy") && !a.rework) {
		files := []string{"a.txt", "b.txt"}
		if a.workers != nil {
			if !req.Resume || req.SessionID != "fixture-lead-session" {
				return "", errors.New("manual feedback did not resume the original Lead")
			}
			a.rework = true
			files = []string{"a.txt"}
		}
		a.workers = make(map[string]string)
		for _, file := range files {
			brief := filepath.Join(req.Env["CLICKVIBE_WORKER_ROOT"], file+".md")
			action := "parallel fixture " + file
			if a.rework {
				action = "refine fixture " + file
			}
			if err := os.WriteFile(brief, []byte(action), 0600); err != nil {
				return "", err
			}
			var worker runner.WorkerStatus
			if err := a.workerCLI(ctx, req, false, &worker, "spawn", "--label", file, "--task-file", brief); err != nil {
				return "", err
			}
			if worker.State != "running" || worker.BaseSHA == "" || worker.LogPath == "" {
				return "", fmt.Errorf("worker spawn has no active identity: %+v", worker)
			}
			a.workers[worker.WorkerID] = file
		}
		return "Workers dispatched", nil
	}

	for id, file := range a.workers {
		var worker runner.WorkerStatus
		if err := a.workerCLI(ctx, req, false, &worker, "status", id); err != nil {
			return "", err
		}
		switch worker.State {
		case "running":
		case "idle":
			head, err := deliveryGit(ctx, worker.WorktreePath, "rev-parse", "HEAD")
			if err != nil || head == worker.BaseSHA {
				return "", fmt.Errorf("worker %q has no commit beyond its frozen base: %w", file, err)
			}
			if _, err := deliveryGit(ctx, req.WorkDir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "cherry-pick", head); err != nil {
				return "", err
			}
			if err := a.workerCLI(ctx, req, false, &worker, "close", id); err != nil {
				return "", err
			}
			if _, err := os.Stat(worker.WorktreePath); !os.IsNotExist(err) {
				return "", fmt.Errorf("closed worktree still present: %v", err)
			}
			delete(a.workers, id)
		case "failed":
			if file != "b.txt" || a.repaired {
				return "", fmt.Errorf("unexpected failure: %+v", worker)
			}
			var logs string
			if err := a.workerCLI(ctx, req, true, &logs, "logs", id, "--tail", "20"); err != nil {
				return "", err
			}
			if !strings.Contains(logs, "fixture assertion failed") {
				return "", fmt.Errorf("failure missing from worker log: %s", logs)
			}
			a.repaired = true
			if err := a.workerCLI(ctx, req, false, &worker, "send", id, "--message", "repair b.txt"); err != nil {
				return "", err
			}
			if worker.Delivery != "resumed" {
				return "", fmt.Errorf("failed worker was not resumed: %+v", worker)
			}
		default:
			return "", fmt.Errorf("unexpected worker state: %+v", worker)
		}
	}
	if len(a.workers) > 0 {
		return "Awaiting remaining events", nil
	}
	_, header, ok := strings.Cut(req.Prompt, "Current Lead turn ")
	var turn int64
	if _, err := fmt.Sscanf(header, "%d.", &turn); !ok || err != nil || turn <= 0 {
		return "", errors.New("no active Lead turn")
	}
	note := filepath.Join(req.Env["CLICKVIBE_WORKER_ROOT"], "done.md")
	if err := os.WriteFile(note, []byte("Checks completed"), 0600); err != nil {
		return "", err
	}
	var receipt struct {
		OK bool `json:"ok"`
	}
	if err := a.workerCLI(ctx, req, false, &receipt, "decide", "done", "--turn", fmt.Sprint(turn), "--message-file", note); err != nil {
		return "", err
	}
	if !receipt.OK {
		return "", errors.New("Lead decision not acknowledged")
	}
	return "Changes integrated and checks completed.", nil
}

const originalRoutes = "A pending\nshared 1\nshared 2\nshared 3\nshared 4\nB pending\n"

func deliverWorker(req runner.SessionConfig, trace func(runlog.Entry)) (string, error) {
	if strings.Contains(req.Prompt, "fixture") &&
		(strings.Contains(req.Prompt, "Assigned file boundaries:") ||
			strings.Count(req.Prompt, "Implement only this assignment") != 1) {
		return "", errors.New("Worker assignment instructions were missing or repeated")
	}
	file, content := "a.txt", "new a\n"
	switch {
	case strings.Contains(req.Prompt, "refine fixture"):
		content = "refined a\n"
	case strings.Contains(req.Prompt, "repair b.txt"):
		file, content = "b.txt", "repaired b\n"
		data, err := os.ReadFile(filepath.Join(req.WorkDir, file))
		if err != nil || string(data) != "partial b\n" {
			return "", errors.New("Worker send did not retain the failed workspace")
		}
	case strings.Contains(req.Prompt, "b.txt"):
		file, content = "b.txt", "partial b\n"
	}
	if strings.Contains(req.Prompt, "parallel fixture ") {
		// The same tracked file in both worktrees must start at the common base.
		route := filepath.Join(req.WorkDir, "routes.txt")
		data, err := os.ReadFile(route)
		if err != nil || string(data) != originalRoutes {
			return "", fmt.Errorf("worker %s saw unexpected shared base %q: %v", file, data, err)
		}
		label := strings.ToUpper(file[:1])
		if err := os.WriteFile(route, []byte(strings.Replace(originalRoutes, label+" pending", label+" ready", 1)), 0600); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(filepath.Join(req.WorkDir, file), []byte(content), 0600); err != nil {
		return "", err
	}
	if content == "partial b\n" {
		trace(runlog.Entry{Type: "stderr", Detail: "fixture assertion failed"})
		return "", errors.New("fixture tool error")
	}
	return "Files updated", nil
}

type fixtureDriver struct {
	agent   *deliveryAgent
	request runner.SessionConfig
	ctx     context.Context
	cancel  context.CancelFunc
	events  chan runner.SessionEvent
	mu      sync.Mutex
	wg      sync.WaitGroup
	running bool
	id      string
}

func (a *deliveryAgent) driver(config.Role) (runner.SessionDriver, error) {
	return &fixtureDriver{agent: a, events: make(chan runner.SessionEvent, 16)}, nil
}

func (d *fixtureDriver) Start(ctx context.Context, cfg runner.SessionConfig) error {
	d.ctx, d.cancel = context.WithCancel(context.WithoutCancel(ctx))
	d.request = cfg
	d.id = cfg.SessionID
	if d.id == "" {
		d.id = "fixture-worker-" + filepath.Base(cfg.WorkDir)
		if cfg.Role.Model == "fixture-lead" {
			d.id = "fixture-lead-session"
		}
	}
	return nil
}

func (d *fixtureDriver) Send(_ context.Context, message string, mode runner.SendMode) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running {
		return runner.ErrSteerUnsupported
	}
	d.running = true
	req := d.request
	req.Prompt = message
	d.wg.Go(func() {
		d.events <- runner.SessionEvent{Kind: runner.SessionTurnStarted, SessionID: d.id}
		var text string
		var err error
		usage := runner.Usage{In: 7, Out: 3}
		if req.Role.Model == "fixture-lead" {
			text, err = d.agent.runLead(d.ctx, req)
			usage = runner.Usage{In: 10, Out: 4}
		} else {
			select {
			case <-d.agent.dispatched:
			case <-d.ctx.Done():
				return
			}
			text, err = deliverWorker(req, func(entry runlog.Entry) {
				d.events <- runner.SessionEvent{Kind: runner.SessionActivity, Trace: entry}
			})
		}
		d.mu.Lock()
		d.running = false
		d.events <- runner.SessionEvent{Kind: runner.SessionTurnFinished, Text: text, Err: err, Usage: usage, SessionID: d.id}
		d.mu.Unlock()
	})
	return nil
}

func (d *fixtureDriver) Abort(context.Context) error        { return nil }
func (d *fixtureDriver) Events() <-chan runner.SessionEvent { return d.events }
func (d *fixtureDriver) SessionID() string                  { return d.id }
func (d *fixtureDriver) ProcessInfo() (int, string)         { return 0, "" }
func (d *fixtureDriver) Close() error {
	d.cancel()
	d.wg.Wait()
	close(d.events)
	return nil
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

func TestLeadUsesRealWorkerCLIAndReturnsToSameCandidateAfterFeedback(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the daemon command and uses local Git processes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	root := t.TempDir()
	native := filepath.Join(root, "clickvibe-daemon")
	prepareDaemonFixture(t, ctx, native)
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
	if err := os.WriteFile(filepath.Join(source, "routes.txt"), []byte(originalRoutes), 0600); err != nil {
		t.Fatal(err)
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
		MaxReviewRounds: 3, Roles: config.Roles{Lead: config.Role{Backend: "codex", Model: "fixture-lead"},
			Worker: config.Role{Backend: "pi", Model: "fixture-worker"}, Reviewer: config.Role{Backend: "codex", Model: "fixture-reviewer"}}}
	resolve := func(context.Context, string) (config.Repo, error) { return repo, nil }
	worktrees := &runner.Worktrees{Root: filepath.Join(root, "work"), Env: func(config.Repo) []string {
		return append(os.Environ(), "HOME="+root)
	}}
	agents := &deliveryAgent{binary: native, dispatched: make(chan struct{})}
	logRoot := filepath.Join(root, "logs")
	control, err := worker.Listen(ctx, worker.Options{Store: db, LogRoot: logRoot, StateDir: root, Executable: native})
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	host := &deliveryHost{origin: origin, pr: merge.PullRequest{BaseSHA: git(origin, "rev-parse", "main")}, checksPendingPoll: 2}
	engine := &runner.Engine{Store: db, Agent: agents, Worktrees: worktrees, GitHub: host, Guard: merge.New(host),
		LogRoot: logRoot, ResolveRepo: resolve, TaskEnvironment: control.TaskEnvironment, NewDriver: agents.driver,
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
		task, ok, err := db.Claim(ctx, 1, []string{fixtureRepo})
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
	if final.State != store.Merged || host.created != 1 || host.merged != 1 || !host.issueClosed || host.branchDeletes != 1 || git(origin, "show", fixtureBranch+":a.txt") != "refined a" ||
		git(origin, "show", fixtureBranch+":b.txt") != "repaired b" {
		t.Fatalf("wrong delivery outcome: %+v, created=%d, merged=%d, branch deletes=%d", final, host.created, host.merged, host.branchDeletes)
	}
	for _, revision := range []string{final.ReviewedSHA, "refs/heads/main"} {
		got := git(origin, "show", revision+":routes.txt")
		if want := strings.TrimSpace(strings.ReplaceAll(originalRoutes, "pending", "ready")); got != want {
			t.Fatalf("contributions lost at %s, got %q want %q", revision, got, want)
		}
		t.Logf("both Worker edits merged into %s: %q", revision, got)
	}
	// Check the real two-parent merge as well as its contents.
	mergeOID := git(origin, "rev-parse", "refs/heads/main")
	if mergeOID != host.pr.MergeCommitOID || git(origin, "rev-parse", "refs/heads/main^2") != final.ReviewedSHA {
		t.Fatalf("origin merge commit does not match the recorded evidence: oid=%s recorded=%s head-parent=%s reviewed=%s",
			mergeOID, host.pr.MergeCommitOID, git(origin, "rev-parse", "refs/heads/main^2"), final.ReviewedSHA)
	}
	runs, err := db.Runs(ctx, final.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var failed store.Run
	for _, run := range runs {
		if run.Role == "worker" {
			if len(run.TargetFiles) != 0 {
				t.Fatalf("worker run has declared paths %v", run.TargetFiles)
			}
			t.Logf("worker run %d status=%s actual=%v", run.ID, run.Status, run.ChangedFiles)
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
	if detail := request("GET", route+"/runs", ""); !strings.Contains(detail, `"run_tree"`) || !strings.Contains(detail, `"role":"worker"`) {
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
	if got := strings.Join(usage, "; "); !strings.Contains(got, "lead/fixture-lead: ") || !strings.Contains(got, "reviewer/fixture-reviewer: 10 in, 4 out; worker/fixture-worker: 28 in, 12 out") {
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
