package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	_ "unsafe" // go:linkname to the Team sandbox test stand-in

	"github.com/ai-daming/clickvibe/apps/internal/roleprobe"
	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
)

//go:linkname initRoleTeamSandboxToolPath github.com/ai-daming/clickvibe/apps/internal/team.fsboxToolPath
var initRoleTeamSandboxToolPath string

func useInitRoleSandboxStandin(t *testing.T) bool {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	return sandboxtest.UseIfNestedDenied(t, &initRoleTeamSandboxToolPath)
}

const initRoleSuccessPi = `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_probe_read","arguments":{"name":"probe.txt"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo "completed"
`

func initRoleEnvGuard(t *testing.T) string {
	t.Helper()
	return `for v in CV_SERVER_TOKEN CV_ADMIN_PASSWORD CV_INTAKE_TOKEN OPENAI_API_KEY ANTHROPIC_API_KEY; do
  eval "val=\${$v:-}"
  if [ -n "$val" ]; then echo "credential $v reached the role process" >&2; exit 41; fi
done
`
}

func writeInitRolePi(t *testing.T, dir, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pi")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func initRoleFixtureEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("CV_SERVER_TOKEN", "init-role-server-secret")
	t.Setenv("CV_ADMIN_PASSWORD", "init-role-admin-secret")
	t.Setenv("CV_INTAKE_TOKEN", "init-role-intake-secret")
	t.Setenv("OPENAI_API_KEY", "init-role-openai-secret")
	t.Setenv("ANTHROPIC_API_KEY", "init-role-anthropic-secret")
}

func writeRoleRunnerConfig(t *testing.T, root string, lead, worker, reviewer []string, specialist *struct {
	model   []string
	binding string
}) {
	t.Helper()
	models := map[string]any{
		"lead":            lead,
		"worker":          worker,
		"reviewer":        reviewer,
		"max_workers":     2,
		"timeout_seconds": 20,
	}
	if specialist != nil {
		models["specialists"] = []map[string]any{{"id": "special", "name": "Special", "model": specialist.model}}
		models["bindings"] = map[string]string{specialist.binding: "special"}
	}
	cfg := map[string]any{
		"name":         "init-role-runner",
		"server":       "http://127.0.0.1:8787",
		"runtime":      filepath.Join(root, "runtime"),
		"capacity":     1,
		"poll_seconds": 5,
		"models":       models,
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "runner.json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeRoleIntakeConfig(t *testing.T, root string, model []string) {
	t.Helper()
	cfg := map[string]any{
		"listen":        "127.0.0.1:8788",
		"server":        "http://127.0.0.1:8787",
		"model":         model,
		"model_timeout": 20,
		"transcribe":    []string{},
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "intake.json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func roleResults(fakeBin string) []CheckResult {
	return []CheckResult{{Component: CompModelCLI, Status: StatusReady, Detail: "fake pi", Resolved: fakeBin}}
}

func roleAuthRequest(t *testing.T, root string, choices Choices, results []CheckResult, input string) (AuthRequest, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	return AuthRequest{
		Context:      NewContext(root, choices),
		Results:      results,
		AfterPrepare: true,
		Term:         NewTerminal(strings.NewReader(input), &out),
	}, &out
}

func TestVerifyInitRoleToolsConfirmsBillingAndVerifiesEachRunnerRole(t *testing.T) {
	useInitRoleSandboxStandin(t)
	initRoleFixtureEnv(t)
	root := t.TempDir()
	bin := t.TempDir()
	writeInitRolePi(t, bin, initRoleEnvGuard(t)+initRoleSuccessPi)
	writeRoleRunnerConfig(t, root, []string{"pi", "-p"}, []string{"pi", "-p"}, []string{"pi", "-p"}, nil)
	before, _ := os.ReadFile(filepath.Join(root, "runner.json"))
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingLocal, ModelCLI: "pi"}

	// Default (blank) declines: no billable call starts and configuration is kept.
	req, out := roleAuthRequest(t, root, choices, roleResults(bin), "\n")
	res := verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "roles/billing") || !strings.Contains(res.Detail, "declined") {
		t.Fatalf("declined result = %+v, want billing needs-action", res)
	}
	text := out.String()
	for _, want := range []string{"Billable model calls", "purpose:", "cost source:", "runner/lead", "runner/worker", "runner/reviewer", "unknown billing contract"} {
		if !strings.Contains(text, want) {
			t.Fatalf("confirmation output missing %q:\n%s", want, text)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, "runner.json")); string(after) != string(before) {
		t.Fatal("declining billing changed runner.json")
	}

	// Explicit yes runs all three roles and reports only the tool channel scope.
	req, out = roleAuthRequest(t, root, choices, roleResults(bin), "y\n")
	res = verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("confirmed result = %+v\n%s", res, out.String())
	}
	for _, want := range []string{"runner/lead", "runner/worker", "runner/reviewer", "tool channel", "not all production tools or project permissions"} {
		if !strings.Contains(res.Detail, want) {
			t.Fatalf("ready detail missing %q: %q", want, res.Detail)
		}
	}
	for _, secret := range []string{"init-role-server-secret", "init-role-admin-secret", "init-role-intake-secret", "init-role-openai-secret", "init-role-anthropic-secret"} {
		if strings.Contains(out.String(), secret) || strings.Contains(res.Detail, secret) || strings.Contains(res.RecoveryHint, secret) {
			t.Fatalf("credential leaked in result/output")
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, "runner.json")); string(after) != string(before) {
		t.Fatal("role verification changed runner.json")
	}
}

