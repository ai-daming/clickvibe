package node

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fakeCLI builds an executable shell script with the given body and
// returns its path. Used to observe the CLIs' own status queries end to
// end without any real CLI or model invocation.
func fakeCLI(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixtures are Unix-only")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "fakecli.sh")
	script := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func writeMetaFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProbeCLIMetadataRefusesUnknownCLI(t *testing.T) {
	auth, models := probeCLIModelMetadata(context.Background(), "other", "whatever")
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("unknown cli auth = %+v", auth)
	}
	if len(models) != 0 {
		t.Fatalf("unknown cli models = %v", models)
	}
}

// The documented `claude auth status` contract: JSON loggedIn/authMethod on
// stdout, exit 0 logged in, exit 1 not logged in. The model list carries the
// configured/known identifiers only under an Anthropic first-party context.
func TestProbeClaudeMetadataAuthStatusAndModels(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	// A credential-shaped environment variable whose value must never
	// surface as a model, even when a settings model field repeats it.
	t.Setenv("ANTHROPIC_API_KEY", "shortcred95")

	executable := fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = status ] && [ "$#" -eq 2 ]; then
  printf '{"loggedIn":true,"authMethod":"claude.ai","configDirectory":"/x"}\n'
  exit 0
fi
echo "unsupported arguments: $*" >&2
exit 9`)

	ctx := context.Background()

	// Logged-in first-party context with a configured model and env model
	// names: settings model, documented env model keys, the Runner's
	// configured model and the bare family aliases (sonnet, opus) are
	// reported; entitlement-bearing aliases are never inferred.
	writeMetaFile(t, dir, "settings.json", `{
	  "model": "claude-sonnet-4-5",
	  "env": {"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-4-6", "ANTHROPIC_API_KEY": "shortcred95"}
	}`)
	auth, models := probeClaudeMetadata(ctx, executable, "claude-opus-4-1")
	if auth.State != p.AuthConfigured || auth.Reason != "" {
		t.Fatalf("logged-in auth = %+v", auth)
	}
	joined := strings.Join(models, ",")
	for _, want := range []string{"claude-sonnet-4-5", "claude-opus-4-6", "claude-opus-4-1", "sonnet", "opus"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("models %v missing %q", models, want)
		}
	}
	// Extended/paid-plan and tier aliases assume an entitlement this probe
	// cannot observe; they are never reported on inference alone.
	for _, unwanted := range []string{"haiku", "default", "best", "fable", "opusplan", "sonnet[1m]", "opus[1m]"} {
		for _, have := range models {
			if have == unwanted {
				t.Fatalf("models %v must not infer entitlement alias %q", models, unwanted)
			}
		}
	}
	if len(models) != 5 {
		t.Fatalf("models = %v, want exactly the 3 configured identifiers and sonnet, opus", models)
	}
	if strings.Contains(joined, "shortcred95") {
		t.Fatalf("credential value leaked into models %v", models)
	}

	// The documented logged-out answer (exit 1, authMethod none) is missing.
	executable = fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = status ] && [ "$#" -eq 2 ]; then
  printf '{"loggedIn":false,"authMethod":"none"}\n'
  exit 1
fi
exit 9`)
	auth, _ = probeClaudeMetadata(ctx, executable, "")
	if auth.State != p.AuthMissing {
		t.Fatalf("logged-out auth = %+v", auth)
	}

	// A third-party provider context keeps the configured identifiers but
	// never claims the Anthropic-only alias table.
	writeMetaFile(t, dir, "settings.json", `{"model":"glm-5.3-flash","env":{"ANTHROPIC_BASE_URL":"https://api.example.com/v1"}}`)
	executable = fakeCLI(t, `printf '{"loggedIn":true,"authMethod":"third_party"}\n'; exit 0`)
	_, models = probeClaudeMetadata(ctx, executable, "")
	if joined := strings.Join(models, ","); joined != "glm-5.3-flash" {
		t.Fatalf("third-party models = %v, want only the configured model", models)
	}
}

