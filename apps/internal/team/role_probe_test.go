package team

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/roleprobe"
)

func roleFakeCLI(t *testing.T, cli, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, cli)
	script := "#!/bin/sh\n" + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

const roleProbeCallCodex = `url=""
for a in "$@"; do
  case "$a" in
    mcp_servers.clickvibe.url=*) u=${a#mcp_servers.clickvibe.url=}; url=$(printf '%s' "$u" | tr -d '"') ;;
  esac
done
`

func roleProbeEnvGuard(t *testing.T) string {
	t.Helper()
	// Embed no secret values: only the variable names are checked.
	return `for v in CV_SERVER_TOKEN CV_ADMIN_PASSWORD CV_INTAKE_TOKEN OPENAI_API_KEY ANTHROPIC_API_KEY; do
  eval "val=\${$v:-}"
  if [ -n "$val" ]; then echo "credential $v reached the role process" >&2; exit 41; fi
done
`
}

func roleProbeFixture(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("CV_SERVER_TOKEN", "team-role-server-secret")
	t.Setenv("CV_ADMIN_PASSWORD", "team-role-admin-secret")
	t.Setenv("CV_INTAKE_TOKEN", "team-role-intake-secret")
	t.Setenv("OPENAI_API_KEY", "team-role-openai-secret")
	t.Setenv("ANTHROPIC_API_KEY", "team-role-anthropic-secret")
}

func TestProbeRoleToolSuccessUsesProductionTransportInReadOnlyDir(t *testing.T) {
	standin := useSandboxStandinIfNestedDenied(t)
	roleProbeFixture(t)
	hostCodex := t.TempDir()
	t.Setenv("CODEX_HOME", hostCodex)
	const hostAuth = `{"OPENAI_API_KEY":"existing-host-login"}`
	if err := os.WriteFile(filepath.Join(hostCodex, "auth.json"), []byte(hostAuth), 0o600); err != nil {
		t.Fatal(err)
	}
	writeCheck := ""
	if !standin {
		// With the real platform sandbox the controlled working directory is
		// read-only; a config or probe must not make it writable.
		writeCheck = `if ( : > ./write-probe ) 2>/dev/null; then echo "work dir was writable" >&2; exit 51; fi
`
	}
	cli := roleFakeCLI(t, "codex", roleProbeEnvGuard(t)+`cat >/dev/null
`+writeCheck+roleProbeCallCodex+`curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_probe_read","arguments":{"name":"probe.txt"}}}' "$url" >/dev/null || exit 23
echo "completed"`)
	res := ProbeRoleTool(context.Background(), "lead", []string{cli, "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"}, RoleToolProbeOptions{Timeout: 20 * time.Second})
	if !res.OK || !res.ToolCalled || !res.ToolSucceeded {
		t.Fatalf("probe = %+v, want ok", res)
	}
	if res.Failure != "" || res.Cause != "" {
		t.Fatalf("probe carried failure facts: %+v", res)
	}
	if data, err := os.ReadFile(filepath.Join(hostCodex, "auth.json")); err != nil || string(data) != hostAuth {
		t.Fatalf("host login changed: %q err=%v", data, err)
	}
}

