//go:build darwin || linux

package team

// Model-auth and Git launch compatibility for the managed process
// environment (#1015). The member model launch switched its base
// environment from scrubEnv (everything except the Runner's own
// credentials) to the allowlisted procBaseEnv, so this file proves with
// real subprocesses that the supported documented logins still work:
//
//   - Codex file login in CODEX_HOME and Claude file login in
//     CLAUDE_CONFIG_DIR: provisionCLI copies the manifest entries into the
//     identity's private state directory and the launch carries only that
//     directory's override variable;
//   - env-backed logins (ANTHROPIC_API_KEY, OPENAI_API_KEY, and the
//     other documented provider API-key variables) are no longer inherited:
//     passing them in the model environment would hand the credentials to
//     the CLI's own shell tool and hooks, which the invariant "model auth
//     material stays with its identity" forbids. The supported per-identity
//     mechanism is procenv.ProvisionEnvLogin, called inside provisionCLI —
//     the one authoritative fresh-state boundary shared by ephemeral
//     launches and member native-session generations — which maps a
//     documented environment login into the private state directory
//     through the CLI's own native file/helper login (Codex auth.json,
//     Claude settings.json apiKeyHelper, Pi auth.json for the provider the
//     launch argv names) whenever the provisioned state carries no file
//     login of its own;
//   - the fixture subprocess shell (a stand-in: it is not the CLI-native
//     Bash tool, it only proves what a native shell child would inherit)
//     inherits the same filtered environment: no provider credential, no
//     host variable; where the test asserts usable auth it reads it from
//     the subprocess itself, not only from the host side;
//   - real Git keeps executing with its configured identity through the
//     trusted-command boundary (scrubEnv), which keeps the host Git
//     configuration by design.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
)

// fakeModelCLI writes a fake model CLI that dumps its own environment,
// the environment of a fixture subprocess shell, and a state file read
// inside the process into the dump paths given as arguments. The shell
// child is a stand-in for the CLI's own shell tool: it proves what a
// native child environment would contain, not the CLI itself.
func fakeModelCLI(t *testing.T) string {
	t.Helper()
	cli := filepath.Join(t.TempDir(), "fake-cli")
	const script = `#!/bin/sh
env | sort > "$1"
sh -c 'env | sort' > "$2"
cat "$3" > "$4" 2>/dev/null || :
`
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return cli
}

func dumpContains(t *testing.T, path, label, want string) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: read dump: %v", label, err)
	}
	return strings.Contains(string(data), want+"\n")
}

// assertCompatEnv checks one environment dump (the model process itself or
// its native shell child) for the compatibility contract.
func assertCompatEnv(t *testing.T, path, label, stateKey, state, teamDir string) {
	t.Helper()
	for _, leak := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
		"OPENAI_API_KEY", "HOST_UNRELATED", "CV_SERVER_TOKEN", "FEISHU_APP_SECRET",
	} {
		if dumpContains(t, path, label, leak+"=") {
			t.Fatalf("%s inherited credential or host variable %s", label, leak)
		}
	}
	if !dumpContains(t, path, label, stateKey+"="+state) {
		t.Fatalf("%s does not see its private CLI state %s=%s", label, stateKey, state)
	}
	home := filepath.Join(teamDir, "home", "worker-1")
	if runtime.GOOS == "linux" {
		home = "/home/worker-1"
	}
	if !dumpContains(t, path, label, "HOME="+home) {
		t.Fatalf("%s does not see the managed identity home %s", label, home)
	}
	if !dumpContains(t, path, label, "CLICKVIBE_MCP=http://127.0.0.1:1/mcp") {
		t.Fatalf("%s does not see the tool endpoint", label)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && k == "PATH" {
			for _, dir := range filepath.SplitList(v) {
				if !filepath.IsAbs(dir) {
					t.Fatalf("%s PATH carries a non-absolute entry %q", label, dir)
				}
			}
		}
	}
}

func launchFakeMemberModel(t *testing.T, cli, stateKey, state string) (string, string, string) {
	t.Helper()
	sandboxtest.SetStandin(t, &fsboxToolPath)
	tm := &team{dir: t.TempDir()}
	env, err := tm.memberEnv(&member{id: "worker-1"})
	if err != nil {
		t.Fatalf("memberEnv: %v", err)
	}
	env = append(env, stateKey+"="+state)

	tmp := envValue(env, "TMPDIR")
	modelDump := filepath.Join(tmp, "model-env")
	childDump := filepath.Join(tmp, "child-env")
	authDump := filepath.Join(tmp, "state-auth")
	argv := []string{cli, modelDump, childDump, filepath.Join(state, "auth.json"), authDump}
	var out bytes.Buffer
	if _, err := runModelIsolatedMode(t.Context(), argv, argv, tm.dir, "", env,
		[]string{"CLICKVIBE_MCP=http://127.0.0.1:1/mcp", "CLICKVIBE_TOOLS=[]"},
		&out, nil, nil, nil, nil, false); err != nil {
		t.Fatalf("runModelIsolatedMode: %v", err)
	}
	return modelDump, childDump, tm.dir
}

