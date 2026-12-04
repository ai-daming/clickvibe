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
	for k, v := range env {
		t.Setenv(k, v)
	}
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
