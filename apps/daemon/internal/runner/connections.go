package runner

// Explicit model-connection selection for agent launches. A selected profile
// is per-process only: the credential travels in the child environment under
// names computed here, ambient route variables of the same tool are removed,
// and no secret value ever reaches arguments, files or diagnostics.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/cliauth"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/internal/codexhome"
)

// profileKey namespaces a configured connection name inside the native
// configuration of the selected tool so it can never collide with a
// built-in provider entry.
func profileKey(name string) string { return "clickvibe_" + name }

const claudeProviderTokenEnv = "CLICKVIBE_CLAUDE_PROVIDER_TOKEN"

// Ambient variables that would route the tool to a different peer when an
// explicit profile is selected. They are stripped from the inherited child
// environment so the selected endpoint is the only route.
var (
	// claudeRouteEnv strips every variable that could reroute an explicit
	// Claude launch away from the selected endpoint: credentials, the base
	// URL, the default model alias, the cloud-provider switches and custom
	// seeded headers.
	claudeRouteEnv = []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL",
		"ANTHROPIC_CUSTOM_HEADERS", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_SECURESTORAGE_CONFIG_DIR",
	}
	codexRouteEnv = []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "OPENAI_BASE_URL"}
	piRouteEnv    = append([]string{"PI_CODING_AGENT_DIR"}, cliauth.PiCredentialEnv...)
)

// resolveConnection resolves the profile selected by a role. The returned
// credential value is only for child environment construction: it must
// never be logged, and errors name the variable, not the value.
func (cli CLI) resolveConnection(role config.Role) (string, config.ModelConnection, string, error) {
	name := strings.TrimSpace(role.Provider)
	if name == "" {
		if role.Backend == config.BackendCodex {
			conn, value, err := cli.codexServiceKey()
			return "", conn, value, err
		}
		return "", config.ModelConnection{}, "", nil
	}
	conn, ok := cli.ModelConnections[name]
	if !ok {
		return "", config.ModelConnection{}, "", fmt.Errorf("%s provider %q does not match any configured model connection", role.Backend, name)
	}
	credEnv := conn.CredentialEnv
	if credEnv == "" || blockedChildEnv[credEnv] || githubCredentialEnv(credEnv) || strings.HasPrefix(credEnv, "CLICKVIBE_") || credEnv == cli.ControlTokenEnv {
		return "", config.ModelConnection{}, "", fmt.Errorf("provider %q declares a reserved credential environment variable", name)
	}
	value := os.Getenv(credEnv)
	if strings.TrimSpace(value) == "" {
		return "", config.ModelConnection{}, "", fmt.Errorf("%s provider %q requires credential environment variable %s, which is not set", role.Backend, name, credEnv)
	}
	return name, conn, value, nil
}

// Native CLIs cannot borrow credentials owned by the daemon or a profile.
func (cli CLI) nativeEnv(name string) string {
	if cliauth.ReservedEnv(cli.ControlTokenEnv, cli.ModelConnections)[name] {
		return ""
	}
	return os.Getenv(name)
}

// Codex app-server does not enable the CLI's API-key environment login.
// Give it a Responses provider referencing the variable by name, so no key
// is stored in a session, passed in argv or written to the shim journal.
// A CLI-configured provider already owns the endpoint and its auth scheme.
func (cli CLI) codexServiceKey() (config.ModelConnection, string, error) {
	if strings.TrimSpace(cli.nativeEnv("OPENAI_API_KEY")) == "" && strings.TrimSpace(cli.nativeEnv("CODEX_API_KEY")) == "" {
		return config.ModelConnection{}, "", nil
	}
	home, err := codexhome.NativeDir(cli.nativeEnv)
	if err != nil {
		return config.ModelConnection{}, "", fmt.Errorf("resolve Codex home: %w", err)
	}
	cfg, err := codexhome.ReadConfig(home)
	if err != nil {
		return config.ModelConnection{}, "", err
	}
	name, key := cfg.ServiceKey(cli.nativeEnv)
	if name == "" {
		return config.ModelConnection{}, "", nil
	}
	base := strings.TrimSpace(cli.nativeEnv("OPENAI_BASE_URL"))
	if base == "" {
		base = cfg.OpenAIBaseURL
	}
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	// As with named connections, never propagate URL credentials to argv.
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return config.ModelConnection{}, "", fmt.Errorf("Codex OPENAI_BASE_URL must be an HTTP(S) endpoint without credentials, query or fragment")
	}
	return config.ModelConnection{Protocol: config.ProtocolOpenAIResponses, BaseURL: base, CredentialEnv: name}, key, nil
}

