package credrecog

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestScanCodexConfig(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		want   codexTomlDoc
		wantOK bool
	}{
		{name: "root selections", raw: "# comment\nmodel = \"gpt-5\"\nmodel_provider = \"relay\"\n",
			want: codexTomlDoc{model: "gpt-5", modelProvider: "relay", profiles: map[string]codexTomlProfile{}, providers: map[string]codexTomlProvider{}}, wantOK: true},
		{name: "profiles and providers", raw: "[profiles.team]\nmodel = \"gpt-5\"\nmodel_provider = \"relay\"\n\n[model_providers.relay]\nname = \"Relay\"\nbase_url = \"https://relay.example.com/v1\"\nenv_key = \"RELAY_API_KEY\"\nwire_api = \"chat\"\n",
			want: codexTomlDoc{
				modelProvider: "",
				profiles:      map[string]codexTomlProfile{"team": {model: "gpt-5", modelProvider: "relay"}},
				providers:     map[string]codexTomlProvider{"relay": {name: "Relay", baseURL: "https://relay.example.com/v1", envKey: "RELAY_API_KEY", wireAPI: "chat"}},
			}, wantOK: true},
		{name: "unrelated sections and scalars are ignored", raw: "[sandbox]\nmode = \"read-only\"\n\n[top]\nx = 3\ny = true\n",
			want: codexTomlDoc{profiles: map[string]codexTomlProfile{}, providers: map[string]codexTomlProvider{}}, wantOK: true},
		{name: "multiline string", raw: "model = \"\"\"gpt\"\"\"\n", wantOK: false},
		{name: "array value", raw: "notify = [\"a\", \"b\"]\n", wantOK: false},
		{name: "inline table", raw: "x = { a = 1 }\n", wantOK: false},
		{name: "array of tables", raw: "[[mcp_servers]]\n", wantOK: false},
		{name: "quoted key segment", raw: "[profiles.\"my name\"]\nmodel = \"gpt-5\"\n", wantOK: false},
		{name: "duplicate assignment", raw: "model = \"a\"\nmodel = \"b\"\n", wantOK: false},
		{name: "redefined table", raw: "[profiles.team]\n[profiles.team]\n", wantOK: false},
		{name: "unrecognized provider field", raw: "[model_providers.relay]\nbearer = \"tok\"\n", wantOK: false},
		{name: "unrecognized profile field", raw: "[profiles.team]\napi_key = \"sk\"\n", wantOK: false},
		{name: "non-string model", raw: "model = 5\n", wantOK: false},
		{name: "inline comment tolerated", raw: "model = \"gpt-5\" # choice\n",
			want: codexTomlDoc{model: "gpt-5", profiles: map[string]codexTomlProfile{}, providers: map[string]codexTomlProvider{}}, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, ok := scanCodexConfig([]byte(tc.raw))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if doc.model != tc.want.model || doc.modelProvider != tc.want.modelProvider {
				t.Fatalf("root = %+v, want %+v", doc, tc.want)
			}
			if len(doc.profiles) != len(tc.want.profiles) || len(doc.providers) != len(tc.want.providers) {
				t.Fatalf("doc = %+v, want %+v", doc, tc.want)
			}
			for k, v := range tc.want.profiles {
				if doc.profiles[k] != v {
					t.Fatalf("profile %q = %+v, want %+v", k, doc.profiles[k], v)
				}
			}
			for k, v := range tc.want.providers {
				if doc.providers[k] != v {
					t.Fatalf("provider %q = %+v, want %+v", k, doc.providers[k], v)
				}
			}
		})
	}
}

// TestRecognizeCodexCredential covers the stored auth.json sources and the
// failure paths of the builtin service.
func TestRecognizeCodexCredential(t *testing.T) {
	const key = "sk-fixture-codex"
	clearCredentialEnv(t)
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json": `{"OPENAI_API_KEY": "` + key + `"}`,
	})
	ev := Recognize([]string{"codex", "exec", "-m", "gpt-5"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}) || ev.Model != "gpt-5" {
		t.Fatalf("ev=%+v", ev)
	}
	// OAuth with a stable documented account identifier.
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json": `{"tokens": {"access_token": "tok", "refresh_token": "tok2", "account_id": "acct_1"}}`,
	})
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectOAuthAccount || ev.material != "acct_1" {
		t.Fatalf("ev=%+v", ev)
	}
	// auth.json is absent, so the provisioning gate is open: the launch maps
	// the host OPENAI_API_KEY into the fresh private auth.json
	// (provisionCodexEnvLogin) before Codex reads it — the documented
	// environment variable acts only through that file injection.
	fixtureCLIState(t, NativeCodex, nil)
	t.Setenv("OPENAI_API_KEY", key)
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != key {
		t.Fatalf("ev=%+v", ev)
	}
	t.Setenv("OPENAI_API_KEY", "")
	// Missing auth.json without any environment key is provably
	// unconfigured.
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q", ev.State)
	}
	// Corrupt auth.json stays read-failed.
	fixtureCLIState(t, NativeCodex, map[string]string{"auth.json": "{oops"})
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