func TestProbeClaudeMetadataOlderCLIUnsupportedFallsBackToConfigEvidence(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_OAUTH_TOKEN", "")
	ctx := context.Background()

	// An older CLI that has no `auth status` subcommand prints non-JSON
	// (help or error text) and exits with a different code: the binary's
	// answer is never parsed into a conclusion.
	older := fakeCLI(t, `echo "unknown command: auth status"; exit 1`)

	// A credential of another tool (any credential-shaped variable that is
	// not a documented Claude credential) is not Claude evidence.
	t.Setenv("GITHUB_TOKEN", "unrelated-tool-token")

	// No independent config evidence: stays unknown (never missing), and
	// no model or alias is guessed.
	auth, models := probeClaudeMetadata(ctx, older, "")
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("older cli without evidence auth = %+v", auth)
	}
	if len(models) != 0 {
		t.Fatalf("older cli without evidence models = %v", models)
	}

	// Independent config evidence — the credential file's presence (a
	// stat, its content never read) — concludes configured.
	writeMetaFile(t, dir, ".credentials.json", `{"sensitive":"value"}`)
	auth, _ = probeClaudeMetadata(ctx, older, "")
	if auth.State != p.AuthConfigured {
		t.Fatalf("older cli with credential file auth = %+v", auth)
	}

	// Independent config evidence — a configured credential env variable.
	if err := os.Remove(filepath.Join(dir, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "configured-key-value")
	auth, _ = probeClaudeMetadata(ctx, older, "")
	if auth.State != p.AuthConfigured {
		t.Fatalf("older cli with credential env auth = %+v", auth)
	}
}

func TestProbeClaudeMetadataRejectsContradictoryAndMalformedAnswers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	ctx := context.Background()

	// Exit 0 but JSON says logged out, or an unrecognized/authMethod none
	// on exit 0, or garbage on stdout, are contradictions: unknown.
	for _, body := range []string{
		`printf '{"loggedIn":false,"authMethod":"none"}\n'; exit 0`,
		`printf '{"loggedIn":true,"authMethod":"none"}\n'; exit 0`,
		`printf '{"loggedIn":true,"authMethod":"claude.ai"}\n'; exit 1`,
		`printf 'not json at all\n'; exit 0`,
		`printf '{"loggedIn":true,"authMethod":"claude.ai"}\n'; exit 3`,
		`echo "logged in" >&2; exit 0`,
	} {
		executable := fakeCLI(t, body)
		auth, models := probeClaudeMetadata(ctx, executable, "")
		if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("body %q auth = %+v", body, auth)
		}
		if len(models) != 0 {
			t.Fatalf("body %q models = %v", body, models)
		}
	}
}

// A settings model field carrying a credential-shaped value, or a known
// credential value, is never reported.
func TestProbeClaudeMetadataScreensKnownCredentialValues(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("ANTHROPIC_API_KEY", "shortcred95")
	ctx := context.Background()

	executable := fakeCLI(t, `printf '{"loggedIn":true,"authMethod":"claude.ai"}\n'; exit 0`)
	for _, model := range []string{
		"sk-abcdefghijklmnopqrs0123456789ABCDEF",
		"shortcred95",
		"0123456789abcdef0123456789abcdef",
		"YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU2Nzg5",
	} {
		writeMetaFile(t, dir, "settings.json", `{"model":"`+model+`"}`)
		_, models := probeClaudeMetadata(ctx, executable, "")
		if containsModel(models, model) {
			t.Fatalf("credential-shaped model %q leaked: %v", model, models)
		}
	}
}