// githubCredentialEnv guards the GitHub credential names defensively; the
// config layer rejects them, but the runner must not trust external maps.
func githubCredentialEnv(name string) bool {
	switch name {
	case "GH_TOKEN", "GITHUB_TOKEN", "GH_CONFIG_DIR", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
		return true
	}
	return false
}

// applyConnection prepares the per-process connection environment for a
// launch: it returns the internal child environment additions and mutates
// nothing else. Pi additionally receives an isolated agent directory whose
// models.json selects the endpoint by profile; sessions stay in the role's
// own session directory.
func (cli CLI) applyConnection(cfg *SessionConfig, name string, conn config.ModelConnection, value string) (map[string]string, error) {
	env := map[string]string{}
	switch cfg.Role.Backend {
	case config.BackendClaude:
		// Flag settings override the route in user and project settings while
		// preserving their tool permissions. The helper resolves the selected
		// credential at runtime without putting its value in the flag.
		settings := struct {
			Env          map[string]string `json:"env"`
			APIKeyHelper string            `json:"apiKeyHelper"`
		}{
			Env:          make(map[string]string, len(claudeRouteEnv)),
			APIKeyHelper: `printf '%s\n' "$` + claudeProviderTokenEnv + `"`,
		}
		for _, key := range claudeRouteEnv {
			settings.Env[key] = ""
		}
		settings.Env["ANTHROPIC_BASE_URL"] = conn.BaseURL
		raw, err := json.Marshal(settings)
		if err != nil {
			return nil, fmt.Errorf("encode Claude provider settings: %w", err)
		}
		cfg.claudeSettings = string(raw)
		env["ANTHROPIC_BASE_URL"] = conn.BaseURL
		env[claudeProviderTokenEnv] = value
	case config.BackendCodex:
		cfg.codexConnection = &conn
		env[conn.CredentialEnv] = value
	case config.BackendPi:
		model := strings.TrimSpace(cfg.Role.Model)
		if model == "" || model == "default" {
			return nil, fmt.Errorf("pi provider %q requires a concrete model", name)
		}
		if cfg.SessionDir == "" {
			return nil, fmt.Errorf("pi provider %q requires a session directory", name)
		}
		dir, err := writePiAgentHome(cfg.SessionDir, name, conn, model)
		if err != nil {
			return nil, err
		}
		env["PI_CODING_AGENT_DIR"] = dir
		env[conn.CredentialEnv] = value
	default:
		return nil, fmt.Errorf("provider connections are not supported with the %s backend", cfg.Role.Backend)
	}
	return env, nil
}

// writePiAgentHome materializes Pi's isolated native configuration beneath
// the role's session directory. The models.json references the credential
// by environment-variable name; the key value itself is never written.
func writePiAgentHome(sessionDir, name string, conn config.ModelConnection, model string) (string, error) {
	dir := filepath.Join(sessionDir, "agent-home", profileKey(name))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("prepare %s provider configuration: %w", name, err)
	}
	doc := map[string]any{
		"providers": map[string]any{
			profileKey(name): map[string]any{
				"baseUrl": conn.BaseURL,
				"api":     conn.Protocol,
				"apiKey":  "$" + conn.CredentialEnv,
				"models":  []any{map[string]any{"id": model}},
			},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	target := filepath.Join(dir, "models.json")
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return "", fmt.Errorf("write %s provider configuration: %w", name, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("install %s provider configuration: %w", name, err)
	}
	return dir, nil
}
