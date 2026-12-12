package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestCIDiagnoseThroughTaskMailbox(t *testing.T) {
	t.Run("legacy default", func(t *testing.T) { testCIDiagnoseThroughTaskMailbox(t, "") })
	t.Run("bound override", func(t *testing.T) { testCIDiagnoseThroughTaskMailbox(t, "release/2.x") })
}

func testCIDiagnoseThroughTaskMailbox(t *testing.T, declaredBase string) {
	t.Helper()
	ctx := t.Context()
	manager := newTestManager(t, "")
	db := manager.opts.Store
	// The task worker root must already be canonical (manager.go resolves
	// symlinks and rejects mismatches), and macOS returns /var/folders
	// paths that are symlinks to /private/var/folders.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("a", 40)
	identity := filepath.Join(dir, "daemon-gh-config")
	trace := filepath.Join(dir, "gh-trace")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, key := range []string{"GH_CONFIG_DIR", "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", envSocket} {
		t.Setenv(key, "")
	}
	t.Setenv("CI_FIXTURE_IDENTITY", identity)
	t.Setenv("CI_FIXTURE_TRACE", trace)
	t.Setenv("CI_FIXTURE_HEAD", head)
	prBase := declaredBase
	if prBase == "" {
		prBase = "main"
	}
	t.Setenv("CI_FIXTURE_BASE", prBase)
	if err := os.Mkdir(identity, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(identity, "hosts.yml"), []byte("fixture identity"), 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$GH_CONFIG_DIR" != "$CI_FIXTURE_IDENTITY" ] || [ ! -f "$GH_CONFIG_DIR/hosts.yml" ] ||
   [ -n "$GH_TOKEN$GITHUB_TOKEN$GH_ENTERPRISE_TOKEN$GITHUB_ENTERPRISE_TOKEN" ]; then
  echo 'missing configured GitHub identity' >&2
  exit 4
fi
printf '%s\n' "$*" >> "$CI_FIXTURE_TRACE"
case "$1 $2 $3" in
  "pr view 17")
    if [ -n "$CI_FIXTURE_SLOW" ]; then
      printf 'upstream stalled\n' >&2
      exec sleep 20
    fi
    if [ -n "$CI_FIXTURE_DENY" ]; then
      echo 'repository access denied (HTTP 403) Authorization: Bearer ghp_fixture_failure' >&2
      exit 1
    fi
    printf '{"number":17,"url":"https://github.com/org/repo/pull/17","state":"OPEN","headRefName":"task-1","headRefOid":"%s","baseRefName":"%s","isCrossRepository":false,"statusCheckRollup":[{"name":"compile","conclusion":"FAILURE"}]}' "$CI_FIXTURE_HEAD" "$CI_FIXTURE_BASE" ;;
  "run list --repo")
    [ "$6" = "$CI_FIXTURE_HEAD" ] || exit 2
    printf '[{"databaseId":41,"headSha":"%s","headBranch":"task-1","conclusion":"failure"}]' "$CI_FIXTURE_HEAD" ;;
  "run view 41") printf 'src/main.go:12 syntax error\nAuthorization: Bearer ghp_fixture_log\n' ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "gh", "pr", "view", "17").CombinedOutput(); err == nil ||
		!strings.Contains(string(out), "missing configured GitHub identity") {
		t.Fatalf("ambient gh unexpectedly worked: %q, %v", out, err)
	}

	client := github.New(func(_ context.Context, repo string) (config.Repo, error) {
		if repo != "org/repo" {
			return config.Repo{}, fmt.Errorf("unexpected repo %q", repo)
		}
		return config.Repo{Repo: repo, GHConfigDir: identity, BaseBranch: "main"}, nil
	})
	manager.opts.CIDiagnostics = client.CIDiagnosticsForBase

	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, "org/repo", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "org/repo", now, []store.Task{
		{IssueKey: "org/repo#1", Repo: "org/repo", IssueNumber: 1, State: store.Running, CIRepairRounds: 1, CreatedAt: now, BaseBranch: declaredBase},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks = %+v, error = %v", tasks, err)
	}
	task := tasks[0]
	task.Branch, task.PRNumber = "task-1", 17
	lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "pi"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		msg, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: lead.ID, Kind: store.MailboxCIChecksFailed,
			Payload: json.RawMessage(fmt.Sprintf(`{"pr_number":17,"head_sha":%q,"round":1}`, head)),
		})
		if err != nil {
			return err
		}
		return tx.MarkActorMessagesDelivered(task.ID, lead.ID, []int64{msg.ID})
	}); err != nil {
		t.Fatal(err)
	}

	env, cleanup, err := manager.taskEnvironment(ctx, task, runner.Workspace{Dir: filepath.Join(dir, "task-1")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for key, value := range env {
		t.Setenv(key, value)
	}
	t.Setenv("CLICKVIBE_REPO", "unrelated/repo")
	t.Setenv("CLICKVIBE_TASK_ID", "unrelated-task")
	// This environment is the Lead's. Only the daemon-side client can
	// resolve the private config directory.
	if env["GH_CONFIG_DIR"] != "" || os.Getenv("GH_CONFIG_DIR") != "" {
		t.Fatal("GitHub identity leaked into the Lead environment")
	}
	call := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := CLI(ctx, append([]string{ciDiagnoseOp}, args...), &out)
		return out.String(), err
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--head", "998ef34"}, "full candidate HEAD SHA"},
		{[]string{"--head", head, "--run", "41"}, "flag provided but not defined"},
		{[]string{"--head", strings.Repeat("b", 40)}, "does not match the active CI repair candidate"},
	} {
		if out, err := call(tc.args...); out != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("invalid call returned %q, %v", out, err)
		}
	}
	if resp, err := postTo(ctx, env[envEndpoint], strings.Repeat("f", 64), Request{Op: ciDiagnoseOp, Head: head}); err != nil ||
		resp.Error != errUnauthorized.Error() {
		t.Fatalf("invalid auth response = %+v, %v", resp, err)
	}
	for _, payload := range []string{
		fmt.Sprintf(`{"op":"ci-diagnose","head":%q,"repo":"other/repo"}`, head),
		fmt.Sprintf(`{"op":"ci-diagnose","head":%q,"run_id":41}`, head),
		fmt.Sprintf(`{"op":"ci-diagnose","head":%q,"base_branch":"main"}`, head),
	} {
		if err := json.Unmarshal([]byte(payload), &Request{}); err == nil {
			t.Fatalf("accepted extra selector in %s", payload)
		}
	}
	if declaredBase != "" {
		if out, err := call("--head", head); out != "" || err == nil || !strings.Contains(err.Error(), "not bound") {
			t.Fatalf("unbound target returned %q, %v", out, err)
		}
	}
	if _, err := os.Stat(trace); !os.IsNotExist(err) {
		t.Fatalf("invalid request touched GitHub, trace stat error = %v", err)
	}

	if declaredBase != "" {
		if _, err := db.BindBaseBranch(ctx, task.ID, declaredBase); err != nil {
			t.Fatal(err)
		}
	}
	out, err := call("--head", head)
	if err != nil || !strings.Contains(out, "compile (FAILURE)") || !strings.Contains(out, "src/main.go:12 syntax error") ||
		!strings.Contains(out, "[REDACTED]") || strings.Contains(out, "ghp_fixture_log") {
		t.Fatalf("Lead diagnostics = %q, %v", out, err)
	}

	t.Setenv("CI_FIXTURE_DENY", "1")
	out, err = call("--head", head)
	if out != "" || err == nil || !strings.Contains(err.Error(), "repository access denied (HTTP 403)") ||
		strings.Contains(err.Error(), "ghp_fixture_failure") {
		t.Fatalf("Lead failure = %q, %v", out, err)
	}
	t.Setenv("CI_FIXTURE_SLOW", "1")
	// The budget only needs to expire while the fixture's sleep 20 is
	// running; keep a few seconds of headroom so a loaded machine still
	// spawns the fixture and flushes its stderr before the deadline fires.
	shortCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var slowOutput bytes.Buffer
	if err := CLI(shortCtx, []string{ciDiagnoseOp, "--head", head}, &slowOutput); err == nil ||
		!strings.Contains(err.Error(), "upstream stalled") || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("bounded diagnostics = %q, %v", slowOutput.String(), err)
	}
	// Inject malformed persisted metadata and exercise rejection for both
	// legacy tasks and tasks that already have a bound branch.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET base_branch_error=? WHERE id=?`,
			"duplicate Base Branch metadata\nAuthorization: Bearer ghp_fixture_metadata", task.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	out, err = call("--head", head)
	if out != "" || err == nil || !strings.Contains(err.Error(), "duplicate Base Branch metadata") ||
		strings.Contains(err.Error(), "ghp_fixture_metadata") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("invalid target metadata returned %q, %v", out, err)
	}
	// Update the store after endpoint registration: a new request must
	// see the pending effect while the registered endpoint still exists.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		task, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		task.PendingEffect = "merge:" + head
		return tx.SaveTask(&task)
	}); err != nil {
		t.Fatal(err)
	}
	out, err = call("--head", head)
	if out != "" || err == nil || !strings.Contains(err.Error(), "no active CI repair candidate") {
		t.Fatalf("pending-effect diagnostics = %q, %v", out, err)
	}
	calls, err := os.ReadFile(trace)
	if err != nil || strings.Count(string(calls), "\n") != 6 || strings.Count(string(calls), "run view 41") != 1 {
		t.Fatalf("unexpected GitHub calls %q, %v", calls, err)
	}
}

func TestCIDiagnoseDoesNotReplaySubmittedRead(t *testing.T) {
	t.Setenv(envSocket, "fixture.sock")
	t.Setenv(envToken, "fixture-token")
	var dialed int
	received := make(chan Request, 1)
	originalDial := dialUnix
	t.Cleanup(func() { dialUnix = originalDial })
	dialUnix = func(context.Context, string) (net.Conn, error) {
		dialed++
		if dialed > 1 {
			return nil, errors.New("unexpected retry")
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var envelope requestEnvelope
			_ = json.NewDecoder(server).Decode(&envelope)
			received <- envelope.Request
		}()
		return client, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := post(ctx, Request{Op: ciDiagnoseOp, Head: strings.Repeat("a", 40)}); !errors.Is(err, io.EOF) || dialed != 1 {
		t.Fatalf("submitted read made %d attempts, error = %v", dialed, err)
	}
	request := <-received
	deadline, _ := ctx.Deadline()
	if request.DeadlineMS != deadline.UnixMilli() {
		t.Fatalf("daemon deadline = %d, want %d", request.DeadlineMS, deadline.UnixMilli())
	}
}
