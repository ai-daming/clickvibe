package credrecog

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
	case NativePi:
		envKey = "PI_CODING_AGENT_DIR"
	case NativeCodex:
		envKey = "CODEX_HOME"
	case NativeClaude:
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

// clearCredentialEnv empties every environment variable recognition reads
// so ambient developer credentials cannot influence recognition assertions:
// the documented provider API-key variables plus Claude's documented
// credential and endpoint selectors.
func clearCredentialEnv(t *testing.T) {
	t.Helper()
	names := procenv.CredentialEnvNames()
	names = append(names, "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN")
	for _, name := range names {
		t.Setenv(name, "")
	}
}

func TestParseIntakeSelector(t *testing.T) {
	cases := []struct {
		name    string
		argv    []string
		wantSel selector
	}{
		{"pi split flags", []string{"pi", "-m", "prov/model", "--provider", "prov"}, selector{model: "prov/model", provider: "prov"}},
		{"pi equals forms", []string{"pi", "--model=prov/model", "--provider=prov"}, selector{model: "prov/model", provider: "prov"}},
		{"pi pattern names the provider", []string{"pi", "-m", "prov/glm"}, selector{model: "prov/glm", provider: "prov"}},
		{"pi models pattern", []string{"pi", "--models", "prov/glm,prov/backup"}, selector{model: "prov/glm,prov/backup", provider: "prov"}},
		{"pi bare model names no provider", []string{"pi", "-m", "glm"}, selector{model: "glm"}},
		{"pi runtime api key", []string{"pi", "--provider", "prov", "--api-key", "sk-x"}, selector{provider: "prov", apiKey: "sk-x"}},
		{"pi api key equals form", []string{"pi", "--api-key=sk-x"}, selector{apiKey: "sk-x"}},
		{"pi flag before separator only", []string{"pi", "--provider", "prov", "--", "-m", "not-a-flag"}, selector{provider: "prov"}},
		{"pi no selector", []string{"pi"}, selector{}},
		{"codex after exec", []string{"codex", "exec", "--model", "gpt-5", "--sandbox", "read-only"}, selector{model: "gpt-5"}},
		{"codex equals", []string{"codex", "exec", "--model=gpt-5"}, selector{model: "gpt-5"}},
		{"codex profile", []string{"codex", "exec", "-p", "team"}, selector{profile: "team"}},
		{"codex config overrides", []string{"codex", "exec", "-c", "model_provider=relay", "-c", `model="gpt-5"`, "--config", "model=anchor"}, selector{overrides: []codexConfigOverride{
			{key: "model_provider", value: "relay", complete: true},
			{key: "model", value: "gpt-5", complete: true},
			{key: "model", value: "anchor", complete: true},
		}}},
		{"codex incomplete override", []string{"codex", "exec", "-c", "model_provider"}, selector{overrides: []codexConfigOverride{{key: "model_provider"}}}},
		{"claude split", []string{"claude", "-m", "opus", "--dangerously-skip-permissions"}, selector{model: "opus"}},
		{"dangling flag consumes nothing", []string{"pi", "-m"}, selector{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := NativeCLIFor(tc.argv)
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
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1", "apiKey": ""}}}`,
	})
	ev := Recognize([]string{"pi", "--provider", "prov", "-m", "prov/glm"})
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
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{"backup": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"backup": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	ev2 := Recognize([]string{"pi", "--provider", "backup", "-m", "prov/glm"})
	id2, err := protocol.DeriveCredentialID([]byte(strings.Repeat("k", 32)), ev2.Service, ev2.Subject, ev2.material)
	if err != nil || id2 != id {
		t.Fatalf("same endpoint under alias must stay linked: %q vs %q (err=%v)", id2, id, err)
	}
}

func TestRecognizePiCredentialBuiltinName(t *testing.T) {
	const key = "sk-fixture-pi-builtin"
	clearCredentialEnv(t)
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "` + key + `"}}`,
	})
	ev := Recognize([]string{"pi", "--provider", "zai-coding-cn"})
	if ev.State != protocol.CredentialStateIdentified || ev.Service.Kind != protocol.ServiceBuiltin || ev.Service.Name != "zai-coding-cn" {
		t.Fatalf("state=%q service=%+v", ev.State, ev.Service)
	}
	// Rotation changes the ID.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "sk-rotated"}}`,
	})
	ev2 := Recognize([]string{"pi", "--provider", "zai-coding-cn"})
	k := []byte(strings.Repeat("k", 32))
	id1, _ := protocol.DeriveCredentialID(k, ev.Service, ev.Subject, ev.material)
	id2, _ := protocol.DeriveCredentialID(k, ev2.Service, ev2.Subject, ev2.material)
	if id1 == id2 {
		t.Fatal("rotated key must derive a different ID")
	}
	// A local alias without endpoint evidence is not a builtin service:
	// the facts stay, the identity stays unresolved, no ID is invented.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"backup": {"type": "api", "api_key": "` + key + `"}}`,
	})
	ev3 := Recognize([]string{"pi", "--provider", "backup"})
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
	fixtureCLIState(t, NativePi, map[string]string{
		"settings.json": `{"defaultProvider": "deepseek", "defaultModel": "deepseek/deepseek-chat"}`,
		"auth.json":     `{"deepseek": {"type": "api", "key": "` + key + `"}}`,
	})
	ev := Recognize([]string{"pi"})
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
	fixtureCLIState(t, NativePi, nil)
	ev := Recognize([]string{"pi"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q, want unconfigured", ev.State)
	}
	// A selected provider with no credential entry anywhere is also
	// provably unconfigured.
	fixtureCLIState(t, NativePi, map[string]string{
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com"}}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q, want unconfigured", ev.State)
	}
	// A documented environment key with no selectable provider is a dormant
	// credential under the managed launch: no provider named means the
	// provisioning maps nothing, and the closed allowlist never carries the
	// variable into the CLI process — the absence is provable.
	t.Setenv("DEEPSEEK_API_KEY", "sk-ambient")
	fixtureCLIState(t, NativePi, nil)
	ev = Recognize([]string{"pi"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// A stored entry with no selectable provider cannot be attributed
	// either.
	t.Setenv("DEEPSEEK_API_KEY", "")
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "sk-x"}}`,
	})
	ev = Recognize([]string{"pi"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

func TestRecognizePiCredentialFailures(t *testing.T) {
	clearCredentialEnv(t)
	// Corrupt auth.json: recognition ran but could not conclude.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{not json`,
	})
	ev := Recognize([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// OAuth entry: tokens are never account evidence; the fixed
	// no-account-evidence reason applies and nothing is invented.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"prov": {"type": "oauth", "access": "tok", "refresh": "tok2"}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonNoAccountEvidence {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatal("no subject may be guessed from tokens")
	}
	// A provider label outside the wire shape keeps the rest unknown and
	// never transforms the label.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"ZAI": {"type": "api", "key": "sk-x"}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "ZAI"})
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
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "sk-x"}}`,
		"models.json": `{not json`,
	})
	ev := Recognize([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// The same for a documented provider name: without models.json the
	// builtin claim is unconfirmable.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{"zai-coding-cn": {"type": "api", "key": "sk-x"}}`,
		"models.json": `{not json`,
	})
	ev = Recognize([]string{"pi", "--provider", "zai-coding-cn"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// auth.json unreadable: the lower-precedence models.json apiKey must
	// not be guessed at as a fallback.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{not json`,
		"models.json": `{"providers": {"prov": {"apiKey": "sk-fallback"}}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// An OAuth entry never falls back to another API key.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "oauth", "access": "tok", "refresh": "tok2"}}`,
		"models.json": `{"providers": {"prov": {"apiKey": "sk-fallback"}}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonNoAccountEvidence {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatal("no fallback material may be picked up")
	}
}

// TestRecognizePiCredentialEnvKeyInEffect covers the provisioning link the
// managed launch resolves: with auth.json absent, the provider's documented
// API-key environment variable is mapped into the fresh private auth.json
// before Pi resolves any stored source, so that key is the credential in
// effect; without it the binding is provably unconfigured.
func TestRecognizePiCredentialEnvKeyInEffect(t *testing.T) {
	clearCredentialEnv(t)
	fixtureCLIState(t, NativePi, nil)
	ev := Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q, want unconfigured with no sources", ev.State)
	}
	t.Setenv("DEEPSEEK_API_KEY", "sk-env-key")
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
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
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "` + key + `"}}`,
	})
	// The model label equals the credential material.
	ev := Recognize([]string{"pi", "--provider", "deepseek", "-m", key})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.Model != "" || ev.Provider != "" || ev.material != "" || ev.Subject != "" {
		t.Fatalf("secret label leaked: %+v", ev)
	}
	// The provider label equals the environment key value.
	fixtureCLIState(t, NativePi, nil)
	ev = Recognize([]string{"pi", "--provider", key})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.Provider != "" || ev.material != "" {
		t.Fatalf("secret label leaked: %+v", ev)
	}
	// A label equal to another provider's stored key value is filtered too.
	t.Setenv("DEEPSEEK_API_KEY", "")
	otherKey := "sk-other-provider-key"
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{"deepseek": {"type": "api", "key": "` + otherKey + `"}, "zai-coding-cn": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"apiKey": "` + otherKey + `"}}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "zai-coding-cn", "-m", otherKey})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.Model != "" {
		t.Fatalf("ev = %+v", ev)
	}
}