func TestVerifyInitRoleToolsFailureKeepsConfigListsUnrunRolesAndResumes(t *testing.T) {
	useInitRoleSandboxStandin(t)
	initRoleFixtureEnv(t)
	root := t.TempDir()
	bin := t.TempDir()
	writeInitRolePi(t, bin, initRoleEnvGuard(t)+initRoleSuccessPi)
	workerDir := t.TempDir()
	worker := writeInitRolePi(t, workerDir, initRoleEnvGuard(t)+`cat >/dev/null
echo 'HTTP 401 Unauthorized: invalid api key' >&2
exit 1
`)
	writeRoleRunnerConfig(t, root, []string{"pi", "-p"}, []string{worker, "-p"}, []string{"pi", "-p"}, nil)
	before, _ := os.ReadFile(filepath.Join(root, "runner.json"))
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "pi"}

	req, out := roleAuthRequest(t, root, choices, roleResults(bin), "y\n")
	res := verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthNeedsAction {
		t.Fatalf("failure result = %+v\n%s", res, out.String())
	}
	for _, want := range []string{"roles/runner/worker login failed", "verified before this failure: runner/lead", "not run after this failure: runner/reviewer"} {
		if !strings.Contains(res.Detail, want) {
			t.Fatalf("failure detail missing %q: %q", want, res.Detail)
		}
	}
	for _, want := range []string{"existing account and authorization", "do not delete or reset"} {
		if !strings.Contains(res.RecoveryHint, want) {
			t.Fatalf("login recovery hint missing %q: %q", want, res.RecoveryHint)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, "runner.json")); string(after) != string(before) {
		t.Fatal("failed role verification changed runner.json")
	}

	// Fix only the failing login state/command and re-run: valid config is
	// reused and every role is verified again.
	writeInitRolePi(t, workerDir, initRoleEnvGuard(t)+initRoleSuccessPi)
	req, out = roleAuthRequest(t, root, choices, roleResults(bin), "y\n")
	res = verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("resume result = %+v\n%s", res, out.String())
	}
	if after, _ := os.ReadFile(filepath.Join(root, "runner.json")); string(after) != string(before) {
		t.Fatal("resume changed runner.json")
	}
}

func TestVerifyInitRoleToolsFailureStageMapping(t *testing.T) {
	useInitRoleSandboxStandin(t)
	cases := []struct {
		name  string
		body  string
		stage string
		hint  string
	}{
		{"quota", `cat >/dev/null
echo 'ERROR: billing_hard_limit_reached' >&2
exit 1
`, "quota/billing failed", "quota/reset window"},
		{"connection", `cat >/dev/null
echo 'dial tcp 127.0.0.1:443: connect: connection refused' >&2
exit 1
`, "connection failed", "network access, proxy and TLS trust"},
		{"cli", `cat >/dev/null
echo 'unexpected startup failure' >&2
exit 2
`, "CLI failed", "repair the configured pi command"},
		{"tool", `cat >/dev/null
echo "completed without a tool call"
`, "tool channel failed", "supports MCP/tool calls"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			initRoleFixtureEnv(t)
			root := t.TempDir()
			bin := t.TempDir()
			writeInitRolePi(t, bin, initRoleEnvGuard(t)+initRoleSuccessPi)
			badDir := t.TempDir()
			bad := writeInitRolePi(t, badDir, initRoleEnvGuard(t)+tc.body)
			writeRoleRunnerConfig(t, root, []string{"pi", "-p"}, []string{bad, "-p"}, []string{"pi", "-p"}, nil)
			choices := Choices{Mode: ModeNew, Services: ServiceSet{Runner: true}, Hosting: HostingLocal, ModelCLI: "pi"}
			req, out := roleAuthRequest(t, root, choices, roleResults(bin), "y\n")
			res := verifyInitRoleTools(context.Background(), req)
			if res.Status != AuthNeedsAction {
				t.Fatalf("result = %+v\n%s", res, out.String())
			}
			if !strings.Contains(res.Detail, "roles/runner/worker "+tc.stage) {
				t.Fatalf("detail = %q, want stage %q", res.Detail, tc.stage)
			}
			if !strings.Contains(res.RecoveryHint, tc.hint) {
				t.Fatalf("hint = %q, want %q", res.RecoveryHint, tc.hint)
			}
			if !strings.Contains(res.RecoveryHint, "valid configuration") {
				t.Fatalf("hint does not promise preserved valid configuration: %q", res.RecoveryHint)
			}
			if strings.Contains(res.Detail, "init-role-") {
				t.Fatalf("secret leaked in detail: %q", res.Detail)
			}
		})
	}
}

