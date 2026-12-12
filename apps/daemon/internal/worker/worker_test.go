package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestWorkerCLIParsesActorCommands(t *testing.T) {
	file := filepath.Join(t.TempDir(), "instructions.md")
	if err := os.WriteFile(file, []byte("implement one thing"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want Request
	}{
		{[]string{"spawn", "--label", "implementation", "--task-file", file, "--files", "one.go, two.go"},
			Request{Op: "spawn", Label: "implementation", Prompt: "implement one thing", Files: []string{"one.go", "two.go"}}},
		{[]string{"send", "w-123", "--interrupt", "--message-file", file},
			Request{Op: "send", WorkerID: "w-123", Interrupt: true, Prompt: "implement one thing"}},
		{[]string{"send", "w-123", "--message", "keep going"},
			Request{Op: "send", WorkerID: "w-123", Prompt: "keep going"}},
		{[]string{"abort", "w-123"}, Request{Op: "abort", WorkerID: "w-123"}},
		{[]string{"close", "w-123"}, Request{Op: "close", WorkerID: "w-123"}},
		{[]string{"list"}, Request{Op: "list"}},
		{[]string{"roster"}, Request{Op: "roster", Filter: &store.WorkerFilter{}}},
		{[]string{"history", "--offset", "20"}, Request{Op: "history", Filter: &store.WorkerFilter{Offset: 20}}},
		{[]string{"history", "W-other"}, Request{Op: resumeOp, Identity: "W-other", Filter: &store.WorkerFilter{}}},
		{[]string{"spawn", "--identity", "W-123", "--label", "again", "--task-file", file},
			Request{Op: "spawn", Identity: "W-123", Label: "again", Prompt: "implement one thing"}},
		{[]string{"status", "w-123"}, Request{Op: "status", WorkerID: "w-123"}},
		{[]string{"logs", "w-123", "--raw", "--offset", "8"},
			Request{Op: "logs", WorkerID: "w-123", Tail: defaultTail, Raw: true, Offset: 8}},
	} {
		req, err := cliRequest(tc.args[0], tc.args[1:])
		if err != nil || !reflect.DeepEqual(req, tc.want) {
			t.Errorf("%v: got %+v, %v, want %+v", tc.args, req, err, tc.want)
		}
	}
	for _, args := range [][]string{
		{"send", "w-123"}, {"send", "w-123", "--message-file", file, "--message", "conflict"},
		{"run"}, {"start"}, {"wait"}, {"resume"}, {"stop"}, {"status", "1"}, {"list", "unexpected"},
		{"history", "--offset", "-1"}, {"history", "W-other", "unexpected"}, {"spawn", "--identity", "", "--label", "again", "--task-file", file},
	} {
		if _, err := cliRequest(args[0], args[1:]); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

func TestBrowserQAHelpNeedsNoWorkerTransport(t *testing.T) {
	t.Setenv(envEndpoint, "")
	t.Setenv(envSocket, "")
	t.Setenv(envToken, "")
	var help bytes.Buffer
	if err := CLI(t.Context(), []string{"browser-qa", "--help"}, &help); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(help.String(), "BROWSER_QA_PORT_FILE") ||
		!strings.Contains(help.String(), "expect_text") {
		t.Fatalf("missing standalone Browser QA instructions: %s", &help)
	}
}

type listControl struct{ workerControl }

func (listControl) List(context.Context) ([]runner.WorkerStatus, error) {
	return []runner.WorkerStatus{{WorkerID: "w-fixture", State: store.ActorIdle}}, nil
}

// useTaskEnvironment applies a fixture task environment to the process the
// way a managed agent receives it: on its own. A suite that is itself run
// by a managed worker carries that worker's live endpoint, socket and
// credential, and one the fixture does not define must not survive the
// overlay.
func useTaskEnvironment(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range []string{envEndpoint, envSocket, envToken} {
		t.Setenv(name, "")
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
}

// TestTaskEnvironmentOverlayLeavesNoOuterTransport pins the overlay against
// the production condition: a Worker that verifies its change runs this
// suite with its own live socket in the environment. A fixture without a
// socket must not keep the outer one, whichever transport a request ends
// up taking, and a list must still reach the fixture.
func TestTaskEnvironmentOverlayLeavesNoOuterTransport(t *testing.T) {
	ctx := t.Context()
	outer := newTestManager(t, filepath.Join(t.TempDir(), "state"))
	outerRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outerEnv, outerCleanup, err := outer.taskEnvironment(ctx, store.Task{ID: "t-outer", Repo: "repo"},
		runner.Workspace{Dir: filepath.Join(outerRoot, "issue-1")}, &countingControl{})
	if err != nil {
		t.Fatal(err)
	}
	defer outerCleanup()
	for _, name := range []string{envEndpoint, envSocket, envToken} {
		t.Setenv(name, outerEnv[name])
	}
	if os.Getenv(envSocket) == "" {
		t.Fatal("outer fixture has no live socket")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	manager, err := Listen(ctx, Options{Store: db, LogRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	env, cleanup, err := manager.taskEnvironment(ctx, store.Task{ID: "t-inner"},
		runner.Workspace{Dir: filepath.Join(root, "issue-1")}, listControl{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if env[envSocket] != "" {
		t.Fatal("a fixture without a state directory must not define a socket")
	}
	useTaskEnvironment(t, env)
	// The overlay itself is what the rule is about. A request would also
	// succeed through the mailbox fallback where socket calls are refused,
	// so the CLI result alone cannot tell a surviving socket from a cleared
	// one.
	if socket := os.Getenv(envSocket); socket != "" {
		t.Fatalf("outer worker socket survived the overlay: %q", socket)
	}
	if os.Getenv(envToken) != env[envToken] {
		t.Fatal("outer worker credential survived the overlay")
	}
	var out strings.Builder
	if err := CLI(ctx, []string{"list"}, &out); err != nil {
		t.Fatalf("actor list did not reach the fixture: %v", err)
	}
	var result []runner.WorkerStatus
	if err := json.Unmarshal([]byte(out.String()), &result); err != nil || len(result) != 1 || result[0].WorkerID != "w-fixture" {
		t.Fatalf("actor list: %s (%v)", out.String(), err)
	}
}

func TestTaskEndpointReplacesStaleEndpointAndRemovesItsOwn(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	db, err := store.Open(filepath.Join(root, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	manager, err := Listen(ctx, Options{Store: db, LogRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ws := runner.Workspace{Dir: filepath.Join(root, "issue-1")}
	stale := filepath.Join(ws.WorkerRoot(), "task-ipc-427194587")
	if err := os.MkdirAll(stale, 0700); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(ws.WorkerRoot(), "brief.md")
	if err := os.WriteFile(brief, []byte("retained brief"), 0600); err != nil {
		t.Fatal(err)
	}
	env, cleanup, err := manager.taskEnvironment(ctx, store.Task{ID: "t-fixture"}, ws, listControl{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale endpoint still exists: %v", err)
	}
	useTaskEnvironment(t, env)
	var out strings.Builder
	if err := CLI(ctx, []string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	var result []runner.WorkerStatus
	if err := json.Unmarshal([]byte(out.String()), &result); err != nil || len(result) != 1 || result[0].WorkerID != "w-fixture" {
		t.Fatalf("actor list: %s (%v)", out.String(), err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(env[envEndpoint]); !os.IsNotExist(err) {
		t.Fatalf("endpoint still exists: %v", err)
	}
	if data, err := os.ReadFile(brief); err != nil || string(data) != "retained brief" {
		t.Fatalf("brief: %s (%v)", data, err)
	}
}

func TestWorkerTargetPathsAreRestrictedToRepositoryFiles(t *testing.T) {
	for _, file := range []string{"../secret", ".git/config", "/tmp/output", "code//file", "a\\b"} {
		if _, err := canonicalTargets([]string{file}); err == nil {
			t.Errorf("accepted %q", file)
		}
	}
	files, err := canonicalTargets([]string{"src/file.go", "src/file.go", "README.md"})
	if err != nil || !reflect.DeepEqual(files, []string{"src/file.go", "README.md"}) {
		t.Fatalf("canonical targets: %v, %v", files, err)
	}
}
