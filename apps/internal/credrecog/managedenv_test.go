package credrecog

// Issue #1193 (F6): cross-entry regression fixtures. Every recognized
// launch — the Runner's Team members and the Intake's model call — starts
// from the same closed allowlisted base environment (procBaseEnv →
// procenv.BaseEnv) and receives its environment login only through the real
// provisioning (procenv.ProvisionEnvLogin) into a fresh private state
// directory. These fixtures compose exactly those two real steps — never a
// stub — and then assert, per field, that recognition reports the
// credential the launch would actually use: a host credential value that
// the allowlist does not carry and no provisioning maps is dormant, and a
// mapped value must show up as the provable file injection it is.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// managedStateFixture builds the real managed launch for one argv:
//
//  1. the host state directory the fixture already points the CLI env key
//     at (fixtureCLIState) provides the manifest files;
//  2. the private state directory is created and the manifest files the
//     host carries are installed into it — the same file set the launch
//     installs (PrivateCLIStateNamesFor);
//  3. the real provisioning runs over the private state with the real
//     process environment (procenv.ProvisionEnvLogin);
//  4. the premise is asserted: the real managed base environment
//     (procenv.BaseEnv over this process environment) carries none of the
//     documented credential variables — so no test passes through a
//     permissive local environment by accident.
//
// It returns the private state directory and the provisioning note.
func managedStateFixture(t *testing.T, cli string, argv []string) (string, string) {
	t.Helper()
	names, ok := PrivateCLIStateNamesFor(cli)
	if !ok {
		t.Fatalf("unsupported fixture CLI %q", cli)
	}
	src, err := PrivateCLISourceDir(cli, names)
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	for _, entry := range names.Files {
		if entry.Dir {
			continue
		}
		path := filepath.Join(src, entry.Name)
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(state, entry.Name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, entry.Name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	note, err := procenv.ProvisionEnvLogin(cli, state, argv)
	if err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}
	// Premise: the real managed base environment never carries a documented
	// credential variable, whatever the host of this test sets.
	host := os.Environ()
	managed := procenv.BaseEnv(host, nil)
	seen := map[string]bool{}
	for _, kv := range managed {
		if i := strings.IndexByte(kv, '='); i > 0 {
			seen[kv[:i]] = true
		}
	}
	for _, name := range procenv.CredentialEnvNames() {
		if seen[name] {
			t.Fatalf("managed base environment unexpectedly carries %q — the fixture premise is broken", name)
		}
	}
	for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL"} {
		if seen[name] {
			t.Fatalf("managed base environment unexpectedly carries %q — the fixture premise is broken", name)
		}
	}
	return state, note
}

