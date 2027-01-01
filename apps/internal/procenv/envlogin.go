package procenv

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Environment-variable CLI logins under the closed base environment
// (#1015). The managed model environment is an allowlist, so a documented
// login via a provider credential variable (scrubEnv used to inherit it)
// would otherwise stop working. The compatible, identity-specific mapping
// is each CLI's own native file/helper login, written into the caller's
// fresh private CLI state directory:
//
//   - codex:  OPENAI_API_KEY -> auth.json {"OPENAI_API_KEY": ...}
//   - claude: ANTHROPIC_API_KEY -> settings.json apiKeyHelper reading a
//     private api-key file (the helper output stays in the CLI process;
//     it is never exported to project scripts the way an environment
//     variable would be). The installed CLI (verified against an isolated
//     loopback endpoint) sends the helper output BOTH as X-Api-Key and as
//     Authorization: Bearer, so an ANTHROPIC_AUTH_TOKEN gateway login is
//     the same native helper — but only when its routing is preserved:
//     a token is mapped only together with the non-secret ANTHROPIC_BASE_URL,
//     which is carried in the settings.json env block (also verified
//     against the loopback), never into the process environment. A token
//     without usable routing stays unmapped and is reported (fail closed:
//     sending it to the vendor default endpoint would disclose a gateway
//     credential). A bearer token without a configured gateway route
//     (CLAUDE_CODE_OAUTH_TOKEN) is left out: its OAuth semantics were not
//     verified and it must not be assumed to behave like the token above.
//     When the provisioned settings.json carries other configuration but
//     no login of its own, a private augmented copy gains the apiKeyHelper
//     and the host file is never touched.
//   - pi:     the provider the launch argv actually names (--provider, or
//     a provider/id --model/--models pattern) -> that provider's primary
//     API-key variable -> auth.json {"<provider>": {"type": "api_key",
//     "key": ...}}. When the argv names no provider, the provisioned
//     settings.json's documented defaultProvider resolves the identity
//     the same way. Only that provider's key is mapped: keys of other
//     providers present in the host environment are dormant credentials
//     for this identity and never enter its state (Pi's own credential
//     precedence — runtime --api-key, stored auth.json, models.json
//     apiKey, then the provider's environment variables — is keyed on the
//     selected model's provider).
//
// ProvisionEnvLogin runs only when the private state directory carries no
// file-based login of its own: an existing provisioned auth.json or
// settings.json always governs. Host files are never read or mutated
// here, the credential never enters a process environment, and unknown
// CLI names do nothing. Bearer/OAuth environment logins (for example
// ANTHROPIC_AUTH_TOKEN or CLAUDE_CODE_OAUTH_TOKEN) have no native
// file/helper equivalent that stays out of child-process environments and
// are intentionally left out.
//
// The returned note is a bounded, secret-safe diagnostic for an env login
// that could not be mapped despite credentials being present in the host
// environment: a Pi launch argv that names no provider or names one
// without a documented API-key variable, a Claude ANTHROPIC_AUTH_TOKEN
// without usable ANTHROPIC_BASE_URL routing, or a configured-but-unusable
// routing value. It explains why an otherwise expected login stays
// unmapped; an empty note means either nothing was pending or the mapping
// succeeded.
func ProvisionEnvLogin(cli, state string, argv []string) (string, error) {
	switch cli {
	case "codex":
		return "", provisionCodexEnvLogin(state)
	case "claude":
		return provisionClaudeEnvLogin(state)
	case "pi":
		return provisionPiEnvLogin(state, argv)
	}
	return "", nil
}

func stateHas(state, name string) bool {
	_, err := os.Lstat(filepath.Join(state, name))
	return err == nil
}

func writePrivateFile(path, body string, mode os.FileMode) error {
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		return fmt.Errorf("provision %s: %w", filepath.Base(path), err)
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(path, mode) // umask safety
	}
	return nil
}

func provisionCodexEnvLogin(state string) error {
	if stateHas(state, "auth.json") {
		return nil
	}
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		return nil
	}
	body, err := json.Marshal(map[string]string{"OPENAI_API_KEY": key})
	if err != nil {
		return err
	}
	return writePrivateFile(filepath.Join(state, "auth.json"), string(body), 0o600)
}