func TestRecognizePiCredentialTemplates(t *testing.T) {
	clearCredentialEnv(t)
	// A "$VAR" template resolves from the CLI process environment the actual
	// launch composes: the closed allowlist carries a name only when the
	// launch passes it through verbatim, so a template naming one resolves
	// to the value the CLI would really use.
	t.Setenv("LANG", "C.UTF-8")
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "$LANG"}}`,
	})
	ev := Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "C.UTF-8" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
	// A name the launch rewrites when composing the base environment (the
	// proxy family: userinfo stripped, spelling canonicalized, credential-
	// only values dropped) cannot be resolved from the recognition process's
	// own host value — either "$VAR" or "${VAR}" stays unknown/unrecognized.
	t.Setenv("HTTPS_PROXY", "https://fixture-proxy.example.com:3128")
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "$HTTPS_PROXY"}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("state=%q reason=%q material=%q", ev.State, ev.Reason, ev.material)
	}
	// The "${VAR}" form too.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "${HTTPS_PROXY}"}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("state=%q reason=%q material=%q", ev.State, ev.Reason, ev.material)
	}
	// A host value the allowlist does not carry is a dormant credential: the
	// template references it, the CLI process never sees it, and the
	// credential cannot be identified without inventing material.
	t.Setenv("CV_FIXTURE_PI_KEY", "sk-host-only")
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "$CV_FIXTURE_PI_KEY"}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("state=%q reason=%q material=%q", ev.State, ev.Reason, ev.material)
	}
	// An unset template variable cannot be identified without inventing
	// material: unknown/unrecognized.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "$CV_FIXTURE_MISSING_KEY"}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// The "!command" form is never executed: fixed unknown reason, nothing
	// launched, no subject guessed.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "!command secret-tool lookup"}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("state=%q reason=%q material=%q", ev.State, ev.Reason, ev.material)
	}
	// The runtime --api-key override is the first precedence link: it wins
	// over the stored entry, and an unresolvable override stays unknown.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{"deepseek": {"type": "api", "key": "$CV_FIXTURE_PI_KEY"}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "deepseek", "--api-key", "sk-runtime"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-runtime" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
	// The override resolves its own template against the managed environment
	// too: a host-only variable stays unresolvable there.
	ev = Recognize([]string{"pi", "--provider", "deepseek", "--api-key", "$CV_FIXTURE_PI_KEY"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	ev = Recognize([]string{"pi", "--provider", "deepseek", "--api-key", "!command x"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

// TestRecognizePiCredentialManagedEnvProvisioningPrecedence covers the
// managed-launch precedence when auth.json is absent and both the
// provider's documented environment key and the models.json apiKey carry a
// value: provisioning writes the environment key into auth.json before Pi
// resolves any stored source, so that key is the credential in effect.
func TestRecognizePiCredentialManagedEnvProvisioningPrecedence(t *testing.T) {
	clearCredentialEnv(t)
	const envKeyValue = "sk-env-provisioned"
	const modelsKeyValue = "sk-models-fallback"
	t.Setenv("DEEPSEEK_API_KEY", envKeyValue)
	fixtureCLIState(t, NativePi, map[string]string{
		"models.json": `{"providers": {"deepseek": {"apiKey": "` + modelsKeyValue + `"}}}`,
	})
	ev := Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != envKeyValue {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
	if ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "deepseek"}) {
		t.Fatalf("service = %+v", ev.Service)
	}
	// Without the environment key the models.json apiKey is the source.
	t.Setenv("DEEPSEEK_API_KEY", "")
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != modelsKeyValue {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
}

// TestRecognizePiCredentialAuthPresentWithoutEntry covers the file shapes
// the provisioning gate distinguishes: provisionPiEnvLogin keys on the
// presence of auth.json itself, not on the selected provider's entry, so
// with an auth.json that carries no entry for this provider nothing is
// provisioned and no environment source applies at all — Pi's own
// environment-variable fallback reads the CLI process environment, which
// the closed allowlist keeps free of every provider key variable. The
// models.json apiKey is the only remaining source. Contrast: the truly
// absent auth.json of TestRecognizePiCredentialManagedEnvProvisioningPrecedence,
// where the environment key is provisioned in and outranks it.
func TestRecognizePiCredentialAuthPresentWithoutEntry(t *testing.T) {
	clearCredentialEnv(t)
	const envKeyValue = "sk-env-dormant"
	const modelsKeyValue = "sk-models-wins"
	t.Setenv("DEEPSEEK_API_KEY", envKeyValue)

	// auth.json exists with another provider's entry: the selected
	// provider's models.json apiKey is the credential in effect; the
	// environment key is dormant.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{"backup": {"type": "api", "key": "sk-other"}}`,
		"models.json": `{"providers": {"deepseek": {"apiKey": "` + modelsKeyValue + `"}}}`,
	})
	ev := Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != modelsKeyValue {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}

	// An empty auth.json object is the same file-present shape: with no
	// models.json apiKey every remaining source is demonstrably absent —
	// the dormant environment key never reaches the CLI process.
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json": `{}`,
	})
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}

	// The same file-present shape without either source stays unconfigured:
	// every source the provider could use is demonstrably absent or empty.
	t.Setenv("DEEPSEEK_API_KEY", "")
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{}`,
		"models.json": `{"providers": {"deepseek": {"apiKey": ""}}}`,
	})
	ev = Recognize([]string{"pi", "--provider", "deepseek"})
	if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
}

func TestRecognizeClaudeCredential(t *testing.T) {
	const key = "sk-fixture-claude"
	clearCredentialEnv(t)
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + key + `"}}`,
	})
	ev := Recognize([]string{"claude", "-m", "opus"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}) || ev.Model != "opus" {
		t.Fatalf("ev=%+v", ev)
	}
	// Endpoint evidence turns the service custom.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + key + `", "ANTHROPIC_BASE_URL": "https://relay.example.com"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.Service.Kind != protocol.ServiceCustom {
		t.Fatalf("service = %+v", ev.Service)
	}
	// The process environment is a credential source too, exactly as the
	// launch provisioning maps it.
	fixtureCLIState(t, NativeClaude, nil)
	t.Setenv("ANTHROPIC_API_KEY", key)
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != key {
		t.Fatalf("ev=%+v", ev)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	// A bearer token without routing is never mapped: the provisioning fails
	// closed, the closed allowlist keeps the token out of the CLI process,
	// and no file login exists — the absence is provable.
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok-1")
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
		t.Fatalf("state=%q reason=%q material=%q", ev.State, ev.Reason, ev.material)
	}
	// With usable routing the gateway token is the credential the
	// provisioning maps: the helper carries it and the CLI sends it as both
	// X-Api-Key and Bearer, with the routing in the settings env block.
	t.Setenv("ANTHROPIC_BASE_URL", "https://gateway.example.com")
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "tok-1" ||
		ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://gateway.example.com"}) {
		t.Fatalf("ev=%+v", ev)
	}
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	// OAuth login without a stable account identifier: known state, fixed
	// reason, nothing guessed from tokens.
	fixtureCLIState(t, NativeClaude, map[string]string{
		".credentials.json": `{"claudeAiOauth": {"access_token": "tok", "refresh_token": "tok2"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonNoAccountEvidence {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatal("tokens must never become subject evidence")
	}
	// Nothing configured at all.
	fixtureCLIState(t, NativeClaude, nil)
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q", ev.State)
	}
	// A settings.json that exists but cannot be parsed blocks recognition.
	fixtureCLIState(t, NativeClaude, map[string]string{"settings.json": "{oops"})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

// TestRecognizeClaudeCredentialAPIKeyHelper covers the settings.json login
// the launch provisioning treats as governing: its own apiKeyHelper. The
// helper output is a live credential recognition can never confirm without
// executing the helper, so the binding stays unknown/unrecognized — the
// env block and the process environment are never attributed instead, and
// the helper command is never run or reported.
func TestRecognizeClaudeCredentialAPIKeyHelper(t *testing.T) {
	clearCredentialEnv(t)
	marker := filepath.Join(t.TempDir(), "helper-ran")
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"apiKeyHelper":"touch ` + marker + `"}`,
	})
	ev := Recognize([]string{"claude", "-m", "opus"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.Model != "opus" || ev.CLI != "claude" {
		t.Fatalf("known facts lost: %+v", ev)
	}
	if ev.material != "" || ev.Subject != "" || ev.Service.Kind != "" {
		t.Fatalf("helper shape invented a credential: %+v", ev)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the helper command must never execute")
	}

	// An empty helper value is not a login; the env block governs as usual.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"apiKeyHelper":"", "env": {"ANTHROPIC_API_KEY": "sk-fixture-claude"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-fixture-claude" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}

	// Conflicting evidence: a helper login governs over the env block and
	// the process environment — neither may be attributed instead.
	t.Setenv("ANTHROPIC_API_KEY", "sk-ambient-claude")
	t.Setenv("ANTHROPIC_BASE_URL", "https://ambient-gateway.example.com")
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"apiKeyHelper":"helper.sh", "env": {"ANTHROPIC_API_KEY": "sk-settings-claude", "ANTHROPIC_BASE_URL": "https://settings.example.com"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("conflict: state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" || ev.Service.BaseURL != "" {
		t.Fatalf("conflict misattributed: %+v", ev)
	}

	// A genuinely unconfigured binding stays provably unconfigured.
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	fixtureCLIState(t, NativeClaude, nil)
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("control state = %q", ev.State)
	}
}

// TestRecognizeClaudeCredentialAmbientGatewayEnv proves the recognition is
// hermetic against ambient endpoint configuration: a host ANTHROPIC_BASE_URL
// never leaks into a conclusion — under the managed launch it reaches the
// CLI only through the provisioning mapping, which the settings.json env
// block's own evidence overrides.
func TestRecognizeClaudeCredentialAmbientGatewayEnv(t *testing.T) {
	clearCredentialEnv(t)
	t.Setenv("ANTHROPIC_BASE_URL", "https://ambient-gateway.example.com")

	// The settings.json env block governs: its key and its endpoint are the
	// evidence, the ambient gateway values never leak in.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "sk-fixture-claude", "ANTHROPIC_BASE_URL": "https://fixture.example.com"}}`,
	})
	ev := Recognize([]string{"claude", "-m", "opus"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-fixture-claude" || ev.Subject != protocol.CredentialSubjectAPIKey {
		t.Fatalf("ev=%+v", ev)
	}
	if ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://fixture.example.com"}) {
		t.Fatalf("service = %+v", ev.Service)
	}

	// Without a settings file the host environment counts only through the
	// provisioning mapping, and the mapping ranks the gateway token first
	// when routing is configured — exactly the credential the provisioned
	// helper carries.
	t.Setenv("ANTHROPIC_API_KEY", "sk-ambient-claude")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok-ambient-claude")
	fixtureCLIState(t, NativeClaude, nil)
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "tok-ambient-claude" ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://ambient-gateway.example.com"}) {
		t.Fatalf("ev=%+v", ev)
	}

	// A settings env block key next to a mapped host credential is two live
	// logins with undocumented precedence: nothing is attributed.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "sk-fixture-claude"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}

	// The same value from both sources is one credential, whichever governs.
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-fixture-claude")
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-fixture-claude" {
		t.Fatalf("ev=%+v", ev)
	}
}