// assertAuthUsableFromSubprocess reads the state auth file the fixture
// process itself read at runtime, so usable auth is proven from inside the
// launched process, not only from the host side.
func assertAuthUsableFromSubprocess(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), want) {
		t.Fatalf("the launched process could not read its provisioned auth (%q): %q %v", path, data, err)
	}
}

// TestMemberModelLaunchCodexEnvKeyLogin: a Codex identity whose login is
// the documented OPENAI_API_KEY environment variable keeps working — the
// variable is mapped into the fresh private state auth.json through the
// CLI's native file login, the launched process and its fixture subprocess
// shell read the usable key from there, and the credential itself never
// appears in any process environment.
func TestMemberModelLaunchCodexEnvKeyLogin(t *testing.T) {
	// Isolate the host Codex state: an existing host auth.json file login
	// (OAuth or API key) correctly governs over the env mapping.
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "synthetic-key-envlogin-1015")
	t.Setenv("ANTHROPIC_API_KEY", "ambient-anthropic")
	t.Setenv("HOST_UNRELATED", "unrelated")

	cli := fakeModelCLI(t)
	tm := &team{dir: t.TempDir()}
	key, state, _, err := privateCLI(tm.dir, []string{"codex", "exec"})
	if err != nil {
		t.Fatalf("privateCLI: %v", err)
	}
	// The mapping happened inside privateCLI at the shared state boundary;
	// the fresh state already carries the provisioned file login.
	if _, err := os.Stat(filepath.Join(state, "auth.json")); err != nil {
		t.Fatalf("provisioned env-login auth.json: %v", err)
	}
	modelDump, childDump, launchDir := launchFakeMemberModel(t, cli, key, state)
	assertCompatEnv(t, modelDump, "model process", key, state, launchDir)
	assertCompatEnv(t, childDump, "fixture subprocess shell", key, state, launchDir)
	assertAuthUsableFromSubprocess(t, filepath.Join(envValue(readEnvDump(t, modelDump), "TMPDIR"), "state-auth"), "synthetic-key-envlogin-1015")
}

// TestMemberModelLaunchClaudeEnvKeyLogin: a Claude identity whose login is
// the documented ANTHROPIC_API_KEY environment variable keeps working —
// the key is mapped into the fresh private state as the CLI's native
// apiKeyHelper configuration, and the fixture subprocess shell executing
// the helper yields the key while no environment carries the credential.
func TestMemberModelLaunchClaudeEnvKeyLogin(t *testing.T) {
	// Isolate the host Claude state with a settings.json that carries other
	// configuration but no login of its own: the mixed real-world case the
	// augmentation must serve without touching the host file.
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"model":"claude-x","hooks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	// Isolate the documented ambient gateway/profile variables: this test's
	// own synthetic ANTHROPIC_API_KEY must be the only credential source in
	// sessions carrying a gateway login (the shape #1015 keeps compatible).
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-envlogin-1015")
	// ANTHROPIC_AUTH_TOKEN is deliberately cleared above: it now governs the login
	// kind and, without ANTHROPIC_BASE_URL routing, fails closed instead of
	// mapping the API key (procenv routing tests cover that rule).
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "ambient-oauth")
	t.Setenv("HOST_UNRELATED", "unrelated")

	cli := fakeModelCLI(t)
	tm := &team{dir: t.TempDir()}
	key, state, _, err := privateCLI(tm.dir, []string{"claude", "-p"})
	if err != nil {
		t.Fatalf("privateCLI: %v", err)
	}
	var settings struct {
		APIKeyHelper string `json:"apiKeyHelper"`
	}
	data, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil || json.Unmarshal(data, &settings) != nil || settings.APIKeyHelper == "" {
		t.Fatalf("provisioned settings.json: %q %v", data, err)
	}
	modelDump, childDump, launchDir := launchFakeMemberModel(t, cli, key, state)
	assertCompatEnv(t, modelDump, "model process", key, state, launchDir)
	assertCompatEnv(t, childDump, "fixture subprocess shell", key, state, launchDir)
	// The helper mechanism the CLI itself uses: executed as a real shell
	// command with the launch environment, it yields the key — the settings
	// value is a quoted shell command, so a state path with spaces works.
	helper := exec.Command("sh", "-c", settings.APIKeyHelper)
	helper.Env = append(os.Environ(), key+"="+state)
	out, err := helper.Output()
	if err != nil || !strings.Contains(string(out), "synthetic-anthropic-envlogin-1015") {
		// The helper output is credential material: report shape, not value.
		t.Fatalf("apiKeyHelper output unusable: len=%d err=%v", len(out), err)
	}
	// The mixed case never mutates the host configuration: the host
	// settings.json keeps its original content (the private entry was an
	// augmented copy, provisioning is per-launch).
	host, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if err != nil || string(host) != `{"model":"claude-x","hooks":{}}` {
		t.Fatalf("host settings.json was touched: %q %v", host, err)
	}
}