// TestRecognizeCodexCredentialConfigToml covers the service resolution
// through config.toml: a valid auth.json must never derive a builtin openai
// identity while the actual service configuration is unreadable or custom.
func TestRecognizeCodexCredentialConfigToml(t *testing.T) {
	const key = "sk-fixture-codex-config"
	clearCredentialEnv(t)
	validAuth := `{"OPENAI_API_KEY": "` + key + `"}`

	// A custom provider with endpoint evidence and its own env_key: the
	// auth.json openai key is not the credential in effect. The host
	// RELAY_API_KEY value is a dormant credential: the closed managed
	// environment never carries it into the Codex process, and no provisioner
	// maps a custom env_key into the private state — so the binding is
	// provably unconfigured whether the host variable is set or not.
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json":   validAuth,
		"config.toml": "model_provider = \"relay\"\n\n[model_providers.relay]\nbase_url = \"https://relay.example.com/v1\"\nenv_key = \"RELAY_API_KEY\"\n",
	})
	t.Setenv("RELAY_API_KEY", "sk-relay")
	ev := Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
		t.Fatalf("ev=%+v", ev)
	}
	// Without the provider's environment key the binding is provably
	// unconfigured the same way, not identified through the auth.json openai
	// key.
	t.Setenv("RELAY_API_KEY", "")
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q", ev.State)
	}
	// A provider entry without endpoint evidence leaves the service
	// unresolved: the facts stay, no ID is invented.
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json":   validAuth,
		"config.toml": "model_provider = \"relay\"\n\n[model_providers.relay]\nenv_key = \"RELAY_API_KEY\"\n",
	})
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonServiceUnresolved {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatalf("facts = %+v", ev)
	}
	// An unknown provider name is unresolved the same way.
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json":   validAuth,
		"config.toml": "model_provider = \"mystery\"\n",
	})
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonServiceUnresolved {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// config.toml unreadable: recognition cannot conclude even though the
	// auth.json key itself is valid — never a builtin openai derivation.
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json":   validAuth,
		"config.toml": "model_provider = [broken\n",
	})
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// Benign unrelated configuration still recognizes the builtin service.
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json":   validAuth,
		"config.toml": "model = \"gpt-5\"\nsandbox_mode = \"read-only\"\ndisable_response_storage = true\n",
	})
	ev = Recognize([]string{"codex", "exec", "-m", "gpt-5.1"})
	if ev.State != protocol.CredentialStateIdentified || ev.Model != "gpt-5.1" ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}) {
		t.Fatalf("ev=%+v", ev)
	}
}

// TestRecognizeCodexCredentialServiceAffectingConfigKeys proves the
// conservative handling of root-level config.toml keys that could change
// the effective service or which credential governs but are outside the
// recognized set: recognition stays unknown instead of attributing the
// builtin openai default, while unrelated keys keep the builtin recognized.
func TestRecognizeCodexCredentialServiceAffectingConfigKeys(t *testing.T) {
	const key = "sk-fixture-codex-affecting"
	clearCredentialEnv(t)
	for _, tc := range []struct{ name, raw string }{
		{"profile selector", "profile = \"team\"\n\n[profiles.team]\nmodel_provider = \"relay\"\n"},
		{"chatgpt endpoint override", "chatgpt_base_url = \"https://chatgpt.example.com\"\n"},
		{"preferred auth method", "preferred_auth_method = \"apikey\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixtureCLIState(t, NativeCodex, map[string]string{
				"auth.json":   `{"OPENAI_API_KEY": "` + key + `"}`,
				"config.toml": tc.raw,
			})
			ev := Recognize([]string{"codex", "exec"})
			if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
				t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
			}
			if ev.material != "" || ev.Subject != "" || ev.Service.Kind != "" {
				t.Fatalf("service-affecting key misattributed: %+v", ev)
			}
		})
	}
}