func TestVerifyInitRoleToolsUsesActualSpecialistBindingResolution(t *testing.T) {
	useInitRoleSandboxStandin(t)
	initRoleFixtureEnv(t)
	root := t.TempDir()
	bin := t.TempDir()
	writeInitRolePi(t, bin, initRoleEnvGuard(t)+initRoleSuccessPi)
	badDir := t.TempDir()
	bad := writeInitRolePi(t, badDir, initRoleEnvGuard(t)+`cat >/dev/null
echo 'HTTP 401 Unauthorized' >&2
exit 1
`)
	// worker role's own command is healthy; the specialist bound to worker
	// carries the failing model command and must be what actually runs.
	writeRoleRunnerConfig(t, root, []string{"pi", "-p"}, []string{"pi", "-p"}, []string{"pi", "-p"}, &struct {
		model   []string
		binding string
	}{model: []string{bad, "-p"}, binding: "worker"})
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Runner: true}, Hosting: HostingLocal, ModelCLI: "pi"}
	req, out := roleAuthRequest(t, root, choices, roleResults(bin), "y\n")
	res := verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "roles/runner/worker login failed") {
		t.Fatalf("bound worker probe = %+v\n%s", res, out.String())
	}
}

func TestVerifyInitRoleToolsReadsIntakeOnlyWhenSelected(t *testing.T) {
	useInitRoleSandboxStandin(t)
	initRoleFixtureEnv(t)
	root := t.TempDir()
	bin := t.TempDir()
	writeInitRolePi(t, bin, initRoleEnvGuard(t)+initRoleSuccessPi)
	cho := Choices{Mode: ModeNew, Services: ServiceSet{Intake: true}, Hosting: HostingLocal, ModelCLI: "pi"}
	// Intake selected without a runner config: only intake is verified.
	writeRoleIntakeConfig(t, root, []string{"pi", "-p"})
	req, out := roleAuthRequest(t, root, cho, roleResults(bin), "y\n")
	res := verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthReady || !strings.Contains(res.Detail, "intake") || strings.Contains(res.Detail, "runner/lead") {
		t.Fatalf("intake-only probe = %+v\n%s", res, out.String())
	}
	if !strings.Contains(out.String(), "intake") || strings.Contains(out.String(), "runner/lead") {
		t.Fatalf("intake-only billing output wrong:\n%s", out.String())
	}

	// Intake not selected: a corrupt intake.json is never read or validated.
	root2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(root2, "intake.json"), []byte(`{"broken":`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRoleRunnerConfig(t, root2, []string{"pi", "-p"}, []string{"pi", "-p"}, []string{"pi", "-p"}, nil)
	runnerChoices := Choices{Mode: ModeNew, Services: ServiceSet{Runner: true}, Hosting: HostingLocal, ModelCLI: "pi"}
	req, out = roleAuthRequest(t, root2, runnerChoices, roleResults(bin), "y\n")
	res = verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("runner-only probe with corrupt unselected intake.json = %+v\n%s", res, out.String())
	}
}

