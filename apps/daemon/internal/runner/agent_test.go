package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUnknownBackend(t *testing.T) {
	dir := t.TempDir()
	_, err := CLI{}.Run(context.Background(), AgentRequest{
		Role:    config.Role{Backend: "nope"},
		WorkDir: dir,
	}, Hooks{})
	if err == nil || !strings.Contains(err.Error(), "unsupported agent backend") {
		t.Fatalf("err = %v", err)
	}
}

func TestAvailableAndMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if Available()["pi"] {
		t.Fatal("pi should be unavailable on an empty PATH")
	}
	writeScript(t, dir, "pi", "#!/bin/sh\nexit 0\n")
	if !Available()["pi"] {
		t.Fatal("pi should be available")
	}
	if ProcessAlive(context.Background(), -1, "linux/x/1") {
		t.Fatal("pid <= 0 must not be alive")
	}
}

func TestActivityUsesWorktreeRelativePaths(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	path := filepath.Join(state.workDir, "web", "src", "routes.tsx")
	var entry runlog.Entry
	hooks := Hooks{Trace: func(value runlog.Entry) error {
		entry = value
		return nil
	}}
	if err := state.ingest(fmt.Appendf(nil, `{"type":"tool_execution_start","toolName":"read","args":{"path":%q}}`, path), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "file_read web/src/routes.tsx" {
		t.Fatalf("Pi activity = %q", entry.Action)
	}
	state.backend = "codex"
	if err := state.ingest(fmt.Appendf(nil, `{"type":"item.completed","item":{"type":"file_change","changes":[{"path":%q}]}}`, path), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "file_edit web/src/routes.tsx" {
		t.Fatalf("Codex activity = %q", entry.Action)
	}
	if state.activityPath(filepath.Join(state.workDir, "..", "outside")) != "" {
		t.Fatal("external path was exposed")
	}
}

func TestAgentRequestEnvNoTokenLeak(t *testing.T) {
	t.Setenv("CLICKVIBE_TASK_ID", "stale-task")
	t.Setenv("CLICKVIBE_PARENT_RUN_ID", "stale-run")
	t.Setenv("CLICKVIBE_DAEMON_TOKEN", "secret-token")
	t.Setenv("GH_TOKEN", "gh-secret")
	t.Setenv("CUSTOM_TOKEN", "custom-secret")
	t.Setenv("MY_OVERRIDE", "parent-value")
	cli := CLI{ControlTokenEnv: "CUSTOM_TOKEN"}
	env, err := cli.childEnv(AgentRequest{Env: map[string]string{
		"CLICKVIBE_WORKER_ENDPOINT": "/tmp/clickvibe-testing",
		"MY_OVERRIDE":               "child-value",
	}})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"CLICKVIBE_WORKER_ENDPOINT=/tmp/clickvibe-testing", "MY_OVERRIDE=child-value"} {
		if !strings.Contains(joined, want) {
			t.Errorf("child environment missing %s", want)
		}
	}
	for _, unwanted := range []string{"parent-value", "stale-task", "stale-run", "secret-token", "gh-secret", "custom-secret"} {
		if strings.Contains(joined, unwanted) {
			t.Error("child environment leaked a protected value")
		}
	}
	for _, key := range []string{"CUSTOM_TOKEN", "CLICKVIBE_DAEMON_TOKEN", "CLICKVIBE_UNRECOGNIZED_CONTEXT"} {
		_, err := cli.childEnv(AgentRequest{Env: map[string]string{key: "sneaky"}})
		if err == nil || !strings.Contains(err.Error(), "refusing protected child env override") {
			t.Errorf("protected override %s was accepted: %v", key, err)
		}
	}
}
