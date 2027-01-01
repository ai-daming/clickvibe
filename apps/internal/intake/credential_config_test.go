package intake

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fixtureCLIState writes a controlled CLI state source directory and points
// its env override at it, exactly the source the Intake launches install.
func fixtureCLIState(t *testing.T, cli string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	envKey := ""
	switch cli {
	case intakeNativePi:
		envKey = "PI_CODING_AGENT_DIR"
	case intakeNativeCodex:
		envKey = "CODEX_HOME"
	case intakeNativeClaude:
		envKey = "CLAUDE_CONFIG_DIR"
	}
	t.Setenv(envKey, dir)
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// clearCredentialEnv empties every documented provider API-key variable so
// ambient developer credentials cannot influence recognition assertions.
func clearCredentialEnv(t *testing.T) {
	t.Helper()
	for _, name := range procenv.CredentialEnvNames() {
		t.Setenv(name, "")
	}
}

func TestParseIntakeSelector(t *testing.T) {
	cases := []struct {
		name    string
		argv    []string
		wantSel intakeSelector
	}{
		{"pi split flags", []string{"pi", "-m", "prov/model", "--provider", "prov"}, intakeSelector{model: "prov/model", provider: "prov"}},
		{"pi equals forms", []string{"pi", "--model=prov/model", "--provider=prov"}, intakeSelector{model: "prov/model", provider: "prov"}},
		{"pi pattern names the provider", []string{"pi", "-m", "prov/glm"}, intakeSelector{model: "prov/glm", provider: "prov"}},
		{"pi models pattern", []string{"pi", "--models", "prov/glm,prov/backup"}, intakeSelector{model: "prov/glm,prov/backup", provider: "prov"}},
		{"pi bare model names no provider", []string{"pi", "-m", "glm"}, intakeSelector{model: "glm"}},
		{"pi runtime api key", []string{"pi", "--provider", "prov", "--api-key", "sk-x"}, intakeSelector{provider: "prov", apiKey: "sk-x"}},
		{"pi api key equals form", []string{"pi", "--api-key=sk-x"}, intakeSelector{apiKey: "sk-x"}},
		{"pi flag before separator only", []string{"pi", "--provider", "prov", "--", "-m", "not-a-flag"}, intakeSelector{provider: "prov"}},
		{"pi no selector", []string{"pi"}, intakeSelector{}},
		{"codex after exec", []string{"codex", "exec", "--model", "gpt-5", "--sandbox", "read-only"}, intakeSelector{model: "gpt-5"}},
		{"codex equals", []string{"codex", "exec", "--model=gpt-5"}, intakeSelector{model: "gpt-5"}},
		{"codex profile", []string{"codex", "exec", "-p", "team"}, intakeSelector{profile: "team"}},
		{"codex config overrides", []string{"codex", "exec", "-c", "model_provider=relay", "-c", `model="gpt-5"`, "--config", "model=anchor"}, intakeSelector{overrides: []codexConfigOverride{
			{key: "model_provider", value: "relay", complete: true},
			{key: "model", value: "gpt-5", complete: true},
			{key: "model", value: "anchor", complete: true},
		}}},
		{"codex incomplete override", []string{"codex", "exec", "-c", "model_provider"}, intakeSelector{overrides: []codexConfigOverride{{key: "model_provider"}}}},
		{"claude split", []string{"claude", "-m", "opus", "--dangerously-skip-permissions"}, intakeSelector{model: "opus"}},
		{"dangling flag consumes nothing", []string{"pi", "-m"}, intakeSelector{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := nativeCLIFor(tc.argv)
			sel := parseIntakeSelector(cli, tc.argv)
			if sel.model != tc.wantSel.model || sel.provider != tc.wantSel.provider ||
				sel.apiKey != tc.wantSel.apiKey || sel.profile != tc.wantSel.profile ||
				len(sel.overrides) != len(tc.wantSel.overrides) {
				t.Fatalf("selector = %+v, want %+v", sel, tc.wantSel)
			}
			for i, ov := range tc.wantSel.overrides {
				if sel.overrides[i] != ov {
					t.Fatalf("override[%d] = %+v, want %+v", i, sel.overrides[i], ov)
				}
			}
		})
	}
}

func TestPiModelLabel(t *testing.T) {
	cases := map[string]string{
		"prov/glm":          "prov/glm",
		"prov/glm:high":     "prov/glm",
		"glm":               "glm",
		"a/b:c:d":           "a/b", // only one effort suffix is stripped
		"prov/glm,prov/bak": "prov/glm",
	}
	for in, want := range cases {
		if got := piModelLabel(in); got != want {
			t.Fatalf("piModelLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRecognizePiCredentialCustomEndpoint(t *testing.T) {
	const key = "sk-fixture-pi-custom"
	clearCredentialEnv(t)
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1", "apiKey": ""}}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "prov", "-m", "prov/glm"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey {
		t.Fatalf("state=%q subject=%q", ev.State, ev.Subject)
	}
	if ev.Service.Kind != protocol.ServiceCustom {
		t.Fatalf("service kind = %q, want custom endpoint evidence", ev.Service.Kind)
	}
	if ev.Provider != "prov" || ev.Model != "prov/glm" || ev.CLI != "pi" {
		t.Fatalf("facts = %+v", ev)
	}
	// The endpoint evidence never serializes; the material stays local.
	if ev.Service.BaseURL != "https://api.example.com/v1" || ev.material != key {
		t.Fatalf("derivation inputs wrong")
	}
	id, err := protocol.DeriveCredentialID([]byte(strings.Repeat("k", 32)), ev.Service, ev.Subject, ev.material)
	if err != nil || !strings.HasPrefix(id, protocol.CredentialIDPrefix+"-") {
		t.Fatalf("derive: id=%q err=%v", id, err)
	}
	// The same endpoint under a different alias is the same service.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"backup": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"backup": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	ev2 := recognizeIntakeCredential([]string{"pi", "--provider", "backup", "-m", "prov/glm"})
	id2, err := protocol.DeriveCredentialID([]byte(strings.Repeat("k", 32)), ev2.Service, ev2.Subject, ev2.material)
	if err != nil || id2 != id {
		t.Fatalf("same endpoint under alias must stay linked: %q vs %q (err=%v)", id2, id, err)
	}
}

func TestRecognizePiCredentialBuiltinName(t *testing.T) {
	const key = "sk-fixture-pi-builtin"
	clearCredentialEnv(t)
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "` + key + `"}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "zai-coding-cn"})
	if ev.State != protocol.CredentialStateIdentified || ev.Service.Kind != protocol.ServiceBuiltin || ev.Service.Name != "zai-coding-cn" {
		t.Fatalf("state=%q service=%+v", ev.State, ev.Service)
	}
	// Rotation changes the ID.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "sk-rotated"}}`,
	})
	ev2 := recognizeIntakeCredential([]string{"pi", "--provider", "zai-coding-cn"})
	k := []byte(strings.Repeat("k", 32))
	id1, _ := protocol.DeriveCredentialID(k, ev.Service, ev.Subject, ev.material)
	id2, _ := protocol.DeriveCredentialID(k, ev2.Service, ev2.Subject, ev2.material)
	if id1 == id2 {
		t.Fatal("rotated key must derive a different ID")
	}
	// A local alias without endpoint evidence is not a builtin service:
	// the facts stay, the identity stays unresolved, no ID is invented.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"backup": {"type": "api", "api_key": "` + key + `"}}`,
	})
	ev3 := recognizeIntakeCredential([]string{"pi", "--provider", "backup"})
	if ev3.State != protocol.CredentialStateUnknown || ev3.Reason != protocol.CredentialReasonServiceUnresolved {
		t.Fatalf("state=%q reason=%q", ev3.State, ev3.Reason)
	}
	if ev3.Provider != "backup" || ev3.material != "" || ev3.Subject != "" {
		t.Fatalf("facts = %+v", ev3)
	}
}

