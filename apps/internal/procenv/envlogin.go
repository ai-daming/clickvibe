package procenv

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
//     variable would be). When the provisioned settings.json carries other
//     configuration but no login of its own, a private augmented copy
//     gains the apiKeyHelper and the host file is never touched.
//   - pi:     the provider's primary API-key variable -> auth.json
//     {"<provider>": {"type": "api_key", "key": ...}}
//
// ProvisionEnvLogin runs only when the private state directory carries no
// file-based login of its own: an existing provisioned auth.json or
// settings.json always governs. Host files are never read or mutated
// here, the credential never enters a process environment, and unknown
// CLI names do nothing. Bearer/OAuth environment logins (for example
// ANTHROPIC_AUTH_TOKEN or CLAUDE_CODE_OAUTH_TOKEN) have no native
// file/helper equivalent that stays out of child-process environments and
// are intentionally left out.
func ProvisionEnvLogin(cli, state string) error {
	switch cli {
	case "codex":
		return provisionCodexEnvLogin(state)
	case "claude":
		return provisionClaudeEnvLogin(state)
	case "pi":
		return provisionPiEnvLogin(state)
	}
	return nil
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

func provisionClaudeEnvLogin(state string) error {
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		return nil
	}
	settingsPath := filepath.Join(state, "settings.json")
	if stateHas(state, "settings.json") {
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
			return err
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(host, &doc); err != nil {
			return fmt.Errorf("parse settings.json: %w", err)
		}
		if raw, ok := doc["apiKeyHelper"]; ok && string(raw) != "" && string(raw) != "null" && string(raw) != `""` {
			return nil // the settings file configures its own login
		}
		if err := os.Remove(settingsPath); err != nil {
			return err
		}
		if err := writeClaudeHelperFiles(state, key); err != nil {
			return err
		}
		doc["apiKeyHelper"], _ = json.Marshal(claudeHelperPath(state))
		body, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		return writePrivateFile(settingsPath, string(body), 0o600)
	}
	if stateHas(state, ".credentials.json") {
		return nil // OAuth file login governs
	}
	if err := writeClaudeHelperFiles(state, key); err != nil {
		return err
	}
	helper := claudeHelperPath(state)
	body, err := json.Marshal(map[string]string{"apiKeyHelper": helper})
	if err != nil {
		return err
	}
	return writePrivateFile(settingsPath, string(body), 0o600)
}

// writeClaudeHelperFiles installs the private api-key file and the
// apiKeyHelper command that reads it through CLAUDE_CONFIG_DIR.
func writeClaudeHelperFiles(state, key string) error {
	if err := writePrivateFile(filepath.Join(state, "api-key"), key, 0o600); err != nil {
		return err
	}
	helper := claudeHelperPath(state)
	// Self-locating through the invoked script path: the key file sits next
	// to the helper, whether or not CLAUDE_CONFIG_DIR is in the helper's
	// environment.
	helperBody := "#!/bin/sh\ncat \"$(dirname \"$0\")/api-key\"\n"
	helperMode := os.FileMode(0o700)
	if runtime.GOOS == "windows" {
		helper = filepath.Join(state, "api-key-helper.cmd")
		helperBody = "@type \"%~dp0api-key\"\r\n"
		helperMode = 0o644
	}
	return writePrivateFile(helper, helperBody, helperMode)
}

// claudeHelperPath names the apiKeyHelper command inside the private state
// directory (the Unix form). The helper reads the api-key file sitting next
// to itself through the invoked script path.
func claudeHelperPath(state string) string {
	return filepath.Join(state, "api-key-helper.sh")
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

func provisionPiEnvLogin(state string) error {
	if stateHas(state, "auth.json") {
		return nil
	}
	doc := map[string]map[string]string{}
	for provider, envKey := range piEnvKeyLogins {
		if key := os.Getenv(envKey); key != "" {
			doc[provider] = map[string]string{"type": "api_key", "key": key}
		}
	}
	if len(doc) == 0 {
		return nil
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return writePrivateFile(filepath.Join(state, "auth.json"), string(body), 0o600)
}