// The codex contract: `codex login status` judged as in #1064, the
// config.toml top-level model and the documented models_cache.json
// `slug` identifiers (a display name is never a model ID).
func TestProbeCodexMetadataConfigCacheAndLoginStatus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("OPENAI_API_KEY", "shortcred95")
	ctx := context.Background()

	writeMetaFile(t, dir, "config.toml", "model = \"gpt-5.2-codex\"\n\n[profiles.fast]\nmodel = \"gpt-5-mini\"\n")
	writeMetaFile(t, dir, "models_cache.json", `{"fetched_at":"2026-01-01T00:00:00Z","etag":"x","models":[
	  {"slug":"gpt-5.2","display_name":"GPT 5.2 Display"},
	  {"slug":"openai/gpt-5-mini","display_name":"Should Not Appear"},
	  {"display_name":"display-only-name"}
	]}`)
	writeMetaFile(t, dir, "auth.json", `{"OPENAI_API_KEY":"shortcred95","tokens":{"access_token":"acc-tok-123","refresh_token":"ref-tok-456"}}`)

	// A CLI that answers "logged in" concludes configured through the
	// existing judged status query; the fixture enforces the documented
	// `login status` argv.
	executable := fakeCLI(t, `if [ "$1" = login ] && [ "$2" = status ] && [ "$#" -eq 2 ]; then
  echo "Logged in as foo@example.com" >&2; exit 0
fi
exit 9`)
	auth, models := probeCodexMetadata(ctx, executable, "gpt-5.1")
	if auth.State != p.AuthConfigured {
		t.Fatalf("auth = %+v", auth)
	}
	want := map[string]bool{"gpt-5.2-codex": true, "gpt-5.2": true, "openai/gpt-5-mini": true, "gpt-5.1": true}
	if len(models) != len(want) {
		t.Fatalf("models = %v", models)
	}
	for _, m := range models {
		if !want[m] {
			t.Fatalf("unexpected model %q in %v", m, models)
		}
	}
	joined := strings.Join(models, ",")
	if containsModel(models, "gpt-5-mini") {
		t.Fatalf("per-profile model leaked in models %v", models)
	}
	for _, never := range []string{"GPT 5.2 Display", "Should Not Appear", "display-only-name", "shortcred95", "acc-tok-123"} {
		if strings.Contains(joined, never) {
			t.Fatalf("forbidden value %q in models %v", never, models)
		}
	}

	// The CLI's explicit "not logged in" concludes missing.
	executable = fakeCLI(t, `if [ "$1" = login ] && [ "$2" = status ]; then echo "Not logged in" >&2; exit 1; fi; exit 9`)
	auth, _ = probeCodexMetadata(ctx, executable, "")
	if auth.State != p.AuthMissing {
		t.Fatalf("not-logged-in auth = %+v", auth)
	}

	// A CLI that will not start stays unknown with probe-failed.
	auth, _ = probeCodexMetadata(ctx, filepath.Join(dir, "does-not-exist"), "")
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("unlaunchable auth = %+v", auth)
	}

	// A malformed cache degrades to the config model only.
	writeMetaFile(t, dir, "models_cache.json", `{"models":[{"slug":`)
	if _, models = probeCodexMetadata(ctx, fakeCLI(t, `echo "Logged in" >&2; exit 0`), ""); len(models) != 1 || models[0] != "gpt-5.2-codex" {
		t.Fatalf("malformed cache models = %v", models)
	}

	// An undocumented cache shape (bare array, legacy entries key) is not
	// accepted as evidence.
	writeMetaFile(t, dir, "models_cache.json", `["gpt-5.1","gpt-5.0"]`)
	if _, models = probeCodexMetadata(ctx, fakeCLI(t, `echo "Logged in" >&2; exit 0`), ""); len(models) != 1 {
		t.Fatalf("undocumented cache shape models = %v", models)
	}
	writeMetaFile(t, dir, "models_cache.json", `{"entries":[{"id":"gpt-5.0"}]}`)
	if _, models = probeCodexMetadata(ctx, fakeCLI(t, `echo "Logged in" >&2; exit 0`), ""); len(models) != 1 {
		t.Fatalf("legacy entries shape models = %v", models)
	}
}

