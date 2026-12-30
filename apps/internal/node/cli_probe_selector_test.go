package node

// Issue #1079: the provider/model selector wiring between the Runner's own
// configured launch argv (cfg.Models) and the per-CLI metadata probe, plus
// the shared exchange judges behind the per-CLI probes. Everything here
// runs on script fixtures; no real CLI and no model is invoked.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// isolateCLIFixtureEnv points every CLI's config directory at a fresh
// directory and clears the documented model/credential env variables, so a
// fixture CLI observes only what the test wrote, never the host's own
// configuration or credentials.
func isolateCLIFixtureEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(dir, "pi"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	for _, key := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_OAUTH_TOKEN",
		"ANTHROPIC_BEDROCK_API_KEY", "ANTHROPIC_AWS_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN",
		"ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"CLAUDE_CODE_SUBAGENT_MODEL", "ANTHROPIC_SMALL_FAST_MODEL",
		"ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX",
		"CLAUDE_CODE_USE_FOUNDRY", "CLAUDE_CODE_USE_MANTLE",
		"OPENAI_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_API_KEY",
	} {
		t.Setenv(key, "")
	}
	return dir
}

// writeFixtureScript writes an executable shell script (Unix-only).
func writeFixtureScript(t *testing.T, path, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is Unix-only")
	}
	scriptFixture(t, path, body)
}

