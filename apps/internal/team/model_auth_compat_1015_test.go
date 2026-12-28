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
//   - env-backed logins (ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN,
//     CLAUDE_CODE_OAUTH_TOKEN, ambient OPENAI_API_KEY) are no longer
//     inherited: passing them in the model environment would hand the
//     credentials to the CLI's native Bash tool and hooks, which the
//     invariant "model auth material stays with its identity" forbids. The
//     supported per-identity mechanism for key-based logins is the CLI's
//     own provisioned configuration (e.g. Claude settings.json
//     apiKeyHelper, Pi auth.json, Codex auth.json), which stays inside the
//     private state directory;
//   - the CLI's native shell child (Bash tool) inherits the same filtered
//     environment: no provider credential, no host variable;
//   - real Git keeps executing with its configured identity through the
//     trusted-command boundary (scrubEnv), which keeps the host Git
//     configuration by design.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
)

// fakeModelCLI writes a fake model CLI that dumps its own environment and
// the environment of a native shell child (the CLI's Bash tool) into the
// two dump paths given as arguments, simulating a CLI that logs in from
// its state directory and then spawns project scripts.
func fakeModelCLI(t *testing.T) string {
	t.Helper()
	cli := filepath.Join(t.TempDir(), "fake-cli")
	const script = `#!/bin/sh
env | sort > "$1"
sh -c 'env | sort' > "$2"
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
	if !dumpContains(t, path, label, "HOME="+filepath.Join(teamDir, "home", "worker-1")) {
		data, _ := os.ReadFile(path)
		t.Fatalf("%s does not see the managed identity home; dump:\n%s", label, data)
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
	argv := []string{cli, modelDump, childDump}
	var out bytes.Buffer
	if _, err := runModelIsolatedMode(t.Context(), argv, argv, tm.dir, "", env,
		[]string{"CLICKVIBE_MCP=http://127.0.0.1:1/mcp", "CLICKVIBE_TOOLS=[]"},
		&out, nil, nil, nil, nil, false); err != nil {
		t.Fatalf("runModelIsolatedMode: %v", err)
	}
	return modelDump, childDump, tm.dir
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

	if _, _, err := provisionCLI(nativeCLICodex, func() (string, error) {
		return "", os.ErrNotExist
	}); !os.IsNotExist(err) {
		t.Fatalf("provisionCLI probe: %v", err)
	}
	tm := &team{dir: t.TempDir()}
	key, state, err := privateCLI(tm.dir, []string{"codex", "exec"})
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
	t.Setenv("HOST_UNRELATED", "unrelated")

	tm := &team{dir: t.TempDir()}
	key, state, err := privateCLI(tm.dir, []string{"claude", "-p"})
	if err != nil {
		t.Fatalf("privateCLI: %v", err)
	}
	if key != "CLAUDE_CONFIG_DIR" {
		t.Fatalf("state key = %q, want CLAUDE_CONFIG_DIR", key)
	}
	for _, name := range []string{".credentials.json", "settings.json"} {
		data, err := os.ReadFile(filepath.Join(state, name))
		if err != nil || len(data) == 0 {
			t.Fatalf("provisioned %s: %q %v", name, data, err)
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
	cli := fakeModelCLI(t)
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
	key, state, err := privateCLI(tm.dir, []string{"codex", "exec"})
	if err != nil {
		t.Fatalf("privateCLI: %v", err)
	}
	env = append(env, key+"="+state)
	tmp := envValue(env, "TMPDIR")
	modelDump := filepath.Join(tmp, "model-env")
	childDump := filepath.Join(tmp, "child-env")
	argv := []string{cli, modelDump, childDump}
	var out bytes.Buffer
	if _, err := runModelIsolatedMode(t.Context(), argv, argv, tm.dir, "", env,
		[]string{"CLICKVIBE_MCP=http://127.0.0.1:1/mcp", "CLICKVIBE_TOOLS=[]"},
		&out, nil, nil, nil, nil, false); err != nil {
		t.Fatalf("runModelIsolatedMode inside the real sandbox: %v", err)
	}
	assertCompatEnv(t, modelDump, "sandboxed model process", key, state, tm.dir)
	assertCompatEnv(t, childDump, "sandboxed shell child", key, state, tm.dir)
	if auth, err := os.ReadFile(filepath.Join(state, "auth.json")); err != nil || !strings.Contains(string(auth), "fake-key-1015") {
		t.Fatalf("provisioned auth not usable inside the sandbox: %q %v", auth, err)
	}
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