// TestManagedLaunchMatchesRecognition walks the shared rules through the
// real managed launch and asserts recognition per field. Every scenario is
// a credential fact the launch itself proves: the injected file exists in
// the private state, or the allowlist provably excludes the host value.
func TestManagedLaunchMatchesRecognition(t *testing.T) {
	const key = "sk-managed-fixture"
	const modelsKey = "sk-models-fixture"
	k := []byte(strings.Repeat("k", 32))

	t.Run("pi env login is the provisioned auth.json", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("DEEPSEEK_API_KEY", key)
		fixtureCLIState(t, NativePi, nil)
		argv := []string{"pi", "--provider", "deepseek"}
		state, note := managedStateFixture(t, NativePi, argv)
		if _, err := os.Lstat(filepath.Join(state, "auth.json")); err != nil {
			t.Fatalf("provisioning did not inject auth.json: %v", err)
		}
		if note != "" {
			t.Fatalf("unexpected provisioning note: %s", note)
		}
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateIdentified || ev.material != key ||
			ev.Subject != protocol.CredentialSubjectAPIKey ||
			ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "deepseek"}) {
			t.Fatalf("ev=%+v", ev)
		}
		id, err := protocol.DeriveCredentialID(k, ev.Service, ev.Subject, ev.material)
		if err != nil || !strings.HasPrefix(id, protocol.CredentialIDPrefix+"-") {
			t.Fatalf("derive: id=%q err=%v", id, err)
		}
	})

	t.Run("pi host key behind a present auth.json is dormant", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("DEEPSEEK_API_KEY", key)
		fixtureCLIState(t, NativePi, map[string]string{"auth.json": `{}`})
		argv := []string{"pi", "--provider", "deepseek"}
		state, _ := managedStateFixture(t, NativePi, argv)
		// The gate stayed shut: no environment login was injected.
		raw, err := os.ReadFile(filepath.Join(state, "auth.json"))
		if err != nil || strings.TrimSpace(string(raw)) != `{}` {
			t.Fatalf("provisioning must not touch an existing auth.json: %q err=%v", raw, err)
		}
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("pi template referencing a non-propagating host value stays unknown", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("DEEPSEEK_API_KEY", key)
		fixtureCLIState(t, NativePi, map[string]string{
			"auth.json":   `{}`,
			"models.json": `{"providers": {"deepseek": {"apiKey": "$DEEPSEEK_API_KEY"}}}`,
		})
		argv := []string{"pi", "--provider", "deepseek"}
		managedStateFixture(t, NativePi, argv)
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("pi template referencing an allowlisted verbatim variable resolves", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("LANG", "C.UTF-8")
		fixtureCLIState(t, NativePi, map[string]string{
			"auth.json":   `{}`,
			"models.json": `{"providers": {"deepseek": {"apiKey": "$LANG"}}}`,
		})
		argv := []string{"pi", "--provider", "deepseek"}
		managedStateFixture(t, NativePi, argv)
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateIdentified || ev.material != "C.UTF-8" {
			t.Fatalf("ev=%+v", ev)
		}
	})

	// A name the launch rewrites when composing the base environment (the
	// proxy family: userinfo stripped, spelling canonicalized, credential-
	// only values dropped) cannot be resolved from the recognition process's
	// own host value: the reference stays unknown.
	t.Run("pi template referencing a rewritten base entry stays unknown", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("HTTPS_PROXY", "https://fixture-proxy.example.com:3128")
		fixtureCLIState(t, NativePi, map[string]string{
			"auth.json":   `{}`,
			"models.json": `{"providers": {"deepseek": {"apiKey": "$HTTPS_PROXY"}}}`,
		})
		argv := []string{"pi", "--provider", "deepseek"}
		managedStateFixture(t, NativePi, argv)
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("codex env login is the provisioned auth.json", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("OPENAI_API_KEY", key)
		fixtureCLIState(t, NativeCodex, nil)
		argv := []string{"codex", "exec", "-m", "gpt-5"}
		state, _ := managedStateFixture(t, NativeCodex, argv)
		if _, err := os.Lstat(filepath.Join(state, "auth.json")); err != nil {
			t.Fatalf("provisioning did not inject auth.json: %v", err)
		}
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateIdentified || ev.material != key ||
			ev.Subject != protocol.CredentialSubjectAPIKey ||
			ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}) {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("codex host key behind a present auth.json is dormant", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("OPENAI_API_KEY", key)
		fixtureCLIState(t, NativeCodex, map[string]string{"auth.json": `{}`})
		argv := []string{"codex", "exec"}
		state, _ := managedStateFixture(t, NativeCodex, argv)
		raw, err := os.ReadFile(filepath.Join(state, "auth.json"))
		if err != nil || strings.TrimSpace(string(raw)) != `{}` {
			t.Fatalf("provisioning must not touch an existing auth.json: %q err=%v", raw, err)
		}
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("codex custom provider env_key never leaves the host", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("RELAY_API_KEY", key)
		fixtureCLIState(t, NativeCodex, map[string]string{
			"config.toml": "model_provider = \"relay\"\n\n[model_providers.relay]\nbase_url = \"https://relay.example.com/v1\"\nenv_key = \"RELAY_API_KEY\"\n",
		})
		argv := []string{"codex", "exec"}
		managedStateFixture(t, NativeCodex, argv)
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("claude env login is the provisioned helper files", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("ANTHROPIC_API_KEY", key)
		fixtureCLIState(t, NativeClaude, nil)
		argv := []string{"claude", "-m", "opus"}
		state, _ := managedStateFixture(t, NativeClaude, argv)
		if _, err := os.Lstat(filepath.Join(state, "api-key")); err != nil {
			t.Fatalf("provisioning did not install the api-key file: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(state, "settings.json")); err != nil {
			t.Fatalf("provisioning did not install settings.json: %v", err)
		}
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateIdentified || ev.material != key ||
			ev.Subject != protocol.CredentialSubjectAPIKey ||
			ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}) || ev.Model != "opus" {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("claude gateway token maps only with routing", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("ANTHROPIC_AUTH_TOKEN", key)
		fixtureCLIState(t, NativeClaude, nil)
		argv := []string{"claude"}
		// Without routing the mapping fails closed: no helper files exist.
		state, note := managedStateFixture(t, NativeClaude, argv)
		if _, err := os.Lstat(filepath.Join(state, "api-key")); !os.IsNotExist(err) {
			t.Fatal("an unrouted token must never be provisioned")
		}
		if note == "" {
			t.Fatal("provisioning must report the unmapped gateway login")
		}
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
			t.Fatalf("ev=%+v", ev)
		}
		// With usable routing the token is the mapped credential and the
		// base URL rides the settings env block.
		t.Setenv("ANTHROPIC_BASE_URL", "https://gateway.example.com")
		state, note = managedStateFixture(t, NativeClaude, argv)
		if note != "" {
			t.Fatalf("unexpected provisioning note: %s", note)
		}
		if _, err := os.Lstat(filepath.Join(state, "api-key")); err != nil {
			t.Fatalf("provisioning did not install the api-key file: %v", err)
		}
		ev = Recognize(argv)
		if ev.State != protocol.CredentialStateIdentified || ev.material != key ||
			ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://gateway.example.com"}) {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("claude settings env key with a different mapped host key stays unknown", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("ANTHROPIC_API_KEY", key)
		fixtureCLIState(t, NativeClaude, map[string]string{
			"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + modelsKey + `"}}`,
		})
		argv := []string{"claude"}
		state, _ := managedStateFixture(t, NativeClaude, argv)
		// Provisioning really installed its helper next to the env block —
		// the ambiguity the recognition must keep unknown.
		if _, err := os.Lstat(filepath.Join(state, "api-key")); err != nil {
			t.Fatalf("provisioning did not install the api-key file: %v", err)
		}
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
			t.Fatalf("ev=%+v", ev)
		}
	})

	t.Run("settings env block is the file evidence the CLI applies", func(t *testing.T) {
		clearCredentialEnv(t)
		fixtureCLIState(t, NativeClaude, map[string]string{
			"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + key + `", "ANTHROPIC_BASE_URL": "https://relay.example.com"}}`,
		})
		argv := []string{"claude"}
		managedStateFixture(t, NativeClaude, argv)
		ev := Recognize(argv)
		if ev.State != protocol.CredentialStateIdentified || ev.material != key ||
			ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://relay.example.com"}) {
			t.Fatalf("ev=%+v", ev)
		}
	})
}