func TestRecognizePiCredentialSettingsDefaults(t *testing.T) {
	const key = "sk-fixture-pi-default"
	clearCredentialEnv(t)
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"settings.json": `{"defaultProvider": "deepseek", "defaultModel": "deepseek/deepseek-chat"}`,
		"auth.json":     `{"deepseek": {"type": "api", "key": "` + key + `"}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi"})
	if ev.State != protocol.CredentialStateIdentified || ev.Provider != "deepseek" || ev.Model != "deepseek/deepseek-chat" {
		t.Fatalf("state=%q facts=%+v", ev.State, ev)
	}
	if ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "deepseek"}) {
		t.Fatalf("service = %+v", ev.Service)
	}
}

func TestRecognizePiCredentialUnconfigured(t *testing.T) {
	clearCredentialEnv(t)
	// No file and no selector exists at all: provably unconfigured.
	fixtureCLIState(t, intakeNativePi, nil)
	ev := recognizeIntakeCredential([]string{"pi"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q, want unconfigured", ev.State)
	}
	// A selected provider with no credential entry anywhere is also
	// provably unconfigured.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com"}}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q, want unconfigured", ev.State)
	}
	// A documented environment key with no selectable provider: a default
	// provider may be running under it, so absence is not provable.
	t.Setenv("DEEPSEEK_API_KEY", "sk-ambient")
	fixtureCLIState(t, intakeNativePi, nil)
	ev = recognizeIntakeCredential([]string{"pi"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// A stored entry with no selectable provider cannot be attributed
	// either.
	t.Setenv("DEEPSEEK_API_KEY", "")
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "sk-x"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

func TestRecognizePiCredentialFailures(t *testing.T) {
	clearCredentialEnv(t)
	// Corrupt auth.json: recognition ran but could not conclude.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{not json`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// OAuth entry: tokens are never account evidence; the fixed
	// no-account-evidence reason applies and nothing is invented.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"prov": {"type": "oauth", "access": "tok", "refresh": "tok2"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonNoAccountEvidence {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatal("no subject may be guessed from tokens")
	}
	// A provider label outside the wire shape keeps the rest unknown and
	// never transforms the label.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"ZAI": {"type": "api", "key": "sk-x"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "ZAI"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.Provider != "" {
		t.Fatalf("state=%q reason=%q provider=%q", ev.State, ev.Reason, ev.Provider)
	}
}

