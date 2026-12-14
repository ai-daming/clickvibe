package runner

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

func TestIngestCarriesActorWorktreeForProjection(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	var entry runlog.Entry
	hooks := Hooks{Trace: func(value runlog.Entry) error {
		entry = value
		return nil
	}}
	command := "ls " + filepath.Join(state.workDir, "apps", "qa")
	if err := state.ingest(fmt.Appendf(nil, `{"type":"tool_execution_start","toolName":"bash","args":{"command":%q}}`, command), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "bash "+command {
		t.Fatalf("bash action = %q", entry.Action)
	}
	if entry.WorkDir != state.workDir {
		t.Fatalf("bash WorkDir = %q, want %q", entry.WorkDir, state.workDir)
	}
	// Entries without shell activity still carry the context harmlessly.
	if err := state.ingest([]byte(`{"type":"tool_execution_start","toolName":"read","args":{"path":"notes.md"}}`), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.WorkDir != state.workDir {
		t.Fatalf("read WorkDir = %q, want %q", entry.WorkDir, state.workDir)
	}
}

func TestExecutionErrorProjectsWorktreePaths(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	const token = "sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"
	detail := "go build " + state.workDir + "/apps/daemon/x.go:12:5 failed: token=" + token
	err := state.executionError(detail)
	msg := err.Error()
	if contains := filepath.Base(state.workDir); msg != "" && (len(state.workDir) > 1) && strings.Contains(msg, state.workDir) {
		t.Fatalf("failure error leaked worktree root %q: %s", contains, msg)
	}
	if !strings.Contains(msg, "apps/daemon/x.go:12:5") {
		t.Fatalf("failure error lost the file location: %s", msg)
	}
	if strings.Contains(msg, token) {
		t.Fatalf("failure error leaked the credential: %s", msg)
	}
	// Without worktree context the out-of-tree location is unchanged.
	bare := parseState{backend: "pi"}
	if err := bare.executionError("go build /tmp/elsewhere/x.go:3:1 failed"); err == nil ||
		!strings.Contains(err.Error(), "/tmp/elsewhere/x.go:3:1") {
		t.Fatalf("missing context altered an out-of-tree location: %v", err)
	}
}
