package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
)

type recordingDriver struct {
	starts chan runner.SessionConfig
	events chan runner.SessionEvent
}

func (d *recordingDriver) Start(_ context.Context, cfg runner.SessionConfig) error {
	d.starts <- cfg
	return nil
}
func (*recordingDriver) Send(context.Context, string, runner.SendMode) error { return nil }
func (*recordingDriver) Abort(context.Context) error                         { return nil }
func (*recordingDriver) Close() error                                        { return nil }
func (d *recordingDriver) Events() <-chan runner.SessionEvent                { return d.events }
func (*recordingDriver) SessionID() string                                   { return "recording-fixture" }
func (*recordingDriver) ProcessInfo() (int, string)                          { return 0, "" }

func TestWorkerRecordIPC(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	manager := newTestManager(t, filepath.Join(root, "runtime"))
	db := manager.opts.Store
	now := time.Now()
	repo := config.Repo{Repo: "test/recording", BaseBranch: "dev", Roles: config.Roles{
		Lead: config.Role{Backend: "pi"}, Worker: config.Role{Backend: "pi"},
	}}
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
		IssueKey: repo.Repo + "#7", Repo: repo.Repo, IssueNumber: 7, State: store.Running, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo.Repo, State: store.Running})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("task fixture: %d rows, %v", len(tasks), err)
	}
	task := tasks[0]
	lead := filepath.Join(root, "7")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(root, "init", "-q", "-b", "dev", lead)
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(lead, "covered", "ok\n")
	git(lead, "add", "covered")
	git(lead, "commit", "-qm", "base")
	head := git(lead, "rev-parse", "HEAD")
	digest := strings.Repeat("a", 64)
	ws := runner.Workspace{Dir: lead, Branch: "dev", BaseSHA: head}
	ready := make(chan error, 1)
	starts := make(chan runner.SessionConfig, 2)
	ctrl := runner.NewTaskController(runner.ControllerConfig{
		Store: db, Task: task, Repo: repo, Workspace: ws, LogRoot: root,
		LeadSessionDir: filepath.Join(root, "lead-session"), LeadPrompt: "fixture lead",
		Ready: func(err error) { ready <- err }, VerificationIssueDigest: digest,
		NewDriver: func(config.Role) (runner.SessionDriver, error) {
			return &recordingDriver{starts: starts, events: make(chan runner.SessionEvent)}, nil
		},
		CreateWorker: func(ctx context.Context, id string) (runner.Workspace, error) {
			dir := filepath.Join(root, "7-sub-"+id)
			cmd := exec.CommandContext(ctx, "git", "-C", lead, "worktree", "add", "-q", "--detach", dir, head)
			return runner.Workspace{Dir: dir, BaseSHA: head}, cmd.Run()
		},
	})
	leadEnv, stopEndpoint, err := manager.TaskEnvironment(ctx, task, ws, ctrl)
	if err != nil {
		t.Fatal(err)
	}
	defer stopEndpoint()
	ctrl.SetLeadEnv(leadEnv)
	ctrlCtx, stopController := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ctrl.Run(ctrlCtx)
	}()
	defer func() { stopController(); <-done }()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	status, err := ctrl.Spawn(ctx, runner.WorkerSpec{Label: "evidence", Prompt: "run fixture check"})
	if err != nil {
		t.Fatal(err)
	}
	var workerEnv map[string]string
	for workerEnv == nil {
		select {
		case cfg := <-starts:
			if cfg.WorkDir == status.WorktreePath {
				workerEnv = cfg.Env
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if workerEnv[envToken] == "" || workerEnv[envToken] == leadEnv[envToken] ||
		workerEnv[envEndpoint] == "" || workerEnv[envEndpoint] == leadEnv[envEndpoint] {
		t.Fatal("Worker did not receive its own recording credential and mailbox")
	}

	path, mailbox, token := workerEnv[envSocket], workerEnv[envEndpoint], workerEnv[envToken]
	req := Request{Op: recordOp, RequestID: uuid.NewString(), Verification: &runner.WorkerVerification{
		Identifier: "smoke", Command: "grep -qx ok covered", Scopes: []string{"covered"}, Result: "pass", ExpectedHead: head,
	}}
	recordSocket := func(credential string, req Request) Response {
		t.Helper()
		resp, err, _ := postSocket(ctx, path, credential, req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := recordSocket(leadEnv[envToken], req); resp.Error != errUnauthorized.Error() {
		t.Fatalf("Lead token recorded Worker evidence: %+v", resp)
	}
	if resp := recordSocket(token, Request{Op: "list", RequestID: uuid.NewString()}); resp.Error != errUnauthorized.Error() {
		t.Fatalf("Worker was admitted to Lead commands: %+v", resp)
	}
	_, key, _ := strings.Cut(token, ".")
	if resp := recordSocket("w-"+uuid.NewString()+"."+key, req); resp.Error != errUnauthorized.Error() {
		t.Fatalf("Worker credential could select another actor: %+v", resp)
	}
	for _, field := range []string{`"worker_id":"w-other"`, `"task_id":"other"`, `"source":"ci"`, `"digest":"override"`, `"worktree":"/tmp"`, `"binding":{}`} {
		var decoded Request
		if err := json.Unmarshal([]byte(`{"op":"record","verification":{`+field+`}}`), &decoded); err == nil {
			t.Fatalf("record transport accepted a caller binding selector: %s", field)
		}
	}

	write(status.WorktreePath, "covered", "dirty\n")
	if resp := recordSocket(token, req); !strings.Contains(resp.Error, "verification capture: worktree is dirty") {
		t.Fatalf("dirty recording: %+v", resp)
	}
	write(status.WorktreePath, "covered", "ok\n")
	bad := *req.Verification
	bad.Scopes = []string{"../7/covered"}
	if resp := recordSocket(token, Request{Op: recordOp, RequestID: uuid.NewString(), Verification: &bad}); !strings.Contains(resp.Error, "invalid repository-relative path") {
		t.Fatalf("invalid scope: %+v", resp)
	}
	bad = *req.Verification
	bad.ExpectedHead = strings.Repeat("b", 40)
	if resp := recordSocket(token, Request{Op: recordOp, RequestID: uuid.NewString(), Verification: &bad}); !strings.Contains(resp.Error, "tested HEAD does not match") {
		t.Fatalf("unexpected HEAD assertion result: %+v", resp)
	}
	// A linked-worktree pointer to a different checkout in the same
	// repository cannot cause the daemon to record the peer's HEAD.
	peer := filepath.Join(root, "peer")
	git(lead, "worktree", "add", "-q", "--detach", peer, head)
	marker, err := os.ReadFile(filepath.Join(status.WorktreePath, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	peerMarker, err := os.ReadFile(filepath.Join(peer, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	write(status.WorktreePath, ".git", string(peerMarker))
	redirect := recordSocket(token, req)
	write(status.WorktreePath, ".git", string(marker))
	if !strings.Contains(redirect.Error, "worktree registration points to a different checkout") {
		t.Fatalf("redirected Git metadata: %+v", redirect)
	}
	if rows, err := db.ListVerification(ctx, task.ID); err != nil || len(rows) != 0 {
		t.Fatalf("rejected requests wrote rows: %d, %v", len(rows), err)
	}

	command := exec.CommandContext(ctx, "grep", "-qx", "ok", "covered")
	command.Dir = status.WorktreePath
	if err := command.Run(); err != nil {
		t.Fatal(err)
	}
	type attempt struct {
		resp Response
		err  error
	}
	results := make(chan attempt, 2)
	go func() {
		resp, err, _ := postSocket(ctx, path, token, req)
		results <- attempt{resp, err}
	}()
	go func() {
		resp, err, _ := postToAttempt(ctx, mailbox, token, req)
		results <- attempt{resp, err}
	}()
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.resp.VerificationID == 0 || first.resp.VerificationID != second.resp.VerificationID || first.resp.Error != "" || second.resp.Error != "" {
		t.Fatalf("record responses: %+v, %+v", first, second)
	}
	rows, err := db.ListVerification(ctx, task.ID)
	if err != nil || len(rows) != 1 || rows[0].Evidence.Binding.IssueDigest != digest ||
		rows[0].Evidence.Binding.ObservedCommit != head || rows[0].ID != first.resp.VerificationID {
		t.Fatalf("stored records: %+v, %v", rows, err)
	}
	write(status.WorktreePath, "covered", "dirty after accepted evidence\n")
	if resp := recordSocket(token, req); resp.VerificationID != rows[0].ID {
		t.Fatalf("replay re-read the now dirty checkout: %+v", resp)
	}
	bad = *req.Verification
	bad.Result = "fail"
	if resp := recordSocket(token, Request{Op: recordOp, RequestID: req.RequestID, Verification: &bad}); !strings.Contains(resp.Error, "request payload differs") {
		t.Fatalf("replay with changed payload: %+v", resp)
	}

	write(status.WorktreePath, "covered", "ok\n")
	for env, value := range workerEnv {
		t.Setenv(env, value)
	}
	originalDial := dialUnix
	t.Cleanup(func() { dialUnix = originalDial })
	dialUnix = func(context.Context, string) (net.Conn, error) { return nil, syscall.EPERM }
	var output bytes.Buffer
	if err := CLI(ctx, []string{"record", "--name", "smoke", "--command", req.Verification.Command,
		"--head", head, "--result", "pass", "--scope", "covered"}, &output); err != nil || !strings.Contains(output.String(), "verification evidence recorded as entry") {
		t.Fatalf("CLI sandbox fallback failed: %v, %q", err, output.String())
	}

	gitShim := filepath.Join(root, "git")
	if err := os.WriteFile(gitShim, []byte("#!/bin/sh\nprintf 'fixture Git read failed\\nAuthorization: Bearer git-secret\\n' >&2\nexit 37\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+workerEnv["PATH"])
	err = CLI(ctx, []string{"record", "--name", "failed-capture", "--command", req.Verification.Command,
		"--head", head, "--result", "pass", "--scope", "covered"}, &output)
	if err == nil || !strings.Contains(err.Error(), "verification capture: inspect worktree root: fixture Git read failed") ||
		strings.Contains(err.Error(), "git-secret") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("failed local Git read diagnostic: %v", err)
	}
	t.Setenv("PATH", workerEnv["PATH"])

	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER test_record_failure BEFORE INSERT ON verification_records
			BEGIN SELECT RAISE(ABORT, 'Authorization: Bearer sentinel-secret'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err = CLI(ctx, []string{"record", "--identifier", "failed-write", "--command", req.Verification.Command,
		"--head", head, "--result", "pass", "--scope", "covered"}, &output)
	if err == nil || !strings.Contains(err.Error(), "add verification record") || strings.Contains(err.Error(), "sentinel-secret") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("failed write diagnostic: %v", err)
	}
}
