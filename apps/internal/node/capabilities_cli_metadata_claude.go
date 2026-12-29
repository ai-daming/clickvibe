package node

// Issue #1079: Claude Code's own metadata probe. Query contract (verified
// against the CLI's documentation):
//
//   - `claude auth status` prints JSON and exits 0 when logged in, 1 when
//     not. The JSON's authMethod is one of none, claude.ai, oauth_token,
//     api_key, api_key_helper or third_party. An older CLI that does not
//     support the subcommand answers non-JSON or a different exit: it
//     stays unknown unless independent local config evidence exists
//     (credential file presence or a configured API key).
//   - models: locally configured/known identifiers only — settings.json
//     `model`, the documented model-naming env variables (settings env
//     and process env) and the Runner's configured `--model`.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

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

// claudeFamilyAliases are the two bare family aliases Claude Code always
// resolves for any signed-in context. Extended-context aliases, tier
// aliases and plan-gated names (sonnet[1m], opus[1m], opusplan, best,
// fable, default) are deliberately not inferred: they assume a paid or
// extended entitlement this probe cannot observe.
var claudeFamilyAliases = []string{"sonnet", "opus"}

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
// only under a proven Anthropic first-party auth context — the bare
// family aliases). Nothing is guessed and no entitlement is assumed.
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
		for _, alias := range claudeFamilyAliases {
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
	if strings.TrimSpace(executable) == "" {
		return claudeAuthVerdict{}
	}
	return judgeClaudeAuthStatus(runStatusQuery(ctx, executable, "auth", "status"))
}

// judgeClaudeAuthStatus judges one captured `claude auth status` exchange.
// Anything other than the documented contract — an overflowed stream, a
// start failure, a bound exceeded, an abnormal exit, output that is not
// the documented JSON object, a contradiction between the JSON and the exit
// code, or an undocumented authMethod — is an unconcluded verdict, never a
// guess. Raw output never leaves this function.
func judgeClaudeAuthStatus(res statusQueryResult) claudeAuthVerdict {
	var none claudeAuthVerdict
	if res.stdoutOverflow || res.stderrOverflow || res.attemptErr != nil {
		return none
	}
	err := res.err
	// The documented answer is one JSON object on stdout. Anything else
	// (help text, an error message, a missing field) is an older CLI or
	// an unrecognized answer, never a conclusion.
	var doc struct {
		AuthMethod *string `json:"authMethod"`
		LoggedIn   *bool   `json:"loggedIn"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &doc) != nil || (doc.AuthMethod == nil && doc.LoggedIn == nil) {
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
	if envAnySet(claudeCredentialEnvKeys) {
		return true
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
	out = append(out, envCredentialTokens(claudeCredentialEnvKeys)...)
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
	if envAnySet(claudeThirdPartyEnv) {
		return false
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