// TestRecognizePiCredentialMisattributionBlocked covers the misattributions
// the recognition must never produce: a valid auth.json credential must not
// be derived while a higher- or equal-precedence configuration source is
// unreadable, an OAuth entry must never fall back to another API key, and
// an unresolvable local alias must not claim a builtin identity.
func TestRecognizePiCredentialMisattributionBlocked(t *testing.T) {
	clearCredentialEnv(t)
	// models.json unreadable: the endpoint evidence and the apiKey source
	// cannot be confirmed, so even a valid auth.json key stays read-failed
	// — never derived as builtin or alias.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "sk-x"}}`,
		"models.json": `{not json`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// The same for a documented provider name: without models.json the
	// builtin claim is unconfirmable.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"zai-coding-cn": {"type": "api", "key": "sk-x"}}`,
		"models.json": `{not json`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "zai-coding-cn"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// auth.json unreadable: the lower-precedence models.json apiKey must
	// not be guessed at as a fallback.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{not json`,
		"models.json": `{"providers": {"prov": {"apiKey": "sk-fallback"}}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// An OAuth entry never falls back to another API key.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "oauth", "access": "tok", "refresh": "tok2"}}`,
		"models.json": `{"providers": {"prov": {"apiKey": "sk-fallback"}}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonNoAccountEvidence {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatal("no fallback material may be picked up")
	}
}

// TestRecognizePiCredentialEnvKeyInEffect covers the last precedence link
// the launches resolve: the provider's documented API-key environment
// variable. Set, it is the credential in effect; unset, the binding is
// provably unconfigured.
func TestRecognizePiCredentialEnvKeyInEffect(t *testing.T) {
	clearCredentialEnv(t)
	fixtureCLIState(t, intakeNativePi, nil)
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q, want unconfigured with no sources", ev.State)
	}
	t.Setenv("DEEPSEEK_API_KEY", "sk-env-key")
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "deepseek"}) {
		t.Fatalf("ev = %+v", ev)
	}
	if ev.material != "sk-env-key" {
		t.Fatalf("material = %q", ev.material)
	}
}

// TestRecognizePiCredentialSecretLabelFiltered proves the label filter: a
// model or provider label that carries credential material — it equals the
// resolved credential, another local key value or a documented API-key
// environment value — is never reported.
func TestRecognizePiCredentialSecretLabelFiltered(t *testing.T) {
	clearCredentialEnv(t)
	const key = "sk-secret-material"
	t.Setenv("DEEPSEEK_API_KEY", key)
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "` + key + `"}}`,
	})
	// The model label equals the credential material.
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "deepseek", "-m", key})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.Model != "" || ev.Provider != "" || ev.material != "" || ev.Subject != "" {
		t.Fatalf("secret label leaked: %+v", ev)
	}
	// The provider label equals the environment key value.
	fixtureCLIState(t, intakeNativePi, nil)
	ev = recognizeIntakeCredential([]string{"pi", "--provider", key})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.Provider != "" || ev.material != "" {
		t.Fatalf("secret label leaked: %+v", ev)
	}
	// A label equal to another provider's stored key value is filtered too.
	t.Setenv("DEEPSEEK_API_KEY", "")
	otherKey := "sk-other-provider-key"
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"deepseek": {"type": "api", "key": "` + otherKey + `"}, "zai-coding-cn": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"apiKey": "` + otherKey + `"}}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "zai-coding-cn", "-m", otherKey})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.Model != "" {
		t.Fatalf("ev = %+v", ev)
	}
}