func TestProbeCodexMetadataScreensCredentialValuesFromSameDocument(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("OPENAI_API_KEY", "")
	ctx := context.Background()

	// A short arbitrary token that is a known credential value in the same
	// document (config.toml has no auth field; models_cache.json slugs are
	// checked against auth.json credential fields) is never reported.
	writeMetaFile(t, dir, "auth.json", `{"OPENAI_API_KEY":"shortcred95","tokens":{"access_token":"acc-tok-123"}}`)
	writeMetaFile(t, dir, "models_cache.json", `{"models":[{"slug":"shortcred95"},{"slug":"acc-tok-123"},{"slug":"gpt-5.2"}]}`)
	_, models := probeCodexMetadata(ctx, fakeCLI(t, `echo "Logged in" >&2; exit 0`), "")
	if len(models) != 1 || models[0] != "gpt-5.2" {
		t.Fatalf("credential values in cache not screened: %v", models)
	}
}

// The pi contract: `auth check` documents `--provider <provider>` or
// `--model <model>` (at least one is required; a selector-less call
// always errors). The fixture enforces that argv shape and the documented
// output vocabulary; no truthful selector means the query is never made.
func TestProbePiMetadataAuthCheckSelectorAndModels(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	ctx := context.Background()

	writeMetaFile(t, dir, "models.json", `{"providers":{
	  "zai-coding-cn":{"apiKey":"shortcred95","baseUrl":"https://api.example.com/v1","models":[
	    {"id":"glm-5.3","name":"GLM 5.3 Display"},
	    {"id":"shortcred95"},
	    {"name":"display-only-name"}
	  ]},
	  "anthropic":{"models":[{"id":"claude-sonnet-4-5"}]}
	}}`)
	writeMetaFile(t, dir, "settings.json", `{"defaultModel":"zai-coding-cn/glm-5.3","defaultProvider":"zai-coding-cn"}`)

	// Logged-in ready answer, selector passed by the composition wave;
	// the fixture fails unless both the documented subcommand and the
	// documented selector flags arrive (and never `--list-models`).
	executable := fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = check ] && [ "$3" = --provider ] && [ "$4" = zai-coding-cn ] && [ "$5" = --model ] && [ "$6" = glm-5.3-flash ] && [ "$7" = --no-refresh ] && [ "$#" -eq 7 ]; then
  echo ready; exit 0