func TestVerifyInitRoleToolsConfigAndPreflightNeedNoBilling(t *testing.T) {
	initRoleFixtureEnv(t)
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "pi"}
	// Missing runner.json.
	root := t.TempDir()
	req, out := roleAuthRequest(t, root, choices, nil, "")
	res := verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "roles/config: runner.json") {
		t.Fatalf("missing config result = %+v", res)
	}
	if strings.Contains(out.String(), "Billable model calls") {
		t.Fatalf("missing config asked for billing:\n%s", out.String())
	}

	// Missing CLI in the verified PATH.
	root2 := t.TempDir()
	writeRoleRunnerConfig(t, root2, []string{"definitely-missing-init-role-cli", "-p"}, []string{"definitely-missing-init-role-cli", "-p"}, []string{"definitely-missing-init-role-cli", "-p"}, nil)
	req, out = roleAuthRequest(t, root2, choices, roleResults(t.TempDir()), "")
	res = verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "roles/runner/lead cli") {
		t.Fatalf("missing CLI result = %+v", res)
	}
	if strings.Contains(out.String(), "Billable model calls") {
		t.Fatalf("missing CLI asked for billing:\n%s", out.String())
	}

	// Invalid selected intake config.
	root3 := t.TempDir()
	writeRoleIntakeConfig(t, root3, []string{"gemini", "-p"})
	intakeChoices := Choices{Mode: ModeNew, Services: ServiceSet{Intake: true}, Hosting: HostingLocal, ModelCLI: "pi"}
	req, out = roleAuthRequest(t, root3, intakeChoices, nil, "")
	res = verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "roles/config: intake.json") {
		t.Fatalf("invalid intake config result = %+v\n%s", res, out.String())
	}
	if strings.Contains(out.String(), "Billable model calls") {
		t.Fatalf("invalid intake config asked for billing:\n%s", out.String())
	}

	// Not applicable: no Runner roles or Intake selected.
	root4 := t.TempDir()
	serverOnly := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	req, _ = roleAuthRequest(t, root4, serverOnly, nil, "")
	res = verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthNotApplicable {
		t.Fatalf("server-only roles step = %+v, want n/a", res)
	}
}

func TestVerifyInitRoleToolsConfirmationInterruptionDoesNotStartCalls(t *testing.T) {
	useInitRoleSandboxStandin(t)
	initRoleFixtureEnv(t)
	root := t.TempDir()
	bin := t.TempDir()
	// If this script ran it would fail the probe; interruption must prevent it.
	writeInitRolePi(t, bin, initRoleEnvGuard(t)+`cat >/dev/null
exit 9
`)
	writeRoleRunnerConfig(t, root, []string{"pi", "-p"}, []string{"pi", "-p"}, []string{"pi", "-p"}, nil)
	before, _ := os.ReadFile(filepath.Join(root, "runner.json"))
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "pi"}
	// EOF on the confirmation prompt is cancellation.
	req, out := roleAuthRequest(t, root, choices, roleResults(bin), "")
	res := verifyInitRoleTools(context.Background(), req)
	if res.Status != AuthCancelled || !strings.Contains(res.Detail, "no model call was started") {
		t.Fatalf("interrupted confirmation = %+v\n%s", res, out.String())
	}
	if after, _ := os.ReadFile(filepath.Join(root, "runner.json")); string(after) != string(before) {
		t.Fatal("interrupted confirmation changed runner.json")
	}

	// An already-cancelled context returns cancelled before reading config.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ = roleAuthRequest(t, root, choices, roleResults(bin), "y\n")
	res = verifyInitRoleTools(ctx, req)
	if res.Status != AuthCancelled {
		t.Fatalf("cancelled context = %+v, want cancelled", res)
	}
}

func TestRoleCostSourceNeverGuessesUnknownContract(t *testing.T) {
	if got := roleCostSource([]string{"codex", "exec", "--model", "gpt-5", "-"}); !strings.Contains(got, "provider openai") || strings.Contains(got, "unknown billing") {
		t.Fatalf("codex cost source = %q", got)
	}
	if got := roleCostSource([]string{"claude", "-p", "--model", "glm-5.3"}); !strings.Contains(got, "provider zhipu") {
		t.Fatalf("zhipu cost source = %q", got)
	}
	if got := roleCostSource([]string{"custom-wrapper", "--mode", "x"}); !strings.Contains(got, "unknown billing contract") {
		t.Fatalf("generic cost source = %q", got)
	}
	if got := roleCostSource([]string{"codex", "exec", "-"}); !strings.Contains(got, "configured default model") {
		t.Fatalf("default-model cost source = %q", got)
	}
	if got := roleStageLabel(roleprobe.FailureTool); got != "tool channel failed" {
		t.Fatalf("stage label = %q", got)
	}
}
