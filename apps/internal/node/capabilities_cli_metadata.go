package node

// Issue #1079: bounded, local, passive per-CLI metadata discovery for
// claude / codex / pi. This file answers exactly two questions per CLI —
// "is it configured/logged in" and "which logical model IDs does local
// evidence prove" — and nothing else. Availability and sandbox
// launchability are separate observations (owned by the composition
// wave); the configured host path itself is never reported here or
// anywhere else on the wire.
//
// Observation rules, shared with capabilities_probe.go and
// capabilities_login.go:
//
//   - Everything is passive: reading this Runner's own CLI configuration
//     files and running the CLIs' own documented, read-only status
//     queries. No login, no token refresh, no model invocation, no
//     network model request, no writes. Raw file contents and command
//     output never leave the probe process.
//   - Every read is bounded: regular files only, a fixed per-file size
//     cap, an overall per-CLI context bound, and short per-command bounds
//     with WaitDelay so a stuck child can never hang the heartbeat loop.
//   - Only conclusions travel, never evidence: auth states are the fixed
//     protocol.Auth* values and models are vetted logical IDs. A model ID
//     is kept only if it passes the wire's logical-name validation and is
//     not a known credential value (screened against this process's own
//     credential-shaped environment variables and credential-named fields
//     of the same document), so a credential value that accidentally sits
//     in a model field can never be reported.
//   - Failures degrade, never guess: a missing or unreadable config
//     yields an empty model list and an unknown (or, where a CLI's own
//     query answers explicitly, missing) auth state with a fixed reason.
//     No error text, path, URL, account or environment value is produced.
//
// Query contracts (verified against each CLI's documentation):
//
//   - Pi: `pi auth check` REQUIRES `--provider <provider>` or
//     `--model <model>`; without a selector it always errors. The
//     selector comes from the Runner's own configured launch argv for
//     the selected pi executable (all matching argvs must agree, passed
//     in by the composition wave), else from Pi's documented
//     settings.json defaultProvider/defaultModel. Without any truthful
//     selector the probe never invents one and auth stays unknown.
//     Exit 0 = ready (configured), exit 1 = not_ready (missing),
//     exit 2 = invalid (missing: needs re-auth); every other output,
//     exit or start failure stays unknown/probe-failed.
//   - Claude: `claude auth status` prints JSON and exits 0 when logged in,
//     1 when not. The JSON's authMethod is one of none, claude.ai,
//     oauth_token, api_key, api_key_helper or third_party. An older CLI
//     that does not support the subcommand answers non-JSON or a
//     different exit: it stays unknown unless independent local config
//     evidence exists (credential file presence or a configured API key).
//     models: locally configured/known identifiers only.
//   - Codex: `codex login status` exits 0 with the explicit logged-in
//     answer, 1 with the explicit not-logged-in answer (see
//     probeCodexLogin); models: top-level `config.toml` default model and
//     the `slug` identifiers in the documented `models_cache.json`
//     catalog (ModelInfo.slug; a display name is never a model ID).

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// cliMetaBound bounds one whole metadata pass per CLI. The composition
	// wave budgets a few seconds per CLI for auth + models; exceeding this
	// bound degrades the affected answers to unknown/empty, never a guess.
	cliMetaBound = 2500 * time.Millisecond
	// cliMetaQueryBound bounds one status child process (claude auth
	// status / codex login status / pi auth check). The CLI's own status
	// answer is one short line or one small JSON object; a cold CLI start
	// on a real install takes well under a second.
	cliMetaQueryBound = 1800 * time.Millisecond
	// cliMetaQueryDelay is the WaitDelay after context kill so a stuck
	// child holding its output open can never stall the heartbeat.
	cliMetaQueryDelay = 500 * time.Millisecond
	// cliMetaMaxFile caps one configuration file read. Real CLI config
	// files are far smaller; anything larger is not trusted as evidence.
	cliMetaMaxFile = 1 << 20
	// cliMetaMaxStream bounds each captured status-query stream.
	cliMetaMaxStream = 8 << 10
	// cliMetaMaxModels caps the reported model list per CLI.
	cliMetaMaxModels = 64
)