// TestRecognizeClaudeCredentialMappedRelayEndpoint covers the endpoint the
// provisioned launch actually applies when a host API-key login is mapped
// without host routing: provisionClaudeEnvLogin writes the helper but leaves
// the source settings.json env block intact, so the block's own
// ANTHROPIC_BASE_URL is the endpoint evidence in effect — never the builtin
// default. Host routing the provisioning writes overrides the block.
func TestRecognizeClaudeCredentialMappedRelayEndpoint(t *testing.T) {
	clearCredentialEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-fixture-mapped")

	// Mapped without host routing: the provisioned copy keeps the source
	// env block, whose own relay endpoint governs the CLI's API client.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_BASE_URL": "https://relay.example.com"}}`,
	})
	ev := Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-fixture-mapped" ||
		ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://relay.example.com"}) {
		t.Fatalf("ev=%+v", ev)
	}

	// Without any endpoint evidence the mapping stays the builtin login.
	fixtureCLIState(t, NativeClaude, nil)
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-fixture-mapped" ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}) {
		t.Fatalf("ev=%+v", ev)
	}

	// Host routing the provisioning writes overrides the source block's own
	// endpoint — the same is true for a mapped gateway token.
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok-fixture-gateway")
	t.Setenv("ANTHROPIC_BASE_URL", "https://gateway.example.com")
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_BASE_URL": "https://relay.example.com"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "tok-fixture-gateway" ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://gateway.example.com"}) {
		t.Fatalf("ev=%+v", ev)
	}

	// A mapped host key (no gateway token) with usable host routing keeps
	// the host endpoint too: the written routing wins over the block.
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-fixture-mapped" ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://gateway.example.com"}) {
		t.Fatalf("ev=%+v", ev)
	}
}