func provisionClaudeEnvLogin(state string) (string, error) {
	// A file login in the provisioned state always governs, whatever the
	// host environment carries — including a token whose routing rule would
	// otherwise fail the mapping.
	settingsPath := filepath.Join(state, "settings.json")
	var doc map[string]json.RawMessage
	hasSettings := false
	if stateHas(state, "settings.json") {
		hasSettings = true
		// A settings.json that already configures its own apiKeyHelper is a
		// file login: it governs. Otherwise the host settings.json may carry
		// other configuration without any login of its own — augment it with
		// the native apiKeyHelper inside the private state directory. The
		// private entry is a link to the host file on Unix, so the link is
		// replaced by an augmented private copy and the host file is never
		// touched; provisioning is per-launch, so the next launch re-reads
		// the host configuration unchanged.
		host, err := os.ReadFile(settingsPath)
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(host, &doc); err != nil {
			return "", fmt.Errorf("parse settings.json: %w", err)
		}
		if doc == nil {
			// A literal `null` settings file parses into a nil map without an
			// error; treat it as an empty configuration, never panic on it.
			doc = map[string]json.RawMessage{}
		}
		if raw, ok := doc["apiKeyHelper"]; ok && string(raw) != "" && string(raw) != "null" && string(raw) != `""` {
			return "", nil // the settings file configures its own login
		}
	}
	if stateHas(state, ".credentials.json") {
		return "", nil // OAuth file login governs
	}
	key := os.Getenv("ANTHROPIC_API_KEY")
	token := os.Getenv("ANTHROPIC_AUTH_TOKEN")
	if key == "" && token == "" {
		return "", nil
	}
	base, configured, usable := ClaudeRoutingBaseURL()
	if configured && !usable {
		return "Claude env login stays unmapped: ANTHROPIC_BASE_URL is configured but is not a usable http(s) endpoint, so the credential would not keep its routing", nil
	}
	if token != "" && !configured {
		// Fail closed: the helper output reaches the vendor default endpoint
		// without its gateway route, which would disclose the gateway token
		// to the wrong party. Recoverable by configuring ANTHROPIC_BASE_URL.
		return "Claude ANTHROPIC_AUTH_TOKEN gateway login stays unmapped: no ANTHROPIC_BASE_URL routing is configured and the token would be sent to the vendor default endpoint", nil
	}
	// With routing configured the gateway credential is the token; an
	// ANTHROPIC_API_KEY without routing is the vendor-default login. One
	// helper value represents either: the installed CLI sends it as both
	// X-Api-Key and Authorization: Bearer (verified on the loopback).
	credential := key
	if configured && token != "" {
		credential = token
	}
	if hasSettings {
		if err := os.Remove(settingsPath); err != nil {
			return "", err
		}
		if err := writeClaudeHelperFiles(state, credential); err != nil {
			return "", err
		}
		doc["apiKeyHelper"], _ = json.Marshal(claudeHelperCommand(state))
		if base != "" {
			if err := claudeSettingsEnv(doc, base); err != nil {
				return "", err
			}
		}
		body, err := json.Marshal(doc)
		if err != nil {
			return "", err
		}
		return "", writePrivateFile(settingsPath, string(body), 0o600)
	}
	if err := writeClaudeHelperFiles(state, credential); err != nil {
		return "", err
	}
	settings := map[string]json.RawMessage{"apiKeyHelper": []byte(marshalString(claudeHelperCommand(state)))}
	if base != "" {
		if err := claudeSettingsEnv(settings, base); err != nil {
			return "", err
		}
	}
	body, err := json.Marshal(settings)
	if err != nil {
		return "", err
	}
	return "", writePrivateFile(settingsPath, string(body), 0o600)
}

// ClaudeRoutingBaseURL inspects the host routing environment. ANTHROPIC_BASE_URL
// is non-secret endpoint configuration the closed base environment scrubs, so a
// gateway-backed env login mapped without it would silently send the credential
// to the vendor default endpoint. The value is carried in the settings.json env
// block instead (the CLI applies it to its API client without exporting it to
// child processes — verified against an isolated loopback endpoint).
// The credential recognition (credrecog) reuses this exact rule so it never
// reports a routing effect the launch provisioning would not apply.
func ClaudeRoutingBaseURL() (base string, configured, usable bool) {
	base = strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL"))
	if base == "" {
		return "", false, false
	}
	configured = true
	if len(base) > 2048 || strings.ContainsFunc(base, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return base, true, false
	}
	u, err := url.Parse(base)
	usable = err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
	return base, configured, usable
}

// claudeSettingsEnv merges the routing entry into a settings document's
// env block, preserving entries the document already carries; a block that
// is not a string map is replaced by one.
func claudeSettingsEnv(doc map[string]json.RawMessage, base string) error {
	env := map[string]string{}
	if raw, ok := doc["env"]; ok {
		if json.Unmarshal(raw, &env) != nil {
			env = map[string]string{}
		}
	}
	env["ANTHROPIC_BASE_URL"] = base
	body, err := json.Marshal(env)
	if err != nil {
		return err
	}
	doc["env"] = body
	return nil
}