// probeCLIModelMetadata observes one AI CLI's auth/config state and the
// model list local evidence proves, for the CLI named by cli (a trusted
// protocol CLI identifier) launched as executable. The returned auth
// pointer is never nil; an absent or unconclusive observation reads as
// unknown with a fixed reason. The returned model list holds only vetted
// logical model IDs (possibly empty); nil and empty are equivalent. The
// call is bounded by cliMetaBound on top of whatever ctx already carries.
//
// It is the selector-less entry point: probeCLIModelMetadataWithSelector
// with no locally configured selector (the composition wave passes the
// Runner's own configured launch selector through the sibling call).
func probeCLIModelMetadata(ctx context.Context, cli, executable string) (*p.CLIToolAuth, []string) {
	return probeCLIModelMetadataWithSelector(ctx, cli, executable, "", "")
}

// probeCLIModelMetadataWithSelector is the composition wave's entry point.
// provider and model are the Runner's own locally configured launch
// selector for the probed executable (the `--provider` / `--model` values
// its configured launch argv carries), or empty when there is none or the
// configured roles disagree. They are evidence only: never forwarded as
// arguments other than the CLI's own documented selector flags, and never
// reported themselves.
func probeCLIModelMetadataWithSelector(ctx context.Context, cli, executable, provider, model string) (*p.CLIToolAuth, []string) {
	ctx, cancel := context.WithTimeout(ctx, cliMetaBound)
	defer cancel()
	provider, model = strings.TrimSpace(provider), strings.TrimSpace(model)
	if ctx.Err() != nil {
		return &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}, nil
	}
	switch cli {
	case p.CLIToolClaude:
		return probeClaudeMetadata(ctx, executable, model)
	case p.CLIToolCodex:
		return probeCodexMetadata(ctx, executable, model)
	case p.CLIToolPi:
		return probePiMetadata(ctx, executable, provider, model)
	}
	return &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeUnsupported}, nil
}

// ---------------------------------------------------------------------------
// claude

// exitCodeIs reports whether err is an exit error with the given code.
func exitCodeIs(err error, code int) bool {
	var exit *exec.ExitError
	return asExitError(err, &exit) && exit.ExitCode() == code
}

// claudeConfigDir resolves Claude Code's configuration directory: the
// documented CLAUDE_CONFIG_DIR override, else ~/.claude.
func claudeConfigDir() string {
	if d := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// claudeCredentialEnvKeys are the documented environment variables that
// hold (or point at) a Claude Code credential. Any non-empty value is
// independent config evidence that a credential is configured, and its
// value is a known credential the model vetting must never report.
var claudeCredentialEnvKeys = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_OAUTH_TOKEN",
	"ANTHROPIC_BEDROCK_API_KEY", "ANTHROPIC_AWS_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN",
}

// claudeModelEnvKeys are the documented environment variables that name a
// Claude Code model identifier (settings `env` block or process env).
var claudeModelEnvKeys = []string{
	"ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_MODEL",
	"ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
	"CLAUDE_CODE_SUBAGENT_MODEL", "ANTHROPIC_SMALL_FAST_MODEL",
}

// claudeKnownAliases are the documented Claude Code model aliases. They
// are reported only when the CLI's own answered auth method proves an
// Anthropic first-party context and no third-party routing is configured
// locally (an alias resolves per provider, so it is not a model ID under
// a gateway, Bedrock, Vertex or Foundry routing).
var claudeKnownAliases = []string{
	"default", "best", "fable", "sonnet", "opus", "haiku", "sonnet[1m]", "opus[1m]", "opusplan",
}

// claudeThirdPartyEnv are the documented variables that route Claude Code
// to a non-Anthropic provider; any non-empty value (process env or the
// settings env block) means the alias table no longer names Anthropic
// models.
var claudeThirdPartyEnv = []string{
	"ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX",
	"CLAUDE_CODE_USE_FOUNDRY", "CLAUDE_CODE_USE_MANTLE",
}

// claudeAuthVerdict is the parsed conclusion of one `claude auth status`
// run. It never holds raw output.
type claudeAuthVerdict struct {
	concluded bool
	// configured is true when the CLI answered logged in, false when
	// it answered logged out.
	configured bool
	// authMethod is the documented JSON authMethod value (lower case),
	// empty when the CLI did not answer one.
	authMethod string
}