func TestProbeRoleToolIgnoresSandboxBypassFlagsFromConfig(t *testing.T) {
	standin := useSandboxStandinIfNestedDenied(t)
	if standin {
		t.Skip("read-only work dir assertion needs the real platform sandbox")
	}
	roleProbeFixture(t)
	cli := roleFakeCLI(t, "codex", roleProbeEnvGuard(t)+`cat >/dev/null
if ( : > ./write-probe ) 2>/dev/null; then echo "work dir was writable" >&2; exit 51; fi
`+roleProbeCallCodex+`curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_probe_read","arguments":{"name":"probe.txt"}}}' "$url" >/dev/null || exit 23
echo "completed"`)
	// A configured bypass/workspace-write must be narrowed by the production
	// read-only argv rule; otherwise the write check above fails.
	res := ProbeRoleTool(context.Background(), "worker", []string{cli, "exec", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", "--sandbox", "workspace-write", "-"}, RoleToolProbeOptions{Timeout: 20 * time.Second})
	if !res.OK {
		t.Fatalf("probe = %+v, want ok", res)
	}
}

func TestProbeRoleToolFailureStages(t *testing.T) {
	cases := []struct {
		name string
		args []string
		body string
		want roleprobe.FailureKind
	}{
		{
			name: "login",
			body: roleProbeEnvGuard(t) + `cat >/dev/null
echo 'HTTP 401 Unauthorized: invalid api key' >&2
exit 1`,
			want: roleprobe.FailureLogin,
		},
		{
			name: "quota",
			body: roleProbeEnvGuard(t) + `cat >/dev/null
echo 'ERROR: billing_hard_limit_reached' >&2
exit 1`,
			want: roleprobe.FailureQuota,
		},
		{
			name: "connection",
			body: roleProbeEnvGuard(t) + `cat >/dev/null
echo 'dial tcp 127.0.0.1:443: connect: connection refused' >&2
exit 1`,
			want: roleprobe.FailureConnection,
		},
		{
			name: "cli",
			body: roleProbeEnvGuard(t) + `cat >/dev/null
echo 'unexpected startup failure' >&2
exit 2`,
			want: roleprobe.FailureCLI,
		},
		{
			name: "tool not called",
			body: roleProbeEnvGuard(t) + `cat >/dev/null
echo "I completed the probe"`,
			want: roleprobe.FailureTool,
		},
		{
			name: "tool call rejected",
			body: roleProbeEnvGuard(t) + `cat >/dev/null
` + roleProbeCallCodex + `curl -sS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_probe_read","arguments":{"name":"wrong.txt"}}}' "$url" >/dev/null || true
echo "done"`,
			want: roleprobe.FailureTool,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSandboxStandinIfNestedDenied(t)
			roleProbeFixture(t)
			cli := roleFakeCLI(t, "codex", tc.body)
			res := ProbeRoleTool(context.Background(), "worker", []string{cli, "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"}, RoleToolProbeOptions{Timeout: 20 * time.Second})
			if res.OK || res.Failure != tc.want {
				t.Fatalf("probe = %+v, want failure %s", res, tc.want)
			}
			if res.Cause == "" {
				t.Fatalf("failure carried no bounded cause: %+v", res)
			}
			for _, secret := range []string{"team-role-server-secret", "team-role-admin-secret", "team-role-intake-secret", "team-role-openai-secret", "team-role-anthropic-secret"} {
				if strings.Contains(res.Cause, secret) {
					t.Fatalf("failure cause leaked a credential: %q", res.Cause)
				}
			}
		})
	}
}

func TestProbeRoleToolTimeoutAndCancellation(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	roleProbeFixture(t)
	cli := roleFakeCLI(t, "codex", roleProbeEnvGuard(t)+`cat >/dev/null
sleep 5`)
	res := ProbeRoleTool(context.Background(), "reviewer", []string{cli, "exec", "-"}, RoleToolProbeOptions{Timeout: 150 * time.Millisecond})
	if res.OK || res.Failure != roleprobe.FailureConnection || !strings.Contains(res.Cause, "timed out") {
		t.Fatalf("timeout probe = %+v, want connection timeout", res)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	res = ProbeRoleTool(ctx, "reviewer", []string{cli, "exec", "-"}, RoleToolProbeOptions{Timeout: 10 * time.Second})
	if res.OK || res.Failure != roleprobe.FailureCancelled {
		t.Fatalf("cancelled probe = %+v, want cancelled", res)
	}
}

func TestResolveRoleCommandsUsesProductionBindings(t *testing.T) {
	models := protocol.Models{
		Lead:     []string{"lead-cli", "-p"},
		Worker:   []string{"worker-cli", "-p"},
		Reviewer: []string{"reviewer-cli", "-p"},
		Specialists: []protocol.Specialist{{
			ID:    "special",
			Name:  "Special",
			Model: []string{"specialist-cli", "-p"},
		}},
		Bindings: map[string]string{"worker": "special"},
	}
	cmds, err := ResolveRoleCommands(models)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cmds["lead"], " "); got != "lead-cli -p" {
		t.Fatalf("lead command = %q", got)
	}
	if got := strings.Join(cmds["worker"], " "); got != "specialist-cli -p" {
		t.Fatalf("bound worker command = %q", got)
	}
	if got := strings.Join(cmds["reviewer"], " "); got != "reviewer-cli -p" {
		t.Fatalf("reviewer command = %q", got)
	}
}
