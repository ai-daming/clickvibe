package intake

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/roleprobe"
)

func intakeRoleFakeCLI(t *testing.T, cli, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, cli)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func intakeRoleEnvGuard(t *testing.T) string {
	t.Helper()
	return `for v in CV_SERVER_TOKEN CV_ADMIN_PASSWORD CV_INTAKE_TOKEN OPENAI_API_KEY ANTHROPIC_API_KEY; do
  eval "val=\${$v:-}"
  if [ -n "$val" ]; then echo "credential $v reached the model process" >&2; exit 41; fi
done
`
}

const intakeProbePiCall = `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_probe_read","arguments":{"name":"probe.txt"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo "completed"
`

const intakeProbeCodexCall = `url=""
for a in "$@"; do
  case "$a" in
    mcp_servers.clickvibe.url=*) u=${a#mcp_servers.clickvibe.url=}; url=$(printf '%s' "$u" | tr -d '"') ;;
  esac
done
cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_probe_read","arguments":{"name":"probe.txt"}}}' "$url" >/dev/null || exit 23
printf '{"type":"thread.started","thread_id":"T-1"}\n'
printf '{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"completed"}}\n'
echo '{"type":"turn.completed"}'
`

func intakeRoleFixture(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	// The home stays in the test-main root, outside the pinned temp root:
	// the fsbox grant covers the temp root, and a home inside a grant is
	// refused by design (same convention as the other sandboxed fixtures).
	t.Setenv("HOME", ambientHome(t))
	t.Setenv("CV_SERVER_TOKEN", "intake-role-server-secret")
	t.Setenv("CV_ADMIN_PASSWORD", "intake-role-admin-secret")
	t.Setenv("CV_INTAKE_TOKEN", "intake-role-intake-secret")
	t.Setenv("OPENAI_API_KEY", "intake-role-openai-secret")
	t.Setenv("ANTHROPIC_API_KEY", "intake-role-anthropic-secret")
}

func TestProbeModelToolSuccessThroughProductionTransport(t *testing.T) {
	intakeRoleFixture(t)
	pi := intakeRoleFakeCLI(t, "pi", intakeRoleEnvGuard(t)+intakeProbePiCall)
	cfg := Config{Server: "http://127.0.0.1:1", Model: []string{pi, "-p"}, ModelTimeout: 20}
	res := ProbeModelTool(context.Background(), cfg, ModelToolProbeOptions{Timeout: 20 * time.Second})
	if !res.OK || !res.ToolCalled || !res.ToolSucceeded {
		t.Fatalf("pi probe = %+v, want ok", res)
	}

	codex := intakeRoleFakeCLI(t, "codex", intakeRoleEnvGuard(t)+intakeProbeCodexCall)
	cfg.Model = []string{codex, "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"}
	res = ProbeModelTool(context.Background(), cfg, ModelToolProbeOptions{Timeout: 20 * time.Second})
	if !res.OK || !res.ToolCalled || !res.ToolSucceeded {
		t.Fatalf("codex probe = %+v, want ok", res)
	}
}

func TestProbeModelToolUsesVerifiedPathDirs(t *testing.T) {
	intakeRoleFixture(t)
	bin := t.TempDir()
	script := filepath.Join(bin, "pi")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+intakeRoleEnvGuard(t)+intakeProbePiCall), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Server: "http://127.0.0.1:1", Model: []string{"pi", "-p"}, ModelTimeout: 20}
	res := ProbeModelTool(context.Background(), cfg, ModelToolProbeOptions{PathDirs: []string{bin}, Timeout: 20 * time.Second})
	if !res.OK {
		t.Fatalf("probe with verified path = %+v, want ok", res)
	}
}

