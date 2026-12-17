package codexhome

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// ServiceKey applies the same selection in discussion and execution.
// An explicitly configured native provider owns its own credentials.
func (cfg Config) ServiceKey(getenv func(string) string) (string, string) {
	if cfg.ModelProvider == "" || cfg.ModelProvider == "openai" {
		for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY"} {
			if v := getenv(name); strings.TrimSpace(v) != "" {
				return name, v
			}
		}
	}
	return "", ""
}

// Discussion configures the isolated app-server without bringing user
// tools, plugins, hooks or project instructions into a read-only turn.
// A named ClickVibe connection bypasses this function entirely.
func Discussion(home, policy string, getenv func(string) string) (string, []string, error) {
	src, err := NativeDir(getenv)
	if err != nil {
		return "", nil, errors.New("Codex login directory unavailable")
	}
	cfg, err := ReadConfig(src)
	if err != nil {
		return "", nil, err
	}
	provider := cfg.Providers[cfg.ModelProvider]
	cfg.Providers = nil
	env, err := providerEnv(provider, getenv)
	if err != nil {
		return "", nil, err
	}
	// The built-in app-server provider uses the CLI login file, even
	// when the service received its key in the environment.
	if _, key := cfg.ServiceKey(getenv); key != "" {
		if url := strings.TrimSpace(getenv("OPENAI_BASE_URL")); url != "" {
			cfg.OpenAIBaseURL = url
		}
		auth, _ := json.Marshal(map[string]string{"auth_mode": "apikey", "OPENAI_API_KEY": key})
		if err := os.WriteFile(filepath.Join(home, "auth.json"), auth, 0600); err != nil {
			return "", nil, errors.New("private CLI credentials unavailable")
		}
	} else if provider == nil || provider["requires_openai_auth"] == true {
		if err := LinkLogin(home, src); err != nil {
			return "", nil, errors.New("Codex login unavailable")
		}
	}
	// Write model preferences before the policy's first table. Provider
	// definitions have their own table and must come after scalar settings.
	scalar, err := toml.Marshal(cfg)
	if err != nil {
		return "", nil, errors.New("invalid Codex connection settings")
	}
	if provider != nil {
		tables, err := toml.Marshal(Config{Providers: map[string]map[string]any{cfg.ModelProvider: provider}})
		if err != nil {
			return "", nil, errors.New("invalid Codex provider settings")
		}
		policy += "\n" + string(tables)
	}
	return string(scalar) + "\n" + policy, env, nil
}

// Export only the environment references of the selected provider. A
// provider may reuse its API key in one or more custom HTTP headers.
func providerEnv(provider map[string]any, getenv func(string) string) ([]string, error) {
	var names, env []string
	if key, _ := provider["env_key"].(string); key != "" {
		names = append(names, key)
	}
	headers, _ := provider["env_http_headers"].(map[string]any)
	for _, ref := range headers {
		if key, _ := ref.(string); key != "" {
			names = append(names, key)
		}
	}
	slices.Sort(names)
	for _, key := range slices.Compact(names) {
		upper := strings.ToUpper(key)
		switch upper {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_CONFIG_DIR":
			return nil, errors.New("reserved Codex provider credential")
		}
		if strings.HasPrefix(upper, "CLICKVIBE_") || strings.HasPrefix(upper, "FEISHU_") || strings.HasPrefix(upper, "LARK_") || strings.ContainsAny(key, "=\x00") {
			return nil, errors.New("reserved Codex provider credential")
		}
		if value := getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env, nil
}
