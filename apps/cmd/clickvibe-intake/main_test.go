package main

// Startup test for the Intake admission checkpoint (#998): a configured
// model command without a supported explicit resume contract fails serve()
// with a clear bounded error before the Intake listens or serves.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeIntakeConfig(t *testing.T, model string) string {
	t.Helper()
	cfg := `{"listen":"127.0.0.1:0","server":"http://127.0.0.1:1","model":` + model + `,"model_timeout":90}`
	path := filepath.Join(t.TempDir(), "intake.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func serveRejectsBeforeServing(t *testing.T, model, wantCause string) {
	t.Helper()
	t.Setenv("CV_INTAKE_TOKEN", "intake-token")
	t.Setenv("CV_SERVER_TOKEN", "server-token")
	t.Setenv("CV_ADMIN_PASSWORD", "admin-token")
	err := serve(writeIntakeConfig(t, model))
	if err == nil {
		t.Fatalf("serve with model %s succeeded, want admission rejection", model)
	}
	if !strings.Contains(err.Error(), wantCause) {
		t.Fatalf("serve error = %q, want cause containing %q", err.Error(), wantCause)
	}
	if strings.Contains(err.Error(), "cannot listen") {
		t.Fatalf("serve reached the listen stage; admission did not reject before serving: %q", err.Error())
	}
}

func TestServeRejectsUnsupportedCLI(t *testing.T) {
	serveRejectsBeforeServing(t, `["gemini","-p"]`, "不能作为 Intake 使用")
}

func TestServeRejectsCodexWithoutExec(t *testing.T) {
	serveRejectsBeforeServing(t, `["codex","resume","abc"]`, "exec 子命令")
}

func TestServeRejectsConfiguredSessionSelectors(t *testing.T) {
	// Lead-confirmed bypass shapes must be rejected at the startup entry.
	serveRejectsBeforeServing(t, `["codex","exec","--sandbox","read-only","resume","abc123"]`, "会话选择子命令")
	serveRejectsBeforeServing(t, `["pi","--session","abc123","-p"]`, "会话选择参数")
	serveRejectsBeforeServing(t, `["pi","--session-dir=/tmp/pi-sessions","-p"]`, "会话选择参数")
}
