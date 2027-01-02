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
	if _, err := ProvisionEnvLogin("codex", state, nil); err != nil {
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
	if _, err := ProvisionEnvLogin("codex", state, nil); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	data, _ := os.ReadFile(existing)
	if string(data) != `{"OPENAI_API_KEY":"file-login"}` {
		t.Fatalf("file login overwritten: %q", data)
	}
}

// TestProvisionEnvLoginClaudeHelperProducesTheKey: the settings.json
// apiKeyHelper value is a shell command; executed the way the CLI runs it
// (through a shell), it yields the key — including a state path containing
// spaces, which proves the command quoting.
func TestProvisionEnvLoginClaudeHelperProducesTheKey(t *testing.T) {
	// Isolate documented ambient gateway/profile variables: the test's own
	// synthetic ANTHROPIC_API_KEY must be the only credential source, so a
	// session carrying a gateway login (exactly the shape #1015 keeps
	// compatible) cannot steer the provisioning or leak into assertions.
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := filepath.Join(t.TempDir(), "state dir with spaces")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionEnvLogin("claude", state, nil); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	var settings struct {
		APIKeyHelper string `json:"apiKeyHelper"`
	}
	data, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil || json.Unmarshal(data, &settings) != nil || settings.APIKeyHelper == "" {
		t.Fatalf("settings.json: %q %v", data, err)
	}
	if runtime.GOOS != "windows" && !strings.HasPrefix(settings.APIKeyHelper, "'") {
		t.Fatalf("apiKeyHelper command is not shell-quoted: %q", settings.APIKeyHelper)
	}
	// One authoritative helper: the installed file is exactly what the
	// command names once unquoted.
	unquoted := strings.Trim(settings.APIKeyHelper, `"'`)
	if unquoted != claudeHelperFile(state) {
		t.Fatalf("settings command %q does not name the installed helper %q", settings.APIKeyHelper, claudeHelperFile(state))
	}
	if _, err := os.Stat(unquoted); err != nil {
		t.Fatalf("installed helper: %v", err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX helper execution")
	}
	helper := exec.Command("sh", "-c", settings.APIKeyHelper)
	out, err := helper.Output()
	if err != nil || !strings.Contains(string(out), "synthetic-anthropic-1015") {
		// The helper output is credential material: report shape, not value.
		t.Fatalf("apiKeyHelper output unusable: len=%d err=%v", len(out), err)
	}
	if info, err := os.Stat(filepath.Join(state, "api-key")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("api-key mode: %v %v", info, err)
	}
}

func TestProvisionEnvLoginClaudeKeepsExistingFileLogin(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	existing := filepath.Join(state, "settings.json")
	if err := os.WriteFile(existing, []byte(`{"apiKeyHelper":"host-helper.sh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionEnvLogin("claude", state, nil); err != nil {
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
	if _, err := ProvisionEnvLogin("claude", state, nil); err != nil {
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

// A literal `null` settings file parses into a nil map without an error;
// augmentation must treat it as empty configuration, never panic.
func TestProvisionEnvLoginClaudeNullSettingsDoesNotPanic(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "settings.json"), []byte(`null`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionEnvLogin("claude", state, nil); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	var doc map[string]json.RawMessage
	data, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil || json.Unmarshal(data, &doc) != nil {
		t.Fatalf("augmented settings.json: %q %v", data, err)
	}
	if string(doc["apiKeyHelper"]) == "" {
		t.Fatalf("null settings was not augmented: %q", data)
	}
}

func TestProvisionEnvLoginClaudeCredentialsFileGoverns(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, ".credentials.json"), []byte(`{"claudeAiOauth":"file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionEnvLogin("claude", state, nil); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "settings.json")); err == nil {
		t.Fatalf("settings.json written despite an existing .credentials.json")
	}
}

func TestProvisionEnvLoginPiWritesNamedProviderOnly(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	t.Setenv("OPENAI_API_KEY", "synthetic-openai-1015")
	t.Setenv("DEEPSEEK_API_KEY", "synthetic-deepseek-1015")
	// The provider the launch argv itself names governs: the other host
	// keys are dormant credentials for this identity and never enter it.
	for _, argv := range [][]string{
		{"pi", "-p", "--provider", "anthropic", "--model", "claude-x"},
		{"pi", "-p", "--model", "anthropic/claude-sonnet-4:high"},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			state := t.TempDir()
			note, err := ProvisionEnvLogin("pi", state, argv)
			if err != nil || note != "" {
				t.Fatalf("ProvisionEnvLogin: note %q error %v", note, err)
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
			if _, ok := doc["openai"]; ok {
				t.Fatalf("dormant host OPENAI_API_KEY entered the identity: %+v", doc)
			}
			if _, ok := doc["deepseek"]; ok {
				t.Fatalf("dormant host DEEPSEEK_API_KEY entered the identity: %+v", doc)
			}
		})
	}
}

func TestProvisionEnvLoginPiWithoutNamedProviderNotesAndSkips(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	note, err := ProvisionEnvLogin("pi", state, []string{"pi", "-p"})
	if err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	if note == "" {
		t.Fatal("an unmapped pending env login produced no diagnostic note")
	}
	if strings.Contains(note, "synthetic-anthropic-1015") {
		t.Fatalf("the diagnostic note quotes a credential value: %q", note)
	}
	if _, err := os.Stat(filepath.Join(state, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("auth.json written without a named provider: %v", err)
	}
}

func TestProvisionEnvLoginPiUnknownProviderNotesAndSkips(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	note, err := ProvisionEnvLogin("pi", state, []string{"pi", "-p", "--provider", "google-vertex", "--model", "x"})
	if err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	if note == "" || !strings.Contains(note, "google-vertex") {
		t.Fatalf("an unknown provider produced no evidence-bearing note: %q", note)
	}
	if _, err := os.Stat(filepath.Join(state, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("auth.json written for an undocumented provider: %v", err)
	}
}

func TestProvisionEnvLoginPiNamedProviderWithoutEnvKeyDoesNothing(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	state := t.TempDir()
	note, err := ProvisionEnvLogin("pi", state, []string{"pi", "-p", "--provider", "openai"})
	if err != nil || note != "" {
		t.Fatalf("ProvisionEnvLogin: note %q error %v", note, err)
	}
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("state written without a matching env credential: %v", entries)
	}
}

func TestProvisionEnvLoginPiKeepsExistingAuth(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	existing := filepath.Join(state, "auth.json")
	if err := os.WriteFile(existing, []byte(`{"zai":{"type":"api_key","key":"file-login"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionEnvLogin("pi", state, []string{"pi", "-p", "--provider", "anthropic"}); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	data, _ := os.ReadFile(existing)
	if string(data) != `{"zai":{"type":"api_key","key":"file-login"}}` {
		t.Fatalf("host auth touched: %q", data)
	}
}

func TestProvisionEnvLoginWithoutAmbientCredentialDoesNothing(t *testing.T) {
	// Ambient gateway/profile variables are credentials in their own right:
	// clear them so "no ambient credential" holds even in sessions that
	// carry a documented gateway login. Every documented provider API-key
	// name counts as an ambient credential for the no-provider Pi note, so
	// the test derives the full set from CredentialEnvNames() instead of a
	// stale hand-picked subset; the Claude gateway/profile routing
	// variables ride alongside because they are logins in their own right.
	for _, envKey := range CredentialEnvNames() {
		t.Setenv(envKey, "")
	}
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	state := t.TempDir()
	for _, cli := range []string{"codex", "claude", "pi", "unknown"} {
		if note, err := ProvisionEnvLogin(cli, state, nil); err != nil || note != "" {
			t.Fatalf("%s: note %q error %v", cli, note, err)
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

// ANTHROPIC_AUTH_TOKEN gateway logins map through the same apiKeyHelper
// (the installed CLI sends its output as Authorization: Bearer as well as
// X-Api-Key), but only together with their non-secret ANTHROPIC_BASE_URL
// routing. Without routing the token would reach the vendor default
// endpoint: fail closed with a recoverable note, write nothing.
func TestProvisionEnvLoginClaudeAuthTokenWithoutRoutingFailsClosed(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "synthetic-gateway-token-1015")
	state := t.TempDir()
	note, err := ProvisionEnvLogin("claude", state, nil)
	if err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	if note == "" || !strings.Contains(note, "ANTHROPIC_BASE_URL") {
		t.Fatalf("no fail-closed note for an unrouteable token: %q", note)
	}
	if strings.Contains(note, "synthetic-gateway-token-1015") {
		t.Fatalf("the note quotes a credential value: %q", note)
	}
	if entries, _ := os.ReadDir(state); len(entries) != 0 {
		t.Fatalf("state written for a token without routing: %v", entries)
	}
}

// With routing configured the token maps through the helper and the
// non-secret endpoint rides in the settings.json env block, never in a
// process environment.
func TestProvisionEnvLoginClaudeAuthTokenWithRoutingMapsHelperAndEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "https://gateway.example.internal/api")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "synthetic-gateway-token-1015")
	t.Setenv("ANTHROPIC_API_KEY", "")
	state := filepath.Join(t.TempDir(), "state dir with spaces")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionEnvLogin("claude", state, nil); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	var settings struct {
		APIKeyHelper string            `json:"apiKeyHelper"`
		Env          map[string]string `json:"env"`
	}
	data, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil || json.Unmarshal(data, &settings) != nil {
		t.Fatalf("settings.json: %q %v", data, err)
	}
	if settings.APIKeyHelper == "" {
		t.Fatalf("no apiKeyHelper: %q", data)
	}
	if settings.Env["ANTHROPIC_BASE_URL"] != "https://gateway.example.internal/api" {
		t.Fatalf("routing not preserved: %q", data)
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX helper execution")
	}
	out, err := exec.Command("sh", "-c", settings.APIKeyHelper).Output()
	if err != nil || !strings.Contains(string(out), "synthetic-gateway-token-1015") {
		t.Fatalf("apiKeyHelper output: %q %v", out, err)
	}
}

// An API-key login keeps its routing too when one is configured, and an
// existing env block is merged, not clobbered.
func TestProvisionEnvLoginClaudeApiKeyAugmentationMergesRoutingEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "https://gateway.example.internal/api")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"model":"claude-x","env":{"OTHER":"keep"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionEnvLogin("claude", state, nil); err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	var settings struct {
		Model string            `json:"model"`
		Env   map[string]string `json:"env"`
	}
	data, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil || json.Unmarshal(data, &settings) != nil {
		t.Fatalf("settings.json: %q %v", data, err)
	}
	if settings.Model != "claude-x" || settings.Env["OTHER"] != "keep" {
		t.Fatalf("existing configuration lost: %q", data)
	}
	if settings.Env["ANTHROPIC_BASE_URL"] != "https://gateway.example.internal/api" {
		t.Fatalf("routing not merged: %q", data)
	}
}

// A configured-but-unusable routing value fails closed for key logins as
// well: the credential would not keep the endpoint its host login used.
func TestProvisionEnvLoginClaudeUnusableRoutingFailsClosed(t *testing.T) {
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", "not a url")
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	note, err := ProvisionEnvLogin("claude", state, nil)
	if err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	if note == "" {
		t.Fatal("no fail-closed note for an unusable routing value")
	}
	if entries, _ := os.ReadDir(state); len(entries) != 0 {
		t.Fatalf("state written despite unusable routing: %v", entries)
	}
}

// With no routing configured an ANTHROPIC_API_KEY login maps as before:
// the vendor default endpoint is that login's own endpoint.
func TestProvisionEnvLoginClaudeApiKeyWithoutRoutingKeepsVendorDefault(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	note, err := ProvisionEnvLogin("claude", state, nil)
	if err != nil || note != "" {
		t.Fatalf("ProvisionEnvLogin: note %q error %v", note, err)
	}
	var settings struct {
		Env map[string]string `json:"env"`
	}
	data, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil || json.Unmarshal(data, &settings) != nil {
		t.Fatalf("settings.json: %q %v", data, err)
	}
	if _, ok := settings.Env["ANTHROPIC_BASE_URL"]; ok {
		t.Fatalf("routing env written without a configured route: %q", data)
	}
}

// When the argv names no provider, the provisioned settings.json's
// documented defaultProvider resolves the identity the state runs under,
// and only that provider's key is mapped.
func TestProvisionEnvLoginPiDefaultProviderFromSettings(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	t.Setenv("DEEPSEEK_API_KEY", "synthetic-deepseek-1015")
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"defaultProvider":"deepseek"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	note, err := ProvisionEnvLogin("pi", state, []string{"pi", "-p"})
	if err != nil || note != "" {
		t.Fatalf("ProvisionEnvLogin: note %q error %v", note, err)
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
	if doc["deepseek"].Key != "synthetic-deepseek-1015" {
		t.Fatalf("deepseek credential: %+v", doc["deepseek"])
	}
	if _, ok := doc["anthropic"]; ok {
		t.Fatalf("dormant host ANTHROPIC_API_KEY entered the identity: %+v", doc)
	}
}

// A defaultProvider without a matching env credential maps nothing and is
// not an ambiguity worth a note: the state simply has its provider.
func TestProvisionEnvLoginPiSettingsProviderWithoutEnvKeyDoesNothing(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"defaultProvider":"deepseek"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	note, err := ProvisionEnvLogin("pi", state, nil)
	if err != nil || note != "" {
		t.Fatalf("ProvisionEnvLogin: note %q error %v", note, err)
	}
	if _, err := os.Stat(filepath.Join(state, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("auth.json written without a matching env credential: %v", err)
	}
}

// A documented defaultProvider that has no API-key env login still reports
// genuine ambiguity through the note.
func TestProvisionEnvLoginPiSettingsProviderWithoutEnvLoginNotes(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic-1015")
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"defaultProvider":"google-vertex"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	note, err := ProvisionEnvLogin("pi", state, nil)
	if err != nil {
		t.Fatalf("ProvisionEnvLogin: %v", err)
	}
	if note == "" || !strings.Contains(note, "google-vertex") {
		t.Fatalf("no evidence-bearing note for an unmappable default provider: %q", note)
	}
	if strings.Contains(note, "synthetic-anthropic-1015") {
		t.Fatalf("the note quotes a credential value: %q", note)
	}
}