// piFixture writes a fake `pi` at <dir>/pi. `auth check` records its argv
// in <dir>/auth.log and answers with the given keyword and exit code;
// `--version` answers with a fixed version. Any other argv fails loudly.
func piFixture(t *testing.T, dir, answer string, exit int) (exe, log string) {
	t.Helper()
	log = filepath.Join(dir, "auth.log")
	exe = filepath.Join(dir, "pi")
	writeFixtureScript(t, exe, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.0.0-fixture"; exit 0; fi
if [ "$1" = "auth" ] && [ "$2" = "check" ]; then
  printf '%s\n' "$*" >> "`+log+`"
  echo "`+answer+`"
  exit `+string(rune('0'+exit))+`
fi
echo "unexpected argv: $*" >&2
exit 64
`)
	return exe, log
}

func toolObservation(res *cliProbeResult, name string) *p.CLIToolObservation {
	for i := range res.tools {
		if res.tools[i].Name == name {
			return &res.tools[i]
		}
	}
	return nil
}

func modelsOf(res *cliProbeResult, cli string) []string {
	for _, m := range res.models {
		if m.CLI == cli {
			return m.Models
		}
	}
	return nil
}

// The normal Runner configuration of the reported production setup: one
// pi executable configured for all roles with the selector flags. The
// composition path (probeCLICapabilities → probeCLIModelMetadataWithSelector
// → `pi auth check`) must launch that SAME executable with the configured
// provider and model, and report the fixture's ready answer.
func TestProbeCLIConfiguredPiSelectorReachesAuthCheck(t *testing.T) {
	dir := isolateCLIFixtureEnv(t)
	exe, log := piFixture(t, dir, "ready", 0)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	piCmd := []string{exe, "--provider", "zai-coding-cn", "--model", "glm-5.3-flash"}
	cfg := Config{
		Capacity: 1, PollSeconds: 1,
		Models: p.Models{Lead: piCmd, Worker: piCmd, Reviewer: piCmd},
	}
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("pi auth check was not invoked with the configured selector: %v", err)
	}
	got := strings.TrimSpace(string(raw))
	want := "auth check --provider zai-coding-cn --model glm-5.3-flash --no-refresh"
	if got != want {
		t.Fatalf("pi auth check argv = %q, want %q", got, want)
	}
	piObs := toolObservation(res, p.CLIToolPi)
	if piObs == nil || piObs.Auth == nil || piObs.Auth.State != p.AuthConfigured {
		t.Fatalf("pi observation = %+v, want auth configured from the fixture's ready answer", piObs)
	}
	// The configured --model is a locally configured identifier candidate.
	if got := strings.Join(modelsOf(res, p.CLIToolPi), ","); !strings.Contains(got, "glm-5.3-flash") {
		t.Fatalf("pi models = %v, want the configured --model", modelsOf(res, p.CLIToolPi))
	}
}

// The configured --model alone is a truthful selector for `pi auth check`
// (the documented --model form); it is forwarded as the model-only argv.
func TestProbeCLIConfiguredPiModelOnlySelector(t *testing.T) {
	dir := isolateCLIFixtureEnv(t)
	exe, log := piFixture(t, dir, "not_ready", 1)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	piCmd := []string{exe, "--model=glm-5.3-flash"}
	cfg := Config{
		Capacity: 1, PollSeconds: 1,
		Models: p.Models{Lead: piCmd, Worker: piCmd, Reviewer: piCmd},
	}
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("pi auth check was not invoked: %v", err)
	}
	if got, want := strings.TrimSpace(string(raw)), "auth check --model glm-5.3-flash --no-refresh"; got != want {
		t.Fatalf("pi auth check argv = %q, want %q", got, want)
	}
	if o := toolObservation(res, p.CLIToolPi); o == nil || o.Auth == nil || o.Auth.State != p.AuthMissing {
		t.Fatalf("pi auth = %+v, want missing from the fixture's not_ready", o.Auth)
	}
}

func TestConfiguredModelSelectorDerivation(t *testing.T) {
	dir := isolateCLIFixtureEnv(t)
	exe, _ := piFixture(t, dir, "ready", 0)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	other := filepath.Join(dir, "pi-other")
	writeFixtureScript(t, other, "#!/bin/sh\nexit 0")
	link := filepath.Join(dir, "pi-link")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	sel := func(lead, worker, reviewer []string, leadFB, workerFB, reviewerFB [][]string) (string, string) {
		cfg := Config{Models: p.Models{
			Lead: lead, Worker: worker, Reviewer: reviewer,
			LeadFallbacks: leadFB, WorkerFallbacks: workerFB, ReviewerFallbacks: reviewerFB,
		}}
		return configuredModelSelector(cfg, p.CLIToolPi, exe)
	}
	argv := func(a ...string) []string { return append([]string{exe}, a...) }

	cases := []struct {
		name                  string
		lead, worker, rev     []string
		leadFB, workerFB, rFB [][]string
		wantP, wantM          string
	}{
		{"all roles agree across flag forms",
			argv("--provider", "zai-coding-cn", "--model", "glm-5.3-flash"),
			argv("--provider=zai-coding-cn", "--model=glm-5.3-flash"),
			argv("--model", "glm-5.3-flash", "--provider", "zai-coding-cn"),
			nil, nil, nil, "zai-coding-cn", "glm-5.3-flash"},
		{"fallbacks agree with roles", argv("--provider", "p1", "--model", "m1"),
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m1"),
			[][]string{argv("--provider=p1", "--model=m1")}, nil, nil, "p1", "m1"},
		{"a different executable does not conflict", argv("--provider", "p1", "--model", "m1"),
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m1"),
			[][]string{{other, "--provider", "p2", "--model", "m2"}}, nil, nil, "p1", "m1"},
		{"symlinked same executable resolves equal", append([]string{link}, "--provider", "p1", "--model", "m1"),
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m1"),
			nil, nil, nil, "p1", "m1"},
		{"conflicting provider", argv("--provider", "p1", "--model", "m1"),
			argv("--provider", "p2", "--model", "m1"), argv("--provider", "p1", "--model", "m1"),
			nil, nil, nil, "", ""},
		{"conflicting model", argv("--provider", "p1", "--model", "m1"),
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m2"),
			nil, nil, nil, "", ""},
		{"fallback disagreement", argv("--provider", "p1", "--model", "m1"),
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m1"),
			nil, [][]string{argv("--provider", "p1", "--model", "m2")}, nil, "", ""},
		{"model-only selector", argv("--model", "m1"),
			argv("--model=m1"), argv("--model", "m1"), nil, nil, nil, "", "m1"},
		{"provider-only selector", argv("--provider", "p1"),
			argv("--provider=p1"), argv("--provider", "p1"), nil, nil, nil, "p1", ""},
		{"model-only vs provider-only disagree", argv("--provider", "p1"),
			argv("--model", "m1"), argv("--provider", "p1"), nil, nil, nil, "", ""},
		{"no selector values at all", argv("--verbose"), argv("--verbose"), argv("--verbose"), nil, nil, nil, "", ""},
		{"another binary name on the same path is not this CLI", []string{other, "--provider", "p1", "--model", "m1"},
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m1"), nil, nil, nil, "p1", "m1"},
		{"no matching command", []string{"true"}, []string{"true"}, []string{"true"}, nil, nil, nil, "", ""},
		{"last occurrence wins like flag parsing", argv("--provider", "old", "--provider", "p1", "--model", "m1"),
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m1"), nil, nil, nil, "p1", "m1"},
		{"path-shaped selector is refused", argv("--provider", "/etc/x", "--model", "m1"),
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m1"), nil, nil, nil, "", ""},
		{"flag-shaped value is refused", argv("--provider", "--model", "m1"),
			argv("--provider", "--model", "m1"), argv("--provider", "--model", "m1"), nil, nil, nil, "", ""},
		{"non-matching argv does not make a conflict", argv("--provider", "p1", "--model", "m1"),
			argv("--provider", "p1", "--model", "m1"), argv("--provider", "p1", "--model", "m1"),
			[][]string{append([]string{other}, "--provider", "p2", "--model", "m2")}, nil, nil, "p1", "m1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pv, mv := sel(tc.lead, tc.worker, tc.rev, tc.leadFB, tc.workerFB, tc.rFB)
			if pv != tc.wantP || mv != tc.wantM {
				t.Fatalf("selector = (%q, %q), want (%q, %q)", pv, mv, tc.wantP, tc.wantM)
			}
		})
	}

	// A bare argv[0] resolves through the process PATH to the probed exe.
	pi := []string{"pi", "--provider", "p1", "--model", "m1"}
	cfg := Config{Models: p.Models{Lead: pi, Worker: pi, Reviewer: pi}}
	if pv, mv := configuredModelSelector(cfg, p.CLIToolPi, exe); pv != "p1" || mv != "m1" {
		t.Fatalf("PATH-resolved selector = (%q, %q)", pv, mv)
	}
	// The same configured pi argv is not a codex or claude selector.
	if pv, mv := configuredModelSelector(cfg, p.CLIToolCodex, exe); pv != "" || mv != "" {
		t.Fatalf("codex selector = (%q, %q), want empty", pv, mv)
	}
	// A different probed executable (e.g. another pi install named by
	// cli_paths) does not inherit this selector.
	renamed := filepath.Join(dir, "renamed-pi")
	writeFixtureScript(t, renamed, "#!/bin/sh\nexit 0")
	if pv, mv := configuredModelSelector(cfg, p.CLIToolPi, renamed); pv != "" || mv != "" {
		t.Fatalf("selector for a different executable = (%q, %q)", pv, mv)
	}
}

// Conflicting configured selectors never reach `pi auth check`: with no
// agreement there is no truthful selector, so the query is not invented
// and no provider/model from the configuration is sent or reported.
func TestProbeCLIConflictingSelectorsNeverQueryPi(t *testing.T) {
	dir := isolateCLIFixtureEnv(t)
	exe, log := piFixture(t, dir, "ready", 0)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := Config{
		Capacity: 1, PollSeconds: 1,
		Models: p.Models{
			Lead:     []string{exe, "--provider", "zai-coding-cn", "--model", "glm-5.3-flash"},
			Worker:   []string{exe, "--provider", "other-provider", "--model", "glm-5.3-flash"},
			Reviewer: []string{exe, "--provider", "zai-coding-cn", "--model", "glm-5.3-flash"},
		},
	}
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	if raw, err := os.ReadFile(log); err == nil {
		t.Fatalf("pi auth check was invoked despite conflicting selectors: %q", strings.TrimSpace(string(raw)))
	}
	o := toolObservation(res, p.CLIToolPi)
	if o == nil || o.Auth == nil || o.Auth.State != p.AuthUnknown || o.Auth.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("pi auth = %+v, want unknown/probe-unsupported without a truthful selector", o)
	}
	if len(modelsOf(res, p.CLIToolPi)) != 0 {
		t.Fatalf("pi models = %v, want none (empty isolated settings)", modelsOf(res, p.CLIToolPi))
	}
}

// The selector is evidence for pi only: each other CLI probes its own
// configured executable, and pi never picks up another CLI's --model.
func TestProbeCLISelectorIsNotAppliedToOtherCLIs(t *testing.T) {
	dir := isolateCLIFixtureEnv(t)
	exe, log := piFixture(t, dir, "not_ready", 1)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	claudeExe := filepath.Join(dir, "claude")
	writeFixtureScript(t, claudeExe, `#!/bin/sh
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then echo '{"loggedIn":false,"authMethod":"none"}'; exit 1; fi
exit 9
`)
	codexExe := filepath.Join(dir, "codex")
	writeFixtureScript(t, codexExe, `#!/bin/sh
if [ "$1" = "login" ] && [ "$2" = "status" ]; then echo "Not logged in"; exit 1; fi
exit 9
`)
	cfg := Config{
		Capacity: 1, PollSeconds: 1,
		Models: p.Models{
			Lead:     []string{exe, "--provider", "zai-coding-cn", "--model", "glm-5.3-flash"},
			Worker:   []string{claudeExe, "--model", "claude-opus-4-1"},
			Reviewer: []string{codexExe, "--model", "gpt-5-codex"},
		},
	}
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	if raw, err := os.ReadFile(log); err != nil || !strings.Contains(string(raw), "--provider zai-coding-cn --model glm-5.3-flash") {
		t.Fatalf("pi auth check did not carry its own selector: %q, %v", raw, err)
	}
	for _, name := range []string{p.CLIToolPi, p.CLIToolClaude, p.CLIToolCodex} {
		o := toolObservation(res, name)
		if o == nil || o.Auth == nil || o.Auth.State != p.AuthMissing {
			t.Fatalf("%s auth = %+v, want missing from its own logged-out answer", name, o)
		}
	}
	joined := strings.Join(modelsOf(res, p.CLIToolPi), ",")
	if strings.Contains(joined, "claude-opus-4-1") || strings.Contains(joined, "gpt-5-codex") {
		t.Fatalf("pi models picked up another CLI's configured model: %q", joined)
	}
}

// exitErrorOf produces a real *exec.ExitError with the given exit code by
// running a shell that exits with it.
func exitErrorOf(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("/bin/sh", "-c", "exit "+string(rune('0'+code))).Run()
	if err == nil {
		t.Fatal("expected a non-zero exit")
	}
	return err
}

// The shared exchange judges: claude's `auth status` JSON/exit contract and
// codex's single login-status judge (shared with the #1064 observation).
func TestSharedStatusExchangeJudges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh to produce a real exit error")
	}
	// claude
	if v := judgeClaudeAuthStatus(statusQueryResult{stdout: `{"loggedIn":true,"authMethod":"claude.ai"}`}); !v.concluded || !v.configured || v.authMethod != "claude.ai" {
		t.Fatalf("claude logged-in = %+v", v)
	}
	if v := judgeClaudeAuthStatus(statusQueryResult{stdout: `{"loggedIn":false,"authMethod":"none"}`, err: exitErrorOf(t, 1)}); !v.concluded || v.configured {
		t.Fatalf("claude logged-out = %+v", v)
	}
	// A killed query whose stdout happens to look like a valid answer must
	// not conclude (the child's pipes closed on kill, partial output stays).
	if v := judgeClaudeAuthStatus(statusQueryResult{stdout: `{"loggedIn":true,"authMethod":"claude.ai"}`, attemptErr: context.DeadlineExceeded}); v.concluded {
		t.Fatalf("claude killed by bound concluded: %+v", v)
	}
	if v := judgeClaudeAuthStatus(statusQueryResult{stdout: `{"loggedIn":true,"authMethod":"claude.ai"}`, stdoutOverflow: true}); v.concluded {
		t.Fatalf("claude overflow concluded: %+v", v)
	}
	if v := judgeClaudeAuthStatus(statusQueryResult{stdout: `{"loggedIn":true,"authMethod":"bogus"}`}); v.concluded {
		t.Fatalf("claude undocumented authMethod concluded: %+v", v)
	}
	if v := judgeClaudeAuthStatus(statusQueryResult{stdout: `{"loggedIn":true,"authMethod":"claude.ai"}`, err: exitErrorOf(t, 1)}); v.concluded {
		t.Fatalf("claude contradictory JSON/exit concluded: %+v", v)
	}
	// codex: the single judge behind probeCodexLogin and the metadata probe.
	failed := p.ModelLoginCapability{ID: "openai", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed}
	if got := loginStatusCapability(statusExchange{stdout: "Logged in using ChatGPT"}); got.State != p.CapabilityReady {
		t.Fatalf("codex logged in = %+v", got)
	}
	if got := loginStatusCapability(statusExchange{stderr: "Logged in"}); got.State != p.CapabilityReady {
		t.Fatalf("codex stderr logged in = %+v", got)
	}
	if got := loginStatusCapability(statusExchange{stdout: "Not logged in"}); got.State != failed.State || got.Reason != failed.Reason {
		t.Fatalf("codex not-logged-in at exit 0 = %+v, want untrusted", got)
	}
	if got := loginStatusCapability(statusExchange{stderr: "Not logged in", err: exitErrorOf(t, 1)}); got.State != p.CapabilityUnavailable {
		t.Fatalf("codex not-logged-in exit 1 = %+v", got)
	}
	if got := loginStatusCapability(statusExchange{stdout: "Logged in", stdoutOverflow: true}); got.State != failed.State {
		t.Fatalf("codex overflow = %+v", got)
	}
	// The metadata probe maps the shared observation's ready/unavailable/unknown.
	if a := mapLoginToAuth(p.ModelLoginCapability{State: p.CapabilityReady}); a.State != p.AuthConfigured {
		t.Fatalf("ready → %+v", a)
	}
	if a := mapLoginToAuth(p.ModelLoginCapability{State: p.CapabilityUnavailable}); a.State != p.AuthMissing {
		t.Fatalf("unavailable → %+v", a)
	}
	if a := mapLoginToAuth(failed); a.State != p.AuthUnknown || a.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("unknown → %+v", a)
	}
}