// TestManagedClaudeMappedRelayEndpointMatchesRecognition walks the F7 rule
// through the real ProvisionEnvLogin: when a host API-key login is mapped
// without host routing, the provisioned settings.json keeps the source env
// block intact — its own ANTHROPIC_BASE_URL is the endpoint in effect — and
// host routing the provisioning writes overrides the block. Recognition is
// asserted per field against the state the launch actually wrote.
func TestManagedClaudeMappedRelayEndpointMatchesRecognition(t *testing.T) {
	clearCredentialEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-managed-mapped")
	argv := []string{"claude", "-m", "opus"}

	// Mapped without host routing: the block's own relay endpoint survives
	// provisioning and governs recognition.
	fixtureCLIState(t, NativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_BASE_URL": "https://relay.example.com"}}`,
	})
	state, note := managedStateFixture(t, NativeClaude, argv)
	if note != "" {
		t.Fatalf("mapping must be applied, note = %q", note)
	}
	raw, err := os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var provisioned struct {
		APIKeyHelper json.RawMessage `json:"apiKeyHelper"`
		Env          struct {
			BaseURL string `json:"ANTHROPIC_BASE_URL"`
		} `json:"env"`
	}
	if err := json.Unmarshal(raw, &provisioned); err != nil {
		t.Fatal(err)
	}
	if !claudeSettingsHasOwnLogin(provisioned.APIKeyHelper) {
		t.Fatalf("provisioning did not install the helper: %s", raw)
	}
	if provisioned.Env.BaseURL != "https://relay.example.com" {
		t.Fatalf("provisioned env block lost the source relay endpoint: %s", raw)
	}
	ev := Recognize(argv)
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-managed-mapped" ||
		ev.Subject != protocol.CredentialSubjectAPIKey || ev.Model != "opus" ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://relay.example.com"}) {
		t.Fatalf("ev=%+v", ev)
	}

	// Host routing the provisioning writes overrides the source block's
	// endpoint: the provisioned env block carries the gateway URL, and
	// recognition reports the same.
	t.Setenv("ANTHROPIC_BASE_URL", "https://gateway.example.com")
	state, note = managedStateFixture(t, NativeClaude, argv)
	if note != "" {
		t.Fatalf("mapping must be applied, note = %q", note)
	}
	raw, err = os.ReadFile(filepath.Join(state, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &provisioned); err != nil {
		t.Fatal(err)
	}
	if provisioned.Env.BaseURL != "https://gateway.example.com" {
		t.Fatalf("provisioned routing not overridden: %s", raw)
	}
	ev = Recognize(argv)
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-managed-mapped" ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: "https://gateway.example.com"}) {
		t.Fatalf("ev=%+v", ev)
	}
}