// probeClaudeMetadata observes Claude's auth through the CLI's own
// documented `claude auth status` query (JSON, exit 0 logged in / 1
// logged out) when the selected binary supports it, and otherwise
// through independent local config evidence (the documented credential
// file's presence — a stat, never a read — or a configured credential
// environment variable). An absent file alone proves nothing on macOS,
// where the login keychain holds the credential, so it stays unknown
// rather than missing.
//
// Models come from local evidence only: the configured/known identifiers
// (settings.json `model`, the documented model-naming env variables from
// settings/env and process env, the Runner's configured `--model`, and —
// only under a proven Anthropic first-party auth context — the documented
// Claude Code model aliases). Nothing is guessed.
func probeClaudeMetadata(ctx context.Context, executable, configuredModel string) (*p.CLIToolAuth, []string) {
	dir := claudeConfigDir()
	verdict := probeClaudeAuthStatus(ctx, executable)
	tokens := claudeCredentialTokens(ctx, dir)
	auth := claudeAuthFromVerdict(ctx, verdict, dir)

	var models []string
	if dir != "" {
		var settings struct {
			Model string            `json:"model"`
			Env   map[string]string `json:"env"`
		}
		if readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
			tokens = append(tokens, claudeEnvCredentialValues(settings.Env)...)
			for _, key := range claudeModelEnvKeys {
				if v, ok := settings.Env[key]; ok {
					models = vetModelID(models, v, tokens)
				}
			}
			models = vetModelID(models, settings.Model, tokens)
		}
	}
	for _, key := range claudeModelEnvKeys {
		models = vetModelID(models, os.Getenv(key), tokens)
	}
	models = vetModelID(models, configuredModel, tokens)

	// Known aliases are reported only when the answered auth context is
	// Anthropic first-party and no third-party routing is configured.
	if claudeFirstPartyContext(ctx, dir, verdict) {
		for _, alias := range claudeKnownAliases {
			models = vetModelID(models, alias, tokens)
		}
	}
	return auth, models
}