// TestMemberModelLaunchPiEnvKeyLogin: a Pi identity whose login is the
// documented ANTHROPIC_API_KEY environment variable keeps working — the
// variable is mapped into the fresh private state auth.json through the
// CLI's native auth store, and the launched process reads the usable key
// from there without any environment carrying the credential.
func TestMemberModelLaunchPiEnvKeyLogin(t *testing.T) {
	// Isolate the host Pi state: the private provisioning links whatever
	// PI_CODING_AGENT_DIR points at, and a host file login would govern.
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-pi-envlogin-1015")
	t.Setenv("OPENAI_API_KEY", "ambient-openai")
	t.Setenv("HOST_UNRELATED", "unrelated")

	cli := fakeModelCLI(t)
	tm := &team{dir: t.TempDir()}
	// Pi maps only the provider this launch argv itself names; the ambient
	// OPENAI_API_KEY is a dormant credential for this identity.
	key, state, _, err := privateCLI(tm.dir, []string{"pi", "-p", "--provider", "anthropic", "--model", "anthropic/claude-sonnet-4"})
	if err != nil {
		t.Fatalf("privateCLI: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(state, "auth.json"))
	if err != nil || !strings.Contains(string(data), "synthetic-pi-envlogin-1015") {
		t.Fatalf("provisioned pi auth.json: %q %v", data, err)
	}
	if strings.Contains(string(data), "ambient-openai") {
		t.Fatalf("a dormant host credential entered the Pi identity: %q", data)
	}
	modelDump, childDump, launchDir := launchFakeMemberModel(t, cli, key, state)
	assertCompatEnv(t, modelDump, "model process", key, state, launchDir)
	assertCompatEnv(t, childDump, "fixture subprocess shell", key, state, launchDir)
	assertAuthUsableFromSubprocess(t, filepath.Join(envValue(readEnvDump(t, modelDump), "TMPDIR"), "state-auth"), "synthetic-pi-envlogin-1015")
}

func readEnvDump(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("env dump: %v", err)
	}
	return strings.Split(string(data), "\n")
}

// TestMemberModelLaunchCodexFileLogin: a Codex identity logs in from its
// provisioned private auth.json; neither the model process nor its native
// shell child sees a provider credential or a host variable, and the host
// state directory is never overridden in place.
func TestMemberModelLaunchCodexFileLogin(t *testing.T) {
	cli := fakeModelCLI(t)
	hostState := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostState, "auth.json"), []byte(`{"OPENAI_API_KEY":"fake-key-1015"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", hostState)
	// Ambient provider and host credentials that scrubEnv used to inherit.
	t.Setenv("ANTHROPIC_API_KEY", "ambient-anthropic")
	t.Setenv("OPENAI_API_KEY", "ambient-openai")
	t.Setenv("HOST_UNRELATED", "unrelated")

	if _, _, _, err := provisionCLI(nativeCLICodex, nil, func() (string, error) {
		return "", os.ErrNotExist
	}); !os.IsNotExist(err) {
		t.Fatalf("provisionCLI probe: %v", err)
	}
	tm := &team{dir: t.TempDir()}
	key, state, _, err := privateCLI(tm.dir, []string{"codex", "exec"})
	if err != nil {
		t.Fatalf("privateCLI: %v", err)
	}
	if key != "CODEX_HOME" {
		t.Fatalf("state key = %q, want CODEX_HOME", key)
	}
	auth, err := os.ReadFile(filepath.Join(state, "auth.json"))
	if err != nil || !strings.Contains(string(auth), "fake-key-1015") {
		t.Fatalf("provisioned auth.json: %q %v", auth, err)
	}
	if err := os.WriteFile(filepath.Join(hostState, "auth.json"), []byte(`{"OPENAI_API_KEY":"host-changed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	modelDump, childDump, launchDir := launchFakeMemberModel(t, cli, key, state)
	assertCompatEnv(t, modelDump, "model process", key, state, launchDir)
	assertCompatEnv(t, childDump, "native shell child", key, state, launchDir)
	// Unix provisioning links the manifest entries, so a host-side auth
	// refresh stays visible to the provisioned identity (the documented
	// session-lifecycle behaviour); the launch must not rewrite the file.
	kept, err := os.ReadFile(filepath.Join(state, "auth.json"))
	if err != nil || string(kept) != `{"OPENAI_API_KEY":"host-changed"}` {
		t.Fatalf("private state lost the link semantics: %q %v", kept, err)
	}
	host, err := os.ReadFile(filepath.Join(hostState, "auth.json"))
	if err != nil || string(host) != `{"OPENAI_API_KEY":"host-changed"}` {
		t.Fatalf("host auth.json was touched: %q %v", host, err)
	}
}

// TestMemberModelLaunchClaudeConfigDirLogin: a Claude identity logs in
// from its provisioned private config directory (the file-backed login:
// .credentials.json plus settings.json); the launch carries only
// CLAUDE_CONFIG_DIR and no Claude provider credential variable.
func TestMemberModelLaunchClaudeConfigDirLogin(t *testing.T) {
	cli := fakeModelCLI(t)
	home := t.TempDir()
	hostState := filepath.Join(home, ".claude")
	if err := os.MkdirAll(hostState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostState, ".credentials.json"), []byte(`{"claudeAiOauth":"fake-oauth-1015"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostState, "settings.json"), []byte(`{"apiKeyHelper":"helper.sh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "ambient-oauth")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "ambient-auth-token")
	// The token above is deliberately unrouteable: clear the ambient routing
	// and profile variables so a session carrying a gateway login (the shape
	// #1015 keeps compatible) cannot turn it into a mapped gateway login or
	// divert the private state away from the host CLAUDE_CONFIG_DIR case.
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("HOST_UNRELATED", "unrelated")

	tm := &team{dir: t.TempDir()}
	key, state, _, err := privateCLI(tm.dir, []string{"claude", "-p"})
	if err != nil {
		t.Fatalf("privateCLI: %v", err)
	}
	if key != "CLAUDE_CONFIG_DIR" {
		t.Fatalf("state key = %q, want CLAUDE_CONFIG_DIR", key)
	}
	for _, name := range []string{".credentials.json", "settings.json"} {
		data, err := os.ReadFile(filepath.Join(state, name))
		if err != nil || len(data) == 0 {
			// Provisioned auth material must not appear in test output.
			t.Fatalf("provisioned %s: len=%d err=%v", name, len(data), err)
		}
	}
	modelDump, childDump, launchDir := launchFakeMemberModel(t, cli, key, state)
	assertCompatEnv(t, modelDump, "model process", key, state, launchDir)
	assertCompatEnv(t, childDump, "native shell child", key, state, launchDir)
}

// TestPrivateGitRealConfiguredExecution: real Git keeps executing with its
// configured identity through the trusted-command boundary — a commit in a
// prepared private clone succeeds and carries the retained identity.
func TestPrivateGitRealConfiguredExecution(t *testing.T) {
	sandboxtest.SetStandin(t, &fsboxToolPath)
	repo := initRepo(t)
	wt := t.TempDir()
	if _, err := runCmd(t.Context(), []string{"git", "clone", "--no-hardlinks", repo, wt}, "", ""); err != nil {
		t.Fatalf("clone: %v", err)
	}
	if err := preservePrivateIdentity(t.Context(), repo, wt); err != nil {
		t.Fatalf("preservePrivateIdentity: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "auth-sample.txt"), []byte("no secrets, sample data only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := privateGit(t.Context(), wt, "", "add", "auth-sample.txt"); err != nil {
		t.Fatalf("private git add: %v", err)
	}
	if _, err := privateGit(t.Context(), wt, "", "-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "commit", "-m", "sample"); err != nil {
		t.Fatalf("private git commit: %v", err)
	}
	out, err := privateGit(t.Context(), wt, "", "log", "-1", "--format=%an <%ae> %s")
	if err != nil {
		t.Fatalf("private git log: %v", err)
	}
	if !strings.Contains(out, "clickvibe") || !strings.Contains(out, "sample") {
		t.Fatalf("commit identity or message wrong: %q", out)
	}
	// Ambient Git credential entry points stay out of the sandboxed git
	// process: a host askpass must not travel into a private git run.
	t.Setenv("GIT_ASKPASS", "/nonexistent/askpass-1015")
	if _, err := privateGit(t.Context(), wt, "", "status", "--short"); err != nil {
		t.Fatalf("private git status with ambient askpass env: %v", err)
	}
}

// TestMemberModelLaunchInsideRealSandbox: the same fake Codex member
// launch through the platform boundary (Linux bubblewrap / macOS
// sandbox-exec) — the provisioned auth material and the managed
// directories stay usable while the sandbox is actually applied. Skipped
// only when the host lacks the sandbox executable.
func TestMemberModelLaunchInsideRealSandbox(t *testing.T) {
	if err := checkSandboxExecutable(fsboxToolPath); err != nil {
		t.Skipf("sandbox executable unavailable: %v", err)
	}
	fixture := fakeModelCLI(t)
	cli := filepath.Join(filepath.Dir(fixture), "codex")
	if err := os.Rename(fixture, cli); err != nil {
		t.Fatal(err)
	}
	hostState := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostState, "auth.json"), []byte(`{"OPENAI_API_KEY":"fake-key-1015"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", hostState)
	t.Setenv("ANTHROPIC_API_KEY", "ambient-anthropic")
	t.Setenv("HOST_UNRELATED", "unrelated")

	tm := &team{dir: t.TempDir()}
	env, err := tm.memberEnv(&member{id: "worker-1"})
	if err != nil {
		t.Fatalf("memberEnv: %v", err)
	}
	key, state, _, err := privateCLI(tm.dir, []string{"codex", "exec"})
	if err != nil {
		t.Fatalf("privateCLI: %v", err)
	}
	env = append(env, key+"="+state)
	tmp := envValue(env, "TMPDIR")
	modelDump := filepath.Join(tmp, "model-env")
	childDump := filepath.Join(tmp, "child-env")
	authDump := filepath.Join(tmp, "state-auth")
	argv := []string{cli, modelDump, childDump, filepath.Join(state, "auth.json"), authDump}
	var out bytes.Buffer
	if _, err := runModelIsolatedMode(t.Context(), argv, argv, tm.dir, "", env,
		[]string{"CLICKVIBE_MCP=http://127.0.0.1:1/mcp", "CLICKVIBE_TOOLS=[]"},
		&out, nil, nil, nil, nil, false); err != nil {
		t.Fatalf("runModelIsolatedMode inside the real sandbox: %v", err)
	}
	assertCompatEnv(t, modelDump, "sandboxed model process", key, state, tm.dir)
	assertCompatEnv(t, childDump, "sandboxed shell child", key, state, tm.dir)
	// Usable auth is proven from inside the sandboxed process: it read its
	// provisioned auth at runtime.
	assertAuthUsableFromSubprocess(t, authDump, "fake-key-1015")
}

// TestRealSandboxActuallyContainsWrites: the same launch that succeeded in
// TestMemberModelLaunchInsideRealSandbox must fail to write outside its
// writable set — writing into the read-only working directory proves the
// platform boundary was actually applied, not a pass-through stand-in.
func TestRealSandboxActuallyContainsWrites(t *testing.T) {
	if err := checkSandboxExecutable(fsboxToolPath); err != nil {
		t.Skipf("sandbox executable unavailable: %v", err)
	}
	esc := filepath.Join(t.TempDir(), "escape")
	cli := filepath.Join(t.TempDir(), "escape-cli")
	const script = `#!/bin/sh
touch "$1"
`
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tm := &team{dir: t.TempDir()}
	env, err := tm.memberEnv(&member{id: "worker-1"})
	if err != nil {
		t.Fatalf("memberEnv: %v", err)
	}
	argv := []string{cli, esc}
	// The escape target is outside every writable directory; inside the
	// real sandbox the launch fails and the file never appears.
	if _, err := runModelIsolatedMode(t.Context(), argv, argv, tm.dir, "", env, nil, nil, nil, nil, nil, nil, false); err == nil {
		if _, serr := os.Stat(esc); serr == nil {
			t.Fatalf("the escape file was created: the platform boundary did not contain the write")
		}
	}
	if _, serr := os.Stat(esc); serr == nil {
		t.Fatalf("escape file exists after the run")
	}
}