// TestRecognizeClaudeCredentialSettingsAuthTokenZhipu covers the one
// documented bearer-token exception: Zhipu's official Claude Code setup
// (https://docs.bigmodel.cn/cn/coding-plan/tool/claude) puts the Zhipu API
// key in the settings env block's ANTHROPIC_AUTH_TOKEN together with
// ANTHROPIC_BASE_URL exactly the confirmed domestic Coding Plan Claude
// endpoint. That sole-login shape is recognized as an API-key subject and
// rides the existing sink query; every other shape — a third-party gateway,
// a lookalike host, the Coding Plan OpenAI URL, no endpoint evidence, a
// coexisting settings key or host mapping whose precedence cannot be
// proven — stays unknown, and the credential material never reaches the
// report.
func TestRecognizeClaudeCredentialSettingsAuthTokenZhipu(t *testing.T) {
	clearCredentialEnv(t)

	// The official documented setup: the settings env block is the sole
	// login and routes to the confirmed official Zhipu Claude endpoint.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_AUTH_TOKEN": "` + fixtureKeyA + `", "ANTHROPIC_BASE_URL": "` + BigModelAnthropicURL + `"}}`,
	})
	ev := Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != fixtureKeyA ||
		ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: BigModelAnthropicURL}) {
		t.Fatalf("official zhipu settings token: ev=%+v", ev)
	}

	// The recognized credential rides the existing sink query: one sendable
	// API-key entry whose derived ID matches the report's own reference.
	sink := NewQuotaSink()
	sink.Add(ev, quotaTestDeriveKey)
	if len(sink.entries) != 1 || !sink.entries[0].sendable || sink.entries[0].material != fixtureKeyA {
		t.Fatalf("sink entries = %+v", sink.entries)
	}
	if sink.entries[0].id != ev.Ref(quotaTestDeriveKey).ID {
		t.Fatal("sink ID does not match the report's derived ID")
	}
	if !BigModelQuotaSource(ev.Service) {
		t.Fatal("the official Claude endpoint must be a trusted quota source")
	}

	// A trailing slash is the same confirmed endpoint, reported as the
	// evidence the block itself carries.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_AUTH_TOKEN": "` + fixtureKeyA + `", "ANTHROPIC_BASE_URL": "` + BigModelAnthropicURL + `/"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != fixtureKeyA ||
		ev.Service.BaseURL != BigModelAnthropicURL+"/" {
		t.Fatalf("trailing slash: ev=%+v", ev)
	}

	// Every endpoint other than the confirmed official Claude interface
	// keeps the bearer token unknown: a third-party gateway, a lookalike
	// host, the Coding Plan OpenAI URL, an http downgrade, and no endpoint
	// evidence at all (the builtin Anthropic default).
	for _, tc := range []struct{ name, base string }{
		{"third-party gateway", "https://gateway.example.com"},
		{"lookalike host", "https://open.bigmodel.cn.evil.example/api/anthropic"},
		{"coding plan openai url", BigModelCodingBaseURL},
		{"http downgrade", "http://open.bigmodel.cn/api/anthropic"},
		{"no endpoint evidence", ""},
	} {
		env := `{"env": {"ANTHROPIC_AUTH_TOKEN": "` + fixtureKeyA + `"`
		if tc.base != "" {
			env += `, "ANTHROPIC_BASE_URL": "` + tc.base + `"`
		}
		env += `}}`
		fixtureCLIState(t, NativeClaude, map[string]string{"settings.json": env})
		ev := Recognize([]string{"claude"})
		if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized ||
			ev.material != "" || ev.Subject != "" || ev.Service.BaseURL != "" {
			t.Fatalf("%s: ev=%+v", tc.name, ev)
		}
	}

	// A settings key next to the token with a different value is a second
	// live login whose precedence the CLI does not document: unknown. Equal
	// values are one credential.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + fixtureKeyB + `", "ANTHROPIC_AUTH_TOKEN": "` + fixtureKeyA + `", "ANTHROPIC_BASE_URL": "` + BigModelAnthropicURL + `"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("key and token coexisting: ev=%+v", ev)
	}
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + fixtureKeyA + `", "ANTHROPIC_AUTH_TOKEN": "` + fixtureKeyA + `", "ANTHROPIC_BASE_URL": "` + BigModelAnthropicURL + `"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != fixtureKeyA ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: BigModelAnthropicURL}) {
		t.Fatalf("equal key and token: ev=%+v", ev)
	}

	// A host mapping coexisting with a settings token is an undocumented
	// precedence: unknown, even though the block's routing is official.
	t.Setenv("ANTHROPIC_API_KEY", "sk-host-mapped")
	t.Setenv("ANTHROPIC_BASE_URL", "https://gateway.example.com")
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_AUTH_TOKEN": "` + fixtureKeyA + `", "ANTHROPIC_BASE_URL": "` + BigModelAnthropicURL + `"}}`,
	})
	ev = Recognize([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("host mapping coexisting: ev=%+v", ev)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
}

// TestCredentialReportCarriesNoMaterial is the redaction proof: the whole
// marshaled report never contains the credential value, the endpoint
// evidence, the derived key or any configuration path.
func TestCredentialReportCarriesNoMaterial(t *testing.T) {
	const key = "sk-super-secret-material"
	clearCredentialEnv(t)
	fixtureCLIState(t, NativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	ev := Recognize([]string{"pi", "--provider", "prov", "-m", "prov/glm"})
	usage := ev.Usage(protocol.CredentialScopeDevice, protocol.CredentialRoleIntake, []byte(strings.Repeat("k", 32)))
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