// probeClaudeAuthStatus runs `claude auth status` and parses its
// documented JSON answer. A binary that does not support the subcommand
// (older CLI printing help/error text or an unexpected exit) yields an
// unconcluded verdict rather than a guess; raw output never leaves this
// function.
func probeClaudeAuthStatus(ctx context.Context, executable string) claudeAuthVerdict {
	var none claudeAuthVerdict
	if strings.TrimSpace(executable) == "" {
		return none
	}
	ctx, cancel := context.WithTimeout(ctx, cliMetaQueryBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "auth", "status")
	cmd.WaitDelay = cliMetaQueryDelay
	stdout, stderr := &boundedWriter{max: cliMetaMaxStream}, &boundedWriter{max: cliMetaMaxStream}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = nil // inherit this process's environment: Claude's own credential resolution
	err := cmd.Run()
	if stdout.overflow || stderr.overflow {
		return none
	}
	// The documented answer is one JSON object on stdout. Anything else
	// (help text, an error message, a missing field) is an older CLI or
	// an unrecognized answer, never a conclusion.
	var doc struct {
		AuthMethod *string `json:"authMethod"`
		LoggedIn   *bool   `json:"loggedIn"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(stdout.buf.String())), &doc) != nil || (doc.AuthMethod == nil && doc.LoggedIn == nil) {
		return none
	}
	method := ""
	if doc.AuthMethod != nil {
		method = strings.ToLower(strings.TrimSpace(*doc.AuthMethod))
	}
	// The documented exit contract: 0 logged in, 1 not logged in.
	exitLogin := err == nil
	if err != nil {
		var exit *exec.ExitError
		if !asExitError(err, &exit) || exit.ExitCode() != 1 {
			return none // never started, bound exceeded, or an abnormal exit
		}
	}
	// Cross-check the JSON's own answer against the exit code. A
	// contradiction or an undocumented authMethod is never trusted.
	if doc.LoggedIn != nil && *doc.LoggedIn != exitLogin {
		return none
	}
	if method != "" && !claudeAuthMethodDocumented(method) {
		return none
	}
	if err == nil {
		// Exit 0 must also not name the explicit logged-out method.
		if method == "none" {
			return none
		}
	} else if doc.LoggedIn == nil && method != "none" {
		// Exit 1 without the JSON confirming logged out is not trusted.
		return none
	}
	return claudeAuthVerdict{concluded: true, configured: exitLogin, authMethod: method}
}

// claudeAuthMethodDocumented reports whether s is one of the documented
// `claude auth status` authMethod values.
func claudeAuthMethodDocumented(s string) bool {
	switch s {
	case "none", "claude.ai", "oauth_token", "api_key", "api_key_helper", "third_party":
		return true
	}
	return false
}

// claudeAuthFromVerdict maps the CLI's own answer onto the auth
// vocabulary; when the binary cannot answer (older/unsupported CLI or
// unlaunchable), independent local config evidence decides configured
// when a credential is demonstrably configured, otherwise unknown.
func claudeAuthFromVerdict(ctx context.Context, verdict claudeAuthVerdict, dir string) *p.CLIToolAuth {
	if verdict.concluded {
		if verdict.configured {
			return &p.CLIToolAuth{State: p.AuthConfigured}
		}
		return &p.CLIToolAuth{State: p.AuthMissing}
	}
	if claudeCredentialPresent(ctx, dir) {
		return &p.CLIToolAuth{State: p.AuthConfigured}
	}
	return &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}
}

// claudeCredentialPresent reports whether independent local config evidence
// shows a Claude credential is configured: the documented credential file
// exists (a stat, never a read — its content is a credential) or a
// documented Claude credential environment variable is non-empty (process
// env or the settings env block). A credential of another CLI or tool
// (any other credential-shaped env variable) is not Claude's evidence.
func claudeCredentialPresent(ctx context.Context, dir string) bool {
	if dir != "" && boundedStatIsRegular(ctx, filepath.Join(dir, ".credentials.json")) {
		return true
	}
	for _, key := range claudeCredentialEnvKeys {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	if dir != "" {
		var settings struct {
			Env map[string]string `json:"env"`
		}
		if readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
			for _, key := range claudeCredentialEnvKeys {
				if strings.TrimSpace(settings.Env[key]) != "" {
					return true
				}
			}
		}
	}
	return false
}

// claudeCredentialTokens collects the known credential values this
// process can see for Claude: the documented credential environment
// variables (and the settings env block, read separately where parsed).
func claudeCredentialTokens(ctx context.Context, dir string) []string {
	out := envCredentialValues()
	for _, key := range claudeCredentialEnvKeys {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			out = append(out, v)
		}
	}
	if dir != "" {
		var settings struct {
			Env map[string]string `json:"env"`
		}
		if readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
			out = append(out, claudeEnvCredentialValues(settings.Env)...)
		}
	}
	return out
}

// claudeEnvCredentialValues returns the non-empty credential-named env
// values from a settings env block.
func claudeEnvCredentialValues(env map[string]string) []string {
	var out []string
	for key, value := range env {
		if isCredentialName(key) && strings.TrimSpace(value) != "" {
			out = append(out, strings.TrimSpace(value))
		}
	}
	return out
}

// claudeFirstPartyContext reports whether the answered auth evidence
// proves an Anthropic first-party provider context: the CLI's own
// authMethod is a logged-in first-party method (claude.ai, oauth_token,
// api_key, api_key_helper) and no documented third-party routing variable
// is set (process env or settings env block). Unanswered auth or a
// third_party answer never qualifies.
func claudeFirstPartyContext(ctx context.Context, dir string, verdict claudeAuthVerdict) bool {
	if !verdict.concluded || !verdict.configured {
		return false
	}
	switch verdict.authMethod {
	case "claude.ai", "oauth_token", "api_key", "api_key_helper":
	default:
		return false
	}
	for _, key := range claudeThirdPartyEnv {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return false
		}
	}
	if dir != "" {
		var settings struct {
			Env map[string]string `json:"env"`
		}
		if readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
			for _, key := range claudeThirdPartyEnv {
				if strings.TrimSpace(settings.Env[key]) != "" {
					return false
				}
			}
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// codex

// codexHomeDir resolves Codex's configuration directory: the documented
// CODEX_HOME override, else ~/.codex.
func codexHomeDir() string {
	if d := strings.TrimSpace(os.Getenv("CODEX_HOME")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// probeCodexMetadata observes Codex's auth through the CLI's own
// documented read-only status query (`codex login status`, judged in
// probeCodexLogin under a tighter bound here) and its models from local
// evidence: the configured default model in `config.toml`, the Runner's
// configured `--model`, and the `slug` identifiers of the documented
// `models_cache.json` catalog.
func probeCodexMetadata(ctx context.Context, executable, configuredModel string) (*p.CLIToolAuth, []string) {
	auth := mapLoginToAuth(probeCodexLoginBounded(ctx, executable))
	var models []string
	tokens := codexCredentialTokens(ctx)
	if dir := codexHomeDir(); dir != "" {
		models = vetModelID(models, codexConfigDefaultModel(ctx, filepath.Join(dir, "config.toml")), tokens)
		models = append(models, codexCacheModels(ctx, filepath.Join(dir, "models_cache.json"), tokens)...)
	}
	models = vetModelID(models, configuredModel, tokens)
	return auth, dedupeModelsWithTokens(models, tokens)
}

// probeCodexLoginBounded runs the same documented `codex login status`
// judgment as probeCodexLogin under this file's tighter child bound, so
// one CLI's status query cannot eat the composition wave's per-CLI
// budget.
func probeCodexLoginBounded(ctx context.Context, argv0 string) p.ModelLoginCapability {
	failed := p.ModelLoginCapability{ID: "openai", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed}
	if strings.TrimSpace(argv0) == "" {
		return failed
	}
	ctx, cancel := context.WithTimeout(ctx, cliMetaQueryBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv0, "login", "status")
	cmd.WaitDelay = cliMetaQueryDelay
	stdout, stderr := &boundedWriter{max: cliMetaMaxStream}, &boundedWriter{max: cliMetaMaxStream}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = nil // inherit this process's environment: the launch path's own identity selection
	err := cmd.Run()
	vOut := statusVerdict(stdout.buf.String(), stdout.overflow)
	vErr := statusVerdict(stderr.buf.String(), stderr.overflow)
	if vOut == statusUntrusted || vErr == statusUntrusted {
		return failed
	}
	if err != nil {
		var exit *exec.ExitError
		if !asExitError(err, &exit) || exit.ExitCode() != 1 {
			return failed // never started, killed by the bound, or an abnormal exit
		}
		if vOut == statusLoggedIn || vErr == statusLoggedIn {
			return failed // a positive answer contradicts the failing exit
		}
		if vOut == statusNotLoggedIn || vErr == statusNotLoggedIn {
			return p.ModelLoginCapability{ID: "openai", State: p.CapabilityUnavailable}
		}
		return failed
	}
	// Exit 0: exactly the explicit positive answer concludes ready.
	if vOut == statusNotLoggedIn || vErr == statusNotLoggedIn {
		return failed // a negative answer contradicts the successful exit
	}
	if vOut == statusLoggedIn || vErr == statusLoggedIn {
		return p.ModelLoginCapability{ID: "openai", State: p.CapabilityReady}
	}
	return failed
}

// mapLoginToAuth translates the #1064 login observation onto the #1079
// auth vocabulary: the CLI's explicit positive answer is configured, its
// explicit negative answer is missing, everything else stays unknown with
// the observation's fixed reason.
func mapLoginToAuth(cap p.ModelLoginCapability) *p.CLIToolAuth {
	switch cap.State {
	case p.CapabilityReady:
		return &p.CLIToolAuth{State: p.AuthConfigured}
	case p.CapabilityUnavailable:
		return &p.CLIToolAuth{State: p.AuthMissing}
	}
	return &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}
}

// codexCredentialTokens collects the known credential values this
// process can see for Codex: the documented API-key/auth environment
// variables and the credential-named fields of CODEX_HOME/auth.json.
func codexCredentialTokens(ctx context.Context) []string {
	out := envCredentialValues()
	for _, key := range codexCredentialEnvKeys {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			out = append(out, v)
		}
	}
	if dir := codexHomeDir(); dir != "" {
		out = append(out, jsonCredentialValues(ctx, filepath.Join(dir, "auth.json"))...)
	}
	return out
}

// codexCredentialEnvKeys are the documented environment variables that
// hold a Codex/OpenAI credential (the Codex CLI reads OPENAI_API_KEY and
// CODEX_ACCESS_TOKEN; the rest are credential-shaped names kept for the
// screening set).
var codexCredentialEnvKeys = []string{
	"OPENAI_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_API_KEY",
}

// codexConfigDefaultModel extracts the top-level `model = "…"` default
// from Codex's config.toml, stopping at the first section header so a
// per-profile model under `[profiles.x]` is never mistaken for the
// launch default. Parse errors and foreign shapes yield nothing. No TOML
// library is a module dependency, so this is a strict single-line scan
// of the documented top-level string assignment.
func codexConfigDefaultModel(ctx context.Context, path string) string {
	lines := readBoundedLines(ctx, path)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			return "" // a later section's model is not the launch default
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if _, value, ok := cutTOMLString(trimmed, "model"); ok {
			return value
		}
	}
	return ""
}

// cutTOMLString reports whether line assigns key = "value" and returns
// the value. Only a basic single-line string is accepted; inline
// comments after the closing quote and escape sequences are refused so
// the value is exactly the literal.
func cutTOMLString(line, key string) (string, string, bool) {
	name, rest, found := strings.Cut(line, "=")
	if !found || strings.TrimSpace(name) != key {
		return "", "", false
	}
	value := strings.TrimSpace(rest)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		inner := value[1 : len(value)-1]
		if !strings.ContainsAny(inner, "\\\"\n\r") {
			return key, inner, true
		}
	}
	return "", "", false
}

// codexCacheModels extracts model IDs from Codex's documented
// models_cache.json catalog (ModelsCacheEntry: an object with a `models`
// array whose entries carry the model identifier in `slug`). A display
// `name`/`display_name` is never a model ID; an undocumented shape
// (bare array, non-string slug, `entries` key) yields nothing. Every
// extracted slug is still vetted before it is reported.
func codexCacheModels(ctx context.Context, path string, tokens []string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	var doc struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	all := append(append([]string{}, tokens...), credentialValuesInJSON(raw)...)
	var ids []string
	for _, m := range doc.Models {
		ids = vetModelID(ids, m.Slug, all)
	}
	return ids
}

// ---------------------------------------------------------------------------
// pi

// piAgentDir resolves Pi's agent directory: the documented
// PI_CODING_AGENT_DIR override, else ~/.pi/agent.
func piAgentDir() string {
	if d := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

// piAuthSelector resolves the truthful selector for `pi auth check`:
// the Runner's own configured launch selector (`--provider` / `--model`
// of the selected pi executable, passed by the composition wave) wins
// because it is the exact identity the launch resolves; otherwise Pi's
// own documented settings.json defaultProvider/defaultModel, when the
// local file names one. Nothing is invented when neither exists.
func piAuthSelector(ctx context.Context, dir, provider, model string) (string, string) {
	if provider != "" || model != "" {
		return provider, model
	}
	var settings struct {
		DefaultProvider string `json:"defaultProvider"`
		DefaultModel    string `json:"defaultModel"`
	}
	if dir != "" && readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
		return strings.TrimSpace(settings.DefaultProvider), strings.TrimSpace(settings.DefaultModel)
	}
	return "", ""
}

// probePiMetadata observes Pi's auth through the CLI's own documented,
// read-only readiness query (`pi auth check --provider|--model
// --no-refresh`, which prints only ready/not_ready/invalid and never a
// credential) using only a truthful local selector, and its models from
// local evidence: `models.json` provider model IDs (reported as the
// namespaced `<provider>/<id>` Pi itself uses), the configured
// `defaultModel` from `settings.json`, and the Runner's configured
// `--model`.
//
// `pi --list-models` is deliberately not invoked: the installed pi
// (1.7.0) creates auth.json/models-store.json in an agent dir when they
// are missing — a write — and can stall on catalog refresh, so it is not
// a passive bounded probe. Model IDs therefore come only from the
// documented read-only configuration files.
func probePiMetadata(ctx context.Context, executable, provider, model string) (*p.CLIToolAuth, []string) {
	dir := piAgentDir()
	selectorProvider, selectorModel := piAuthSelector(ctx, dir, provider, model)
	auth := probePiAuth(ctx, executable, selectorProvider, selectorModel)
	var models []string
	tokens := piCredentialTokens(ctx, dir)
	if dir != "" {
		models = piConfigModels(ctx, filepath.Join(dir, "models.json"), tokens)
		var settings struct {
			DefaultModel string `json:"defaultModel"`
		}
		if readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
			models = vetModelID(models, settings.DefaultModel, tokens)
		}
	}
	models = vetModelID(models, model, tokens)
	return auth, dedupeModelsWithTokens(models, tokens)
}

// probePiAuth runs the documented read-only readiness query with the
// local selector. The command requires --provider or --model (an
// invocation without a selector always errors), so:
//
//   - no truthful selector exists -> never invoked; auth stays
//     unknown/probe-unsupported (no provider is invented);
//   - exit 0 with the `ready` keyword -> configured;
//   - exit 1 with `not_ready`, or exit 2 with `invalid` -> missing
//     (this provider has no usable stored credential and needs re-auth);
//   - a start failure, an exceeded bound, a stream overflow, or output
//     without the expected keyword is never trusted: unknown/probe-failed.
func probePiAuth(ctx context.Context, executable, provider, model string) *p.CLIToolAuth {
	unsupported := &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeUnsupported}
	unknown := &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}
	if strings.TrimSpace(executable) == "" {
		return unknown
	}
	var args []string
	switch {
	case provider != "":
		args = []string{"auth", "check", "--provider", provider, "--no-refresh"}
	case model != "":
		args = []string{"auth", "check", "--model", model, "--no-refresh"}
	default:
		return unsupported
	}
	ctx, cancel := context.WithTimeout(ctx, cliMetaQueryBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.WaitDelay = cliMetaQueryDelay
	stdout, stderr := &boundedWriter{max: cliMetaMaxStream}, &boundedWriter{max: cliMetaMaxStream}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = nil // inherit this process's environment: Pi's own credential resolution
	err := cmd.Run()
	if stdout.overflow || stderr.overflow {
		return unknown
	}
	// Documented answer: `ready` (exit 0), `not_ready` (exit 1) or
	// `invalid` (exit 2) on stdout. The keyword and the exit code must
	// agree; any other output, exit or start failure is untrusted.
	word := strings.ToLower(strings.TrimSpace(stdout.buf.String()))
	switch {
	case err == nil && word == "ready":
		return &p.CLIToolAuth{State: p.AuthConfigured}
	case err != nil && word == "not_ready" && exitCodeIs(err, 1):
		return &p.CLIToolAuth{State: p.AuthMissing}
	case err != nil && word == "invalid" && exitCodeIs(err, 2):
		return &p.CLIToolAuth{State: p.AuthMissing}
	}
	return unknown
}