func TestRecognizePiCredentialTemplates(t *testing.T) {
	clearCredentialEnv(t)
	// A "$VAR" template resolves from the local environment, exactly what
	// the actual launch resolves.
	t.Setenv("CV_FIXTURE_PI_KEY", "sk-from-env")
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "$CV_FIXTURE_PI_KEY"}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-from-env" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
	// The "${VAR}" form too.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "${CV_FIXTURE_PI_KEY}"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-from-env" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
	// An unset template variable cannot be identified without inventing
	// material: unknown/unrecognized.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "$CV_FIXTURE_MISSING_KEY"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// The "!command" form is never executed: fixed unknown reason, nothing
	// launched, no subject guessed.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "!command secret-tool lookup"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("state=%q reason=%q material=%q", ev.State, ev.Reason, ev.material)
	}
	// The runtime --api-key override is the first precedence link: it wins
	// over the stored entry, and an unresolvable override stays unknown.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "$CV_FIXTURE_PI_KEY"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "deepseek", "--api-key", "sk-runtime"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-runtime" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "deepseek", "--api-key", "!command x"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

func TestRecognizeClaudeCredential(t *testing.T) {
	const key = "sk-fixture-claude"
	clearCredentialEnv(t)
	fixtureCLIState(t, intakeNativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + key + `"}}`,
	})
	ev := recognizeIntakeCredential([]string{"claude", "-m", "opus"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}) || ev.Model != "opus" {
		t.Fatalf("ev=%+v", ev)
	}
	// Endpoint evidence turns the service custom.
	fixtureCLIState(t, intakeNativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + key + `", "ANTHROPIC_BASE_URL": "https://relay.example.com"}}`,
	})
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.Service.Kind != protocol.ServiceCustom {
		t.Fatalf("service = %+v", ev.Service)
	}
	// The process environment is a credential source too, exactly as the
	// launch provisioning maps it.
	fixtureCLIState(t, intakeNativeClaude, nil)
	t.Setenv("ANTHROPIC_API_KEY", key)
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != key {
		t.Fatalf("ev=%+v", ev)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	// A bearer token is credential material but never an API-key or
	// account subject.
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok-1")
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("state=%q reason=%q material=%q", ev.State, ev.Reason, ev.material)
	}
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	// OAuth login without a stable account identifier: known state, fixed
	// reason, nothing guessed from tokens.
	fixtureCLIState(t, intakeNativeClaude, map[string]string{
		".credentials.json": `{"claudeAiOauth": {"access_token": "tok", "refresh_token": "tok2"}}`,
	})
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonNoAccountEvidence {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatal("tokens must never become subject evidence")
	}
	// Nothing configured at all.
	fixtureCLIState(t, intakeNativeClaude, nil)
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q", ev.State)
	}
	// A settings.json that exists but cannot be parsed blocks recognition.
	fixtureCLIState(t, intakeNativeClaude, map[string]string{"settings.json": "{oops"})
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

// TestCredentialReportCarriesNoMaterial is the redaction proof: the whole
// marshaled report never contains the credential value, the endpoint
// evidence, the derived key or any configuration path.
func TestCredentialReportCarriesNoMaterial(t *testing.T) {
	const key = "sk-super-secret-material"
	clearCredentialEnv(t)
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "prov", "-m", "prov/glm"})
	usage := credentialUsageFor(ev, []byte(strings.Repeat("k", 32)))
	report := protocol.CredentialReport{Node: protocol.CredentialRoleIntake, Usages: []protocol.CredentialUsage{usage}}
	if err := report.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{key, "api.example.com", "sk-", strings.Repeat("k", 32)} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("report leaks %q: %s", forbidden, raw)
		}
	}
	if !strings.Contains(string(raw), `"state":"identified"`) {
		t.Fatalf("report lost the identification: %s", raw)
	}
}
