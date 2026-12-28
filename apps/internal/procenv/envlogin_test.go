package procenv

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestProvisionEnvLoginCodexWritesPrivateAuth(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "synthetic-key-1015")
	state := t.TempDir()
	if err := ProvisionEnvLogin("codex", state); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(state, "auth.json"))
	if err != nil {
		t.Fatalf("auth.json: %v", err)
	}
	var doc map[string]string
	if err := json.Unmarshal(data, &doc); err != nil || doc["OPENAI_API_KEY"] != "synthetic-key-1015" {
		t.Fatalf("auth.json content: %q %v", data, err)
	}
	if info, err := os.Stat(filepath.Join(state, "auth.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("auth.json mode: %v %v", info, err)
	}
}

func TestProvisionEnvLoginCodexKeepsExistingFileLogin(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "synthetic-key-1015")
	state := t.TempDir()
	existing := filepath.Join(state, "auth.json")
	if err := os.WriteFile(existing, []byte(`{"OPENAI_API_KEY":"file-login"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ProvisionEnvLogin("codex", state); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	data, _ := os.ReadFile(existing)
	if string(data) != `{"OPENAI_API_KEY":"file-login"}` {
		t.Fatalf("file login overwritten: %q", data)
	}
}

func TestProvisionEnvLoginClaudeHelperProducesTheKey(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	if err := ProvisionEnvLogin("claude", state); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	var settings struct {
		APIKeyHelper string `json:"apiKeyHelper"`
	}
	data, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil || json.Unmarshal(data, &settings) != nil || settings.APIKeyHelper == "" {
		t.Fatalf("settings.json: %q %v", data, err)
	}
	if !filepath.IsAbs(settings.APIKeyHelper) {
		t.Fatalf("apiKeyHelper is not absolute: %q", settings.APIKeyHelper)
	}
	// The helper executes as a real process and prints the key from the
	// private file — the exact mechanism the CLI uses at request time.
	out, err := runHelper(t, settings.APIKeyHelper, state)
	if err != nil || strings.TrimSpace(out) != "synthetic-anthropic-1015" {
		t.Fatalf("helper output: %q %v", out, err)
	}
}

func runHelper(t *testing.T, helper, state string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", helper)
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", helper)
	}
	// No CLAUDE_CONFIG_DIR in the child environment on purpose: the helper
	// must locate its key file through the invoked script path.
	cmd.Env = nil
	out, err := cmd.Output()
	return string(out), err
}

func TestProvisionEnvLoginClaudeKeepsExistingFileLogin(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	existing := filepath.Join(state, "settings.json")
	if err := os.WriteFile(existing, []byte(`{"apiKeyHelper":"host-helper.sh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ProvisionEnvLogin("claude", state); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	data, _ := os.ReadFile(existing)
	if string(data) != `{"apiKeyHelper":"host-helper.sh"}` {
		t.Fatalf("host settings touched: %q", data)
	}
	if _, err := os.Stat(filepath.Join(state, "api-key")); err == nil {
		t.Fatalf("api-key written despite an existing settings.json")
	}
}

func TestProvisionEnvLoginClaudeAugmentsSettingsWithoutLogin(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	settings := filepath.Join(state, "settings.json")
	// The Unix private entry is a link to the host settings file: replacing
	// it must leave the link target untouched.
	home := t.TempDir()
	hostSettings := filepath.Join(home, "settings.json")
	if err := os.WriteFile(hostSettings, []byte(`{"model":"claude-x","hooks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSettings, settings); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := ProvisionEnvLogin("claude", state); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	var doc map[string]json.RawMessage
	data, err := os.ReadFile(settings)
	if err != nil || json.Unmarshal(data, &doc) != nil {
		t.Fatalf("augmented settings.json: %q %v", data, err)
	}
	if string(doc["model"]) != `"claude-x"` {
		t.Fatalf("host settings content lost: %q", data)
	}
	if string(doc["hooks"]) == "" || string(doc["apiKeyHelper"]) == "" {
		t.Fatalf("augmentation incomplete: %q", data)
	}
	after, err := os.ReadFile(hostSettings)
	if err != nil || string(after) != `{"model":"claude-x","hooks":{}}` {
		t.Fatalf("host settings.json was touched: %q %v", after, err)
	}
}

func TestProvisionEnvLoginClaudeCredentialsFileGoverns(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, ".credentials.json"), []byte(`{"claudeAiOauth":"file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ProvisionEnvLogin("claude", state); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "settings.json")); err == nil {
		t.Fatalf("settings.json written despite an existing .credentials.json")
	}
}

func TestProvisionEnvLoginPiWritesProviderAuth(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	t.Setenv("OPENAI_API_KEY", "synthetic-openai-1015")
	t.Setenv("DEEPSEEK_API_KEY", "synthetic-deepseek-1015")
	state := t.TempDir()
	if err := ProvisionEnvLogin("pi", state); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(state, "auth.json"))
	if err != nil {
		t.Fatalf("auth.json: %v", err)
	}
	var doc map[string]struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("auth.json parse: %v", err)
	}
	if doc["anthropic"].Type != "api_key" || doc["anthropic"].Key != "synthetic-anthropic-1015" {
		t.Fatalf("anthropic credential: %+v", doc["anthropic"])
	}
	if doc["openai"].Key != "synthetic-openai-1015" || doc["deepseek"].Key != "synthetic-deepseek-1015" {
		t.Fatalf("provider credentials: %+v", doc)
	}
	if _, ok := doc["azure"]; ok {
		t.Fatalf("provider needing extra configuration was mapped: %+v", doc)
	}
}

func TestProvisionEnvLoginPiKeepsExistingAuth(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	existing := filepath.Join(state, "auth.json")
	if err := os.WriteFile(existing, []byte(`{"zai":{"type":"api_key","key":"file-login"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ProvisionEnvLogin("pi", state); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	data, _ := os.ReadFile(existing)
	if string(data) != `{"zai":{"type":"api_key","key":"file-login"}}` {
		t.Fatalf("host auth touched: %q", data)
	}
}

func TestProvisionEnvLoginWithoutAmbientCredentialDoesNothing(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	state := t.TempDir()
	for _, cli := range []string{"codex", "claude", "pi", "unknown"} {
		if err := ProvisionEnvLogin(cli, state); err != nil {
			t.Fatalf("%s: %v", cli, err)
		}
	}
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("state written without an ambient credential: %v", entries)
	}
}