// piCredentialTokens collects the known credential values this process
// can see for Pi: credential-shaped process environment variables and
// the credential-named fields of Pi's auth.json and models.json
// (apiKey, headers values, env values).
func piCredentialTokens(ctx context.Context, dir string) []string {
	out := envCredentialValues()
	if dir != "" {
		out = append(out, jsonCredentialValues(ctx, filepath.Join(dir, "auth.json"))...)
		out = append(out, jsonCredentialValues(ctx, filepath.Join(dir, "models.json"))...)
	}
	return out
}

// piConfigModels extracts `<provider>/<id>` model IDs from Pi's
// documented models.json schema (providers.<provider>.models[].id). Only
// the `id` fields of the models arrays are read: `name` is a display
// string, and apiKey/baseUrl/headers and every other provider field are
// never parsed into a reportable value. Each id is vetted against the
// known credential values of the same document.
func piConfigModels(ctx context.Context, path string, tokens []string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	var cfg struct {
		Providers map[string]struct {
			Models []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"providers"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	docTokens := credentialValuesInJSON(raw)
	all := append(append([]string{}, tokens...), docTokens...)
	var ids []string
	for provider, prov := range cfg.Providers {
		if provider == "" {
			continue
		}
		for _, m := range prov.Models {
			ids = vetModelID(ids, provider+"/"+m.ID, all)
		}
	}
	return ids
}

// ---------------------------------------------------------------------------
// known credential values

// credentialFieldNames are the JSON field names that hold credential
// material in the CLIs' documented local schemas (Pi auth.json/models.json
// apiKey/headers, Codex auth.json tokens, Claude settings env
// credentials). Their values are collected only to be screened out of
// any model candidate and are never otherwise used or reported.
var credentialFieldNames = map[string]bool{
	"apikey": true, "api_key": true, "key": true, "token": true, "access_token": true,
	"refresh_token": true, "id_token": true, "access": true, "refresh": true,
	"client_secret": true, "secret": true, "password": true, "authorization": true,
	"credential": true, "credentials": true, "bearer": true,
}

// jsonCredentialValues collects the string values held by
// credential-named fields anywhere in one bounded regular JSON document.
// Only values (never keys or paths) of credential-named fields are
// returned, for the vetting screen only.
func jsonCredentialValues(ctx context.Context, path string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	return credentialValuesInJSON(raw)
}

// credentialValuesInJSON collects credential-named string values from a
// JSON document's decoded tree.
func credentialValuesInJSON(raw []byte) []string {
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	var out []string
	collectCredentialValues(doc, &out)
	return out
}

// collectCredentialValues walks a decoded JSON tree collecting non-empty
// string values under credential-named keys (case-insensitive); maps
// under `headers` / `env` hold credentials in their values even when
// the inner key is not itself credential-named.
func collectCredentialValues(v any, out *[]string) {
	switch t := v.(type) {
	case map[string]any:
		for key, val := range t {
			lk := strings.ToLower(key)
			if s, ok := val.(string); ok {
				if credentialFieldNames[lk] || isCredentialName(key) {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						*out = append(*out, trimmed)
					}
				}
				continue
			}
			if lk == "headers" || lk == "env" {
				if m, ok := val.(map[string]any); ok {
					for _, hv := range m {
						if s, ok := hv.(string); ok {
							if trimmed := strings.TrimSpace(s); trimmed != "" {
								*out = append(*out, trimmed)
							}
						}
					}
					continue
				}
			}
			collectCredentialValues(val, out)
		}
	case []any:
		for _, el := range t {
			collectCredentialValues(el, out)
		}
	}
}

// isCredentialName reports whether an environment/field name looks like
// it holds a credential (API key, token, secret, password, credential).
func isCredentialName(key string) bool {
	up := strings.ToUpper(key)
	for _, frag := range []string{"API_KEY", "APIKEY", "AUTH_TOKEN", "ACCESS_TOKEN", "OAUTH_TOKEN", "REFRESH_TOKEN", "ID_TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "TOKEN"} {
		if strings.Contains(up, frag) {
			return true
		}
	}
	return false
}

// envCredentialValues returns the non-empty values of credential-named
// process environment variables. These are known credential values: they
// are never reported and screen any equal model candidate.
func envCredentialValues() []string {
	var out []string
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" {
			continue
		}
		if isCredentialName(key) {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// shared bounded reads and vetting

// boundedStatIsRegular reports whether path exists as a regular file.
// The content is never read and the path is never reported.
func boundedStatIsRegular(ctx context.Context, path string) bool {
	if err := ctx.Err(); err != nil {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return true
}

// readBoundedBytes reads at most cliMetaMaxFile bytes of a regular file;
// anything else — missing, non-regular, oversized, or an exceeded bound —
// yields not-ok, never an error text.
func readBoundedBytes(ctx context.Context, path string) ([]byte, bool) {
	if !boundedStatIsRegular(ctx, path) {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	buf := make([]byte, cliMetaMaxFile+1)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return nil, false
	}
	if n > cliMetaMaxFile {
		return nil, false
	}
	return buf[:n], true
}

// readBoundedJSON unmarshals a bounded regular file into v.
func readBoundedJSON(ctx context.Context, path string, v any) bool {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// readBoundedLines reads a bounded text file as lines.
func readBoundedLines(ctx context.Context, path string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	return strings.Split(string(raw), "\n")
}

// vetModelID appends id to acc if it passes the wire's logical model
// validation, is not a known credential value and is not already
// present. tokens are the known credential values (environment and
// same-document credential fields) that must never be reported.
func vetModelID(acc []string, id string, tokens []string) []string {
	id = strings.TrimSpace(id)
	if !p.ValidModelName(id) || looksLikeSecret(id) || isKnownCredential(id, tokens) || containsModel(acc, id) {
		return acc
	}
	if len(acc) >= cliMetaMaxModels {
		return acc
	}
	return append(acc, id)
}

// isKnownCredential reports whether candidate equals (or, for a longer
// known credential, contains) an actual known credential value.
func isKnownCredential(candidate string, tokens []string) bool {
	for _, token := range tokens {
		if token == "" {
			continue
		}
		if candidate == token {
			return true
		}
		if len(token) >= 8 && strings.Contains(candidate, token) {
			return true
		}
	}
	return false
}

// dedupeModelsWithTokens vets and dedupes a raw candidate list against
// the known credential values.
func dedupeModelsWithTokens(ids []string, tokens []string) []string {
	var out []string
	for _, id := range ids {
		out = vetModelID(out, id, tokens)
	}
	return out
}

// containsModel reports membership in a short list.
func containsModel(ids []string, id string) bool {
	for _, have := range ids {
		if have == id {
			return true
		}
	}
	return false
}

// secretShaped matches credential-value shapes a stray string in a model
// field must never be reported as: provider API key prefixes and long
// opaque hex/base64url blobs.
var secretShaped = regexp.MustCompile(`^(sk-|ak-|ghp_|github_pat_|xox[baprs]-)`)

// looksLikeSecret is the conservative second filter behind the wire's
// logical-name validation: a long uninterrupted secret-shaped blob (a
// 32+ character hex or base64url run, or a known key prefix) is dropped
// even where it would technically pass as a model name.
func looksLikeSecret(id string) bool {
	if secretShaped.MatchString(id) {
		return true
	}
	for _, run := range strings.Split(id, "-") {
		if len(run) >= 40 {
			return true
		}
	}
	if hexRun(id) >= 32 {
		return true
	}
	return false
}

// hexRun returns the longest run of hex digits in id.
func hexRun(id string) int {
	best, cur := 0, 0
	for _, r := range id {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F' {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
}