// marshalString renders a Go string as a JSON string value.
func marshalString(v string) string {
	body, _ := json.Marshal(v)
	return string(body)
}

// claudeHelperFile names the helper script installed in the private state
// directory — the one authoritative per-OS helper name, so the installed
// file and the settings.json command can never disagree. The helper reads
// the api-key file sitting next to itself through the invoked script path,
// whether or not CLAUDE_CONFIG_DIR is in the helper's environment.
func claudeHelperFile(state string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(state, "api-key-helper.cmd")
	}
	return filepath.Join(state, "api-key-helper.sh")
}

// claudeHelperCommand renders the apiKeyHelper settings value. The CLI
// executes that value as a shell command, so a state path containing
// spaces must arrive quoted: single-quoted for the POSIX shell, double-quoted
// for the Windows command interpreter.
func claudeHelperCommand(state string) string {
	path := claudeHelperFile(state)
	if runtime.GOOS == "windows" {
		return `"` + path + `"`
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// writeClaudeHelperFiles installs the private api-key file and the
// apiKeyHelper command that reads it through CLAUDE_CONFIG_DIR.
func writeClaudeHelperFiles(state, key string) error {
	if err := writePrivateFile(filepath.Join(state, "api-key"), key, 0o600); err != nil {
		return err
	}
	helperBody := "#!/bin/sh\ncat \"$(dirname \"$0\")/api-key\"\n"
	helperMode := os.FileMode(0o700)
	if runtime.GOOS == "windows" {
		helperBody = "@type \"%~dp0api-key\"\r\n"
		helperMode = 0o644
	}
	return writePrivateFile(claudeHelperFile(state), helperBody, helperMode)
}

// piEnvKeyLogins maps the documented Pi environment API-key logins to the
// auth.json provider id, taken from the installed Pi's own environment
// table. Providers whose env login needs additional non-credential
// configuration (Azure OpenAI, Google Vertex, the Cloudflare pair,
// GitHub Copilot) are left out: their key alone does not restore a
// working login.
var piEnvKeyLogins = map[string]string{
	"anthropic":             "ANTHROPIC_API_KEY",
	"openai":                "OPENAI_API_KEY",
	"ant-ling":              "ANT_LING_API_KEY",
	"deepseek":              "DEEPSEEK_API_KEY",
	"nvidia":                "NVIDIA_API_KEY",
	"google":                "GEMINI_API_KEY",
	"groq":                  "GROQ_API_KEY",
	"cerebras":              "CEREBRAS_API_KEY",
	"xai":                   "XAI_API_KEY",
	"typesafe":              "TYPESAFE_API_KEY",
	"radius":                "RADIUS_API_KEY",
	"openrouter":            "OPENROUTER_API_KEY",
	"vercel-ai-gateway":     "AI_GATEWAY_API_KEY",
	"zai":                   "ZAI_API_KEY",
	"zai-coding-cn":         "ZAI_CODING_CN_API_KEY",
	"mistral":               "MISTRAL_API_KEY",
	"minimax":               "MINIMAX_API_KEY",
	"minimax-cn":            "MINIMAX_CN_API_KEY",
	"moonshotai":            "MOONSHOT_API_KEY",
	"huggingface":           "HF_TOKEN",
	"fireworks":             "FIREWORKS_API_KEY",
	"together":              "TOGETHER_API_KEY",
	"baseten":               "BASETEN_API_KEY",
	"opencode":              "OPENCODE_API_KEY",
	"kimi-coding":           "KIMI_API_KEY",
	"meta":                  "META_API_KEY",
	"xiaomi":                "XIAOMI_API_KEY",
	"xiaomi-token-plan-cn":  "XIAOMI_TOKEN_PLAN_CN_API_KEY",
	"xiaomi-token-plan-ams": "XIAOMI_TOKEN_PLAN_AMS_API_KEY",
	"xiaomi-token-plan-sgp": "XIAOMI_TOKEN_PLAN_SGP_API_KEY",
	"qwen-token-plan":       "QWEN_TOKEN_PLAN_TEAM_API_KEY",
	"qwen-token-plan-cn":    "QWEN_TOKEN_PLAN_TEAM_CN_API_KEY",
}

// provisionPiEnvLogin maps only the launch argv's own provider key. The
// returned note explains a pending-but-unmapped env login; it never names
// or quotes a credential value.
func provisionPiEnvLogin(state string, argv []string) (string, error) {
	if stateHas(state, "auth.json") {
		return "", nil
	}
	provider := piArgvProvider(argv)
	if provider == "" {
		// No provider in the argv: the provisioned settings.json's documented
		// defaultProvider is the identity this state actually runs under
		// (Pi settings reference, "Model and thinking"). Resolving that
		// documented identity is not guessing; absent or ambiguous values
		// still keep the note below.
		provider = piSettingsProvider(state)
	}
	if provider == "" {
		if piAnyEnvKeySet() {
			return "Pi launch argv names no provider (--provider or a provider/id model pattern); provider API-key environment logins stay unmapped for this identity", nil
		}
		return "", nil
	}
	envKey, ok := piEnvKeyLogins[provider]
	if !ok {
		if piAnyEnvKeySet() {
			return fmt.Sprintf("Pi provider %.64q has no documented API-key environment login; not mapped for this identity", provider), nil
		}
		return "", nil
	}
	key := os.Getenv(envKey)
	if key == "" {
		return "", nil
	}
	doc := map[string]map[string]string{
		provider: {"type": "api_key", "key": key},
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	return "", writePrivateFile(filepath.Join(state, "auth.json"), string(body), 0o600)
}

// piSettingsProvider reads the documented defaultProvider from the
// provisioned state's settings.json. A missing, empty or non-string value
// resolves to "" — genuine ambiguity is reported by the caller's note, not
// guessed away. Project-level settings are outside the provisioned state
// and are never read here.
func piSettingsProvider(state string) string {
	raw, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		DefaultProvider string `json:"defaultProvider"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return piBoundProvider(doc.DefaultProvider)
}

// piArgvProvider resolves the provider a Pi launch argv itself names,
// following the installed Pi CLI contract: `--provider <name>` restricts
// the model lookup to one provider, and `--model`/`--models` patterns
// accept a `provider/id` form (with an optional `:<thinking>` suffix after
// the id). An argv that names no provider resolves to "" — Pi then runs on
// its configured default model, whose provider is a configuration fact
// this mapping never guesses.
func piArgvProvider(argv []string) string {
	for i := 0; i < len(argv); i++ {
		if i > 0 && argv[i] == "--" {
			break
		}
		switch {
		case argv[i] == "--provider" && i+1 < len(argv):
			return piBoundProvider(argv[i+1])
		case strings.HasPrefix(argv[i], "--provider="):
			return piBoundProvider(strings.TrimPrefix(argv[i], "--provider="))
		case (argv[i] == "--model" || argv[i] == "--models") && i+1 < len(argv):
			pattern := strings.SplitN(argv[i+1], ",", 2)[0]
			if provider, _, ok := strings.Cut(pattern, "/"); ok {
				return piBoundProvider(provider)
			}
		}
	}
	return ""
}

// piBoundProvider keeps a resolved provider name bounded and secret-safe
// for diagnostics.
func piBoundProvider(value string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 {
			return -1
		}
		return r
	}, value))
}

// piAnyEnvKeySet reports whether any documented provider API-key variable
// carries a value in this process.
func piAnyEnvKeySet() bool {
	for _, envKey := range piEnvKeyLogins {
		if os.Getenv(envKey) != "" {
			return true
		}
	}
	return false
}

// PiDocumentedProvider reports whether provider is one of the documented
// Pi providers in the installed Pi's own environment table — the table the
// launch mapping trusts. Only a documented provider may be reported as a
// builtin service identity; any other name is a local label that stays
// unresolved without explicit endpoint evidence.
func PiDocumentedProvider(provider string) bool {
	_, ok := piEnvKeyLogins[provider]
	return ok
}

// PiProviderEnvKey returns the documented API-key environment variable of
// one documented Pi provider — the last link of the launch credential
// precedence (runtime --api-key, stored auth.json, models.json apiKey,
// then this variable).
func PiProviderEnvKey(provider string) (string, bool) {
	envKey, ok := piEnvKeyLogins[provider]
	return envKey, ok
}

// PiAnyEnvKeySet reports whether any documented provider API-key variable
// carries a value in this process. A caller that cannot name the provider
// a binding runs under uses this to tell a provably absent credential
// apart from one it cannot attribute.
func PiAnyEnvKeySet() bool {
	return piAnyEnvKeySet()
}

// CredentialEnvNames returns the documented provider API-key environment
// variable names, sorted. Consumers use the list for hermetic tests and
// for secret-safety filters, never to map a login.
func CredentialEnvNames() []string {
	names := make([]string, 0, len(piEnvKeyLogins))
	for _, envKey := range piEnvKeyLogins {
		names = append(names, envKey)
	}
	sort.Strings(names)
	return names
}

// CredentialEnvMaterial reports whether value equals the current value of
// any documented provider API-key variable. A configuration label that
// carries credential material must never be reported as a model or
// provider name; callers filter such labels out before reporting.
func CredentialEnvMaterial(value string) bool {
	if value == "" {
		return false
	}
	for _, envKey := range piEnvKeyLogins {
		if os.Getenv(envKey) == value {
			return true
		}
	}
	return false
}