func TestProbeModelToolFailureStages(t *testing.T) {
	cases := []struct {
		name string
		body string
		want roleprobe.FailureKind
	}{
		{"login", intakeRoleEnvGuard(t) + `cat >/dev/null
echo 'HTTP 401 Unauthorized: invalid api key' >&2
exit 1`, roleprobe.FailureLogin},
		{"quota", intakeRoleEnvGuard(t) + `cat >/dev/null
echo 'ERROR: billing_hard_limit_reached' >&2
exit 1`, roleprobe.FailureQuota},
		{"connection", intakeRoleEnvGuard(t) + `cat >/dev/null
echo 'dial tcp 127.0.0.1:443: connect: connection refused' >&2
exit 1`, roleprobe.FailureConnection},
		{"cli", intakeRoleEnvGuard(t) + `cat >/dev/null
echo 'unexpected startup failure' >&2
exit 2`, roleprobe.FailureCLI},
		{"tool not called", intakeRoleEnvGuard(t) + `cat >/dev/null
echo "completed without a tool call"`, roleprobe.FailureTool},
		{"tool rejected", intakeRoleEnvGuard(t) + `cat >/dev/null
curl -sS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_probe_read","arguments":{"name":"missing.txt"}}}' "$CLICKVIBE_MCP" >/dev/null || true
echo "completed"`, roleprobe.FailureTool},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			intakeRoleFixture(t)
			pi := intakeRoleFakeCLI(t, "pi", tc.body)
			cfg := Config{Server: "http://127.0.0.1:1", Model: []string{pi, "-p"}, ModelTimeout: 20}
			res := ProbeModelTool(context.Background(), cfg, ModelToolProbeOptions{Timeout: 20 * time.Second})
			if res.OK || res.Failure != tc.want {
				t.Fatalf("probe = %+v, want failure %s", res, tc.want)
			}
			if res.Cause == "" {
				t.Fatalf("failure carried no bounded cause: %+v", res)
			}
			for _, secret := range []string{"intake-role-server-secret", "intake-role-admin-secret", "intake-role-intake-secret", "intake-role-openai-secret", "intake-role-anthropic-secret"} {
				if strings.Contains(res.Cause, secret) {
					t.Fatalf("failure cause leaked credential: %q", res.Cause)
				}
			}
		})
	}
}

func TestProbeModelToolValidationTimeoutAndPreservedAuth(t *testing.T) {
	intakeRoleFixture(t)
	hostDir := t.TempDir()
	t.Setenv("CODEX_HOME", hostDir)
	authPath := filepath.Join(hostDir, "auth.json")
	const original = `{"OPENAI_API_KEY":"existing-host-login"}`
	if err := os.WriteFile(authPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	// Invalid model command: rejected before any model process starts.
	res := ProbeModelTool(context.Background(), Config{Server: "http://127.0.0.1:1", Model: []string{"gemini", "-p"}, ModelTimeout: 20}, ModelToolProbeOptions{})
	if res.OK || res.Failure != roleprobe.FailureCLI {
		t.Fatalf("invalid model command = %+v, want cli failure", res)
	}
	// Timeout is a connection failure and leaves the host login untouched.
	slow := intakeRoleFakeCLI(t, "pi", intakeRoleEnvGuard(t)+"cat >/dev/null\nexec sleep 5")
	cfg := Config{Server: "http://127.0.0.1:1", Model: []string{slow, "-p"}, ModelTimeout: 1}
	res = ProbeModelTool(context.Background(), cfg, ModelToolProbeOptions{Timeout: 150 * time.Millisecond})
	if res.OK || res.Failure != roleprobe.FailureConnection || !strings.Contains(res.Cause, "timed out") {
		t.Fatalf("timeout probe = %+v, want connection timeout", res)
	}
	if data, err := os.ReadFile(authPath); err != nil || string(data) != original {
		t.Fatalf("host login changed: %q err=%v", data, err)
	}

	// Cancellation is reported as cancelled and preserves configuration.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	res = ProbeModelTool(ctx, Config{Server: "http://127.0.0.1:1", Model: []string{slow, "-p"}, ModelTimeout: 10}, ModelToolProbeOptions{Timeout: 10 * time.Second})
	if res.OK || res.Failure != roleprobe.FailureCancelled {
		t.Fatalf("cancelled probe = %+v, want cancelled", res)
	}
}

func TestValidateConfigRejectsBeforeServing(t *testing.T) {
	valid := Config{Server: "http://127.0.0.1:1", Model: []string{"codex", "exec", "-"}, ModelTimeout: 90}
	if err := ValidateConfig(valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for _, cfg := range []Config{
		{Server: "not-a-url", Model: []string{"codex", "exec", "-"}, ModelTimeout: 90},
		{Server: "http://127.0.0.1:1", Model: []string{"gemini", "-p"}, ModelTimeout: 90},
		{Server: "http://127.0.0.1:1", Model: []string{"codex", "resume", "abc"}, ModelTimeout: 90},
		{Server: "http://127.0.0.1:1", Model: []string{"codex", "exec", "-"}, ModelTimeout: -1},
		{Server: "http://127.0.0.1:1", Model: []string{"codex", "exec", "-"}, ModelTimeout: 90, DataDir: "relative"},
	} {
		if err := ValidateConfig(cfg); err == nil {
			t.Fatalf("invalid config accepted: %+v", cfg)
		}
	}
}
