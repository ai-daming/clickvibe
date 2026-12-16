package worker

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestSpawnRequestRejectsRemovedFilesField(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(`{"op":"spawn","label":"x","files":["a"]}`), &req); err == nil {
		t.Fatalf("spawn request accepted removed files field: %+v", req)
	}
}

func TestSpawnRejectsRemovedFilesFlag(t *testing.T) {
	for _, args := range [][]string{
		{"spawn", "--label", "implementation", "--files", "one.go"},
		{"spawn", "--label", "implementation", "--files=one.go,two.go"},
		{"spawn", "--label", "implementation", "--files="},
		{"spawn", "--label", "implementation", "--task", "implement one thing", "--files", ""},
	} {
		if _, err := cliRequest(args[0], args[1:]); err == nil {
			t.Errorf("%v accepted removed --files flag", args)
		} else if !strings.Contains(err.Error(), "files") {
			t.Errorf("%v error does not identify --files: %v", args, err)
		}
	}
}

func TestSpawnHelpOmitsFilesFlag(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"spawn", "--help"}} {
		var help bytes.Buffer
		if err := CLI(t.Context(), args, &help); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		text := help.String()
		if strings.Contains(text, "--files") {
			t.Errorf("%v still documents removed --files flag: %s", args, text)
		}
		for _, want := range []string{"spawn --label LABEL", "--task", "--task-file", "--identity", "Issue"} {
			if !strings.Contains(text, want) {
				t.Errorf("%v help missing %q: %s", args, want, text)
			}
		}
	}
}

func TestSpawnRemovedFilesFlagDoesNotCreateWorker(t *testing.T) {
	ctx := t.Context()
	manager := newTestManager(t, "")
	root := manager.opts.LogRoot
	ws := runner.Workspace{Dir: filepath.Join(root, "issue-1")}
	ctrl := &spawnControl{result: runner.WorkerStatus{WorkerID: "w-spawn", State: store.ActorIdle}}
	env, cleanup, err := manager.taskEnvironment(ctx, store.Task{ID: "t-spawn-files-removed"}, ws, ctrl)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	useTaskEnvironment(t, env)
	for _, args := range [][]string{
		{"spawn", "--label", "implementation", "--files="},
		{"spawn", "--label", "implementation", "--files", ""},
		{"spawn", "--label", "implementation", "--task", "implement one thing", "--files=one.go"},
	} {
		var out bytes.Buffer
		if err := CLI(ctx, args, &out); err == nil {
			t.Errorf("%v accepted removed --files flag: %s", args, out.String())
		}
	}
	if len(ctrl.specs) != 0 {
		t.Fatalf("removed --files flag created workers: %+v", ctrl.specs)
	}
}