fi
exit 9`)
	auth, models := probePiMetadata(ctx, executable, "zai-coding-cn", "glm-5.3-flash")
	if auth.State != p.AuthConfigured || auth.Reason != "" {
		t.Fatalf("ready auth = %+v", auth)
	}
	joined := strings.Join(models, ",")
	for _, want := range []string{"zai-coding-cn/glm-5.3", "anthropic/claude-sonnet-4-5", "zai-coding-cn/glm-5.3", "glm-5.3-flash"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("models %v missing %q", models, want)
		}
	}
	for _, never := range []string{"shortcred95", "api.example.com", "GLM 5.3 Display", "display-only-name"} {
		if strings.Contains(joined, never) {
			t.Fatalf("forbidden value %q leaked in models %v", never, models)
		}
	}

	// Selector from settings.json when the launcher passed none: both
	// documented settings selectors are passed together, so the query names
	// the provider and the model it resolved.
	executable = fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = check ] && [ "$3" = --provider ] && [ "$4" = zai-coding-cn ] && [ "$5" = --model ] && [ "$6" = zai-coding-cn/glm-5.3 ] && [ "$7" = --no-refresh ] && [ "$#" -eq 7 ]; then echo ready; exit 0; fi; exit 9`)
	if auth, _ = probePiMetadata(ctx, executable, "", ""); auth.State != p.AuthConfigured {
		t.Fatalf("settings selector auth = %+v", auth)
	}
	// Model-only selector is also a documented selector form.
	executable = fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = check ] && [ "$3" = --model ] && [ "$4" = zai-coding-cn/glm-5.3 ] && [ "$5" = --no-refresh ] && [ "$#" -eq 5 ]; then echo ready; exit 0; fi; exit 9`)
	if auth, _ = probePiMetadata(ctx, executable, "", "zai-coding-cn/glm-5.3"); auth.State != p.AuthConfigured {
		t.Fatalf("model-only selector auth = %+v", auth)
	}

	// not_ready → missing; invalid → missing.
	executable = fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = check ] && [ "$3" = --provider ]; then echo not_ready; exit 1; fi; exit 9`)
	if auth, _ = probePiMetadata(ctx, executable, "anthropic", ""); auth.State != p.AuthMissing {
		t.Fatalf("not_ready auth = %+v", auth)
	}
	executable = fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = check ] && [ "$3" = --provider ]; then echo invalid; exit 2; fi; exit 9`)
	if auth, _ = probePiMetadata(ctx, executable, "anthropic", ""); auth.State != p.AuthMissing {
		t.Fatalf("invalid auth = %+v", auth)
	}

	// Unrecognized output/exit stays unknown/probe-failed, never guessed.
	executable = fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = check ]; then echo something else; exit 0; fi; exit 9`)
	if auth, _ = probePiMetadata(ctx, executable, "anthropic", ""); auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("unrecognized auth = %+v", auth)
	}

	// An older/unsupported pi that errors on the documented argv stays
	// unknown; the fixture's error is the selector requirement message.
	executable = fakeCLI(t, `echo "Auth checks require --provider <provider> or --model <model>" >&2; exit 2`)
	if auth, _ = probePiMetadata(ctx, executable, "anthropic", ""); auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("older pi auth = %+v", auth)
	}

	// A keyword that contradicts the exit code is never trusted.
	for _, body := range []string{
		`echo ready; exit 1`,
		`echo not_ready; exit 0`,
		`echo invalid; exit 1`,
		`echo not_ready; exit 2`,
		`echo ready >&2; exit 0`,
	} {
		executable = fakeCLI(t, body)
		if auth, _ = probePiMetadata(ctx, executable, "anthropic", ""); auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("contradictory %q auth = %+v", body, auth)
		}
	}
}

func TestProbePiMetadataWithoutTruthfulSelectorNeverInventsProvider(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	ctx := context.Background()

	// No selector from the composition wave and no selector in settings:
	// the query must not run at all (a bare `auth check` always errors on
	// the real CLI). The fixture writes a sentinel if it is invoked.
	sentinel := filepath.Join(dir, "invoked")
	executable := fakeCLI(t, `touch "`+sentinel+`"; echo "Auth checks require --provider <provider> or --model <model>" >&2; exit 2`)
	auth, models := probePiMetadata(ctx, executable, "", "")
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("no-selector auth = %+v", auth)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Fatal("pi auth check was invoked without a truthful selector")
	}
	if len(models) != 0 {
		t.Fatalf("no-selector models = %v", models)
	}
}

func TestProbePiMetadataSelectorDisagreementDoesNotGuess(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	ctx := context.Background()

	// The composition wave passes ("","") when configured roles disagree;
	// with settings absent there is no truthful selector, so nothing runs
	// and no settings selector is invented.
	sentinel := filepath.Join(dir, "invoked")
	executable := fakeCLI(t, `touch "`+sentinel+`"; exit 0`)
	auth, _ := probePiMetadata(ctx, executable, "", "")
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("disagreeing selector auth = %+v", auth)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Fatal("pi auth check was invoked without a truthful selector")
	}
}