// TestRecognizeCodexCredentialOverrides covers the argv ways the service and
// model are actually selected: `-c` overrides and `--profile`.
func TestRecognizeCodexCredentialOverrides(t *testing.T) {
	const key = "sk-fixture-codex-overrides"
	clearCredentialEnv(t)
	validAuth := `{"OPENAI_API_KEY": "` + key + `"}`
	configToml := "[model_providers.relay]\nbase_url = \"https://relay.example.com/v1\"\nenv_key = \"RELAY_API_KEY\"\n\n[profiles.team]\nmodel_provider = \"relay\"\nmodel = \"gpt-5\"\n"
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json":   validAuth,
		"config.toml": configToml,
	})

	// A `-c` override selects the custom service like config.toml would, but
	// its env_key credential never leaves the host: the closed managed
	// environment does not carry it and nothing provisions it, so the
	// binding stays provably unconfigured whatever the host value is.
	t.Setenv("RELAY_API_KEY", "sk-relay")
	ev := Recognize([]string{"codex", "exec", "-c", "model_provider=relay"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("ev=%+v", ev)
	}
	// A `-c` override that replaces endpoint evidence inline resolves the
	// service the same way — still without a credential in effect.
	ev = Recognize([]string{"codex", "exec", "-c", `model_providers.relay.base_url="https://other.example.com/v2"`, "-c", "model_provider=relay"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("ev=%+v", ev)
	}
	t.Setenv("RELAY_API_KEY", "")

	// `--profile` resolves the profile's own service selection.
	ev = Recognize([]string{"codex", "exec", "-p", "team"})
	if ev.State != protocol.CredentialStateUnconfigured {
		// The profile's relay provider has no env key set: provably
		// unconfigured, and definitely not builtin openai.
		t.Fatalf("state = %q reason = %q ev = %+v", ev.State, ev.Reason, ev)
	}
	if ev.Service.Kind == protocol.ServiceBuiltin && ev.Service.Name == "openai" {
		t.Fatal("profile service must not fall back to builtin openai")
	}
	// A `-c` override wins over the profile's service selection.
	t.Setenv("RELAY_API_KEY", "sk-relay")
	ev = Recognize([]string{"codex", "exec", "-p", "team", "-c", "model_provider=openai"})
	if ev.State != protocol.CredentialStateIdentified ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}) {
		t.Fatalf("ev=%+v", ev)
	}
	// The profile also selects the model when the argv names none.
	ev = Recognize([]string{"codex", "exec", "-c", "model_provider=openai", "-p", "team"})
	if ev.Model != "gpt-5" {
		t.Fatalf("model = %q", ev.Model)
	}
	t.Setenv("RELAY_API_KEY", "")

	// A profile the configuration does not define cannot be resolved.
	ev = Recognize([]string{"codex", "exec", "-p", "missing"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// An override recognition does not understand may affect the actual
	// service or authentication: stay unknown.
	ev = Recognize([]string{"codex", "exec", "-c", "api_key_env=MYVAR"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// An incomplete `-c` pair too.
	ev = Recognize([]string{"codex", "exec", "-c", "model_provider"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

// TestRecognizeCodexCredentialSecretLabelFiltered proves the label filter
// for Codex: a label that carries credential material is never reported.
func TestRecognizeCodexCredentialSecretLabelFiltered(t *testing.T) {
	clearCredentialEnv(t)
	const key = "sk-codex-secret-material"
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json": `{"OPENAI_API_KEY": "` + key + `"}`,
	})
	ev := Recognize([]string{"codex", "exec", "-m", key})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.Model != "" || ev.material != "" || ev.Subject != "" {
		t.Fatalf("secret label leaked: %+v", ev)
	}
}

func TestCodexConfigOverrideParsing(t *testing.T) {
	cases := []struct {
		raw  string
		want codexConfigOverride
	}{
		{"model_provider=relay", codexConfigOverride{key: "model_provider", value: "relay", complete: true}},
		{`model="gpt-5"`, codexConfigOverride{key: "model", value: "gpt-5", complete: true}},
		{`model_providers.r.base_url='https://x.example.com'`, codexConfigOverride{key: "model_providers.r.base_url", value: "https://x.example.com", complete: true}},
		{"model_provider", codexConfigOverride{key: "model_provider"}},
	}
	for _, tc := range cases {
		if got := parseCodexOverride(tc.raw); got != tc.want {
			t.Fatalf("parseCodexOverride(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
	}
}

// TestRecognizeCodexCredentialRewrittenEnvKey covers the shared
// managed-environment rule for a custom provider's env_key: a name the
// launch rewrites when composing the base environment (the proxy family —
// userinfo stripped, spelling canonicalized, credential-only values
// dropped) cannot be resolved from the recognition process's own host
// value, so the binding stays provably unconfigured instead of reporting a
// value the managed Codex process never receives.
func TestRecognizeCodexCredentialRewrittenEnvKey(t *testing.T) {
	clearCredentialEnv(t)
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json":   `{"OPENAI_API_KEY": "sk-fixture-codex"}`,
		"config.toml": "model_provider = \"relay\"\n\n[model_providers.relay]\nbase_url = \"https://relay.example.com/v1\"\nenv_key = \"HTTPS_PROXY\"\n",
	})
	t.Setenv("HTTPS_PROXY", "https://fixture-proxy.example.com:3128")
	ev := Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnconfigured || ev.material != "" {
		t.Fatalf("ev=%+v", ev)
	}
	// An allowlisted name the launch passes through verbatim still resolves.
	t.Setenv("HTTPS_PROXY", "")
	fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json":   `{"OPENAI_API_KEY": "sk-fixture-codex"}`,
		"config.toml": "model_provider = \"relay\"\n\n[model_providers.relay]\nbase_url = \"https://relay.example.com/v1\"\nenv_key = \"LANG\"\n",
	})
	t.Setenv("LANG", "C.UTF-8")
	ev = Recognize([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "C.UTF-8" {
		t.Fatalf("ev=%+v", ev)
	}
}