func TestProbePiMetadataTimeoutIsBounded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	ctx := context.Background()

	// A shell fixture that hangs: the probe must kill the whole child
	// (sleep) and return unknown within the bound.
	executable := fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = check ]; then sleep 10; echo ready; exit 0; fi; exit 9`)
	start := time.Now()
	auth, models := probePiMetadata(ctx, executable, "anthropic", "")
	elapsed := time.Since(start)
	if elapsed > 4*time.Second {
		t.Fatalf("hanging query not bounded: %v", elapsed)
	}
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("timeout auth = %+v", auth)
	}
	if len(models) != 0 {
		t.Fatalf("timeout models = %v", models)
	}
}

func TestProbeClaudeAndCodexTimeoutsAreBounded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("CODEX_HOME", dir)
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		run  func() *p.CLIToolAuth
	}{
		{"claude", func() *p.CLIToolAuth {
			a, _ := probeClaudeMetadata(ctx, fakeCLI(t, `if [ "$1" = auth ] && [ "$2" = status ]; then sleep 10; fi`), "")
			return a
		}},
		{"codex", func() *p.CLIToolAuth {
			a, _ := probeCodexMetadata(ctx, fakeCLI(t, `if [ "$1" = login ] && [ "$2" = status ]; then sleep 10; fi`), "")
			return a
		}},
	} {
		// Claude's query runs under the metadata query bound (1.8s + 0.5s
		// WaitDelay). Codex shares the #1064 login-status observation,
		// whose own bound is 5s + 1s WaitDelay, inside the 2.5s per-CLI
		// metadata budget the composition wave passes (cliMetadataBound).
		bound := 4 * time.Second
		if tc.name == "codex" {
			bound = loginStatusBound + 3*time.Second
		}
		start := time.Now()
		auth := tc.run()
		if elapsed := time.Since(start); elapsed > bound {
			t.Fatalf("%s hanging query not bounded: %v (bound %v)", tc.name, elapsed, bound)
		}
		if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("%s timeout auth = %+v", tc.name, auth)
		}
	}
}

func TestProbeCLIMetadataBoundedByContext(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	// A context already past its deadline degrades everything to the
	// unknown/empty answers without reading or launching anything.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, cli := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		auth, models := probeCLIModelMetadataWithSelector(ctx, cli, "/nonexistent/x", "provider", "model")
		if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("%s dead context auth = %+v", cli, auth)
		}
		if len(models) != 0 {
			t.Fatalf("%s dead context models = %v", cli, models)
		}
	}
}

func TestProbeCLIMetadataDefaultDelegatesWithoutSelector(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("CODEX_HOME", dir)
	// The original signature delegates with no selector: Pi never invokes
	// its selector-required query, while claude/codex still run.
	for _, cli := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		auth, _ := probeCLIModelMetadata(context.Background(), cli, filepath.Join(dir, "missing"))
		if auth == nil {
			t.Fatalf("%s auth nil", cli)
		}
	}
}

func TestLooksLikeSecretFilter(t *testing.T) {
	for _, keep := range []string{
		"glm-5.3-flash", "anthropic/claude-sonnet-4", "gpt-5.2-codex",
		"openai/gpt-5-mini-high", "claude-opus-4-6",
	} {
		if looksLikeSecret(keep) {
			t.Errorf("vetted model %q wrongly rejected", keep)
		}
	}
	for _, drop := range []string{
		"sk-proj-abcdefghijklmnop1234", "ghp_0123456789abcdefABCDEF",
		"0123456789abcdef0123456789abcdef",                 // 32 hex digits
		"YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU2Nzg5", // long base64 run
	} {
		if !looksLikeSecret(drop) {
			t.Errorf("secret-shaped %q wrongly accepted", drop)
		}
	}
}

func TestIsKnownCredentialScreensExactAndContainment(t *testing.T) {
	tokens := []string{"shortcred95", "abcdefgh12345678", "tiny"}
	if !isKnownCredential("shortcred95", tokens) {
		t.Fatal("exact known credential not screened")
	}
	if !isKnownCredential("gpt-abcdefgh12345678", tokens) {
		t.Fatal("containment of long known credential not screened")
	}
	if isKnownCredential("gpt-5.2", tokens) {
		t.Fatal("ordinary model wrongly screened")
	}
	// Very short tokens match by equality only (no accidental containment).
	if isKnownCredential("tiny-model", []string{"tiny"}) {
		t.Fatal("short token containment wrongly screened")
	}
}
