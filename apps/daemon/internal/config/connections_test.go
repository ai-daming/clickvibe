package config

import (
	"fmt"
	"strings"
	"testing"
)

const connectionsFixture = `{
	"node_id": "n",
	"state_dir": "/tmp/cv-connections",
	"model_connections": {
		"zhipu": {
			"protocol": "anthropic-messages",
			"base_url": "https://open.bigmodel.cn/api/anthropic",
			"credential_env": "ZHIPU_API_KEY"
		},
		"deepseek": {
			"protocol": "openai-responses",
			"base_url": "https://api.deepseek.com/v1",
			"credential_env": "DEEPSEEK_API_KEY"
		}
	},
	"intake_agent": {"backend": "claude", "provider": "zhipu", "model": "glm-5.3-flash"},
	"defaults": {
		"roles": {
			"lead": {"backend": "claude", "provider": "zhipu", "model": "glm-5.3-flash"},
			"worker": {"backend": "pi", "provider": "zhipu", "model": "zhipu/glm-5.3-flash"},
			"reviewer": {"backend": "codex", "provider": "deepseek", "model": "deepseek-chat"}
		}
	},
	"repos": [{"repo": "ai-daming/clickvibe"}]
}`

func TestParseModelConnectionsRoles(t *testing.T) {
	cfg, err := Parse([]byte(connectionsFixture))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cfg.ModelConnections) != 2 {
		t.Fatalf("connections = %d, want 2", len(cfg.ModelConnections))
	}
	zhipu := cfg.ModelConnections["zhipu"]
	if zhipu.Protocol != ProtocolAnthropicMessages || zhipu.BaseURL != "https://open.bigmodel.cn/api/anthropic" || zhipu.CredentialEnv != "ZHIPU_API_KEY" {
		t.Fatalf("zhipu resolved incorrectly: %+v", zhipu)
	}
	roles := cfg.Repos[0].Roles
	if roles.Lead.Provider != "zhipu" || roles.Worker.Provider != "zhipu" || roles.Reviewer.Provider != "deepseek" {
		t.Fatalf("role providers not resolved: %+v", roles)
	}
	if cfg.IntakeAgent.Backend != IntakeBackendClaude || cfg.IntakeAgent.Provider != "zhipu" {
		t.Fatalf("intake agent not resolved: %+v", cfg.IntakeAgent)
	}
}

func TestParseLegacyConfigWithoutConnections(t *testing.T) {
	data := `{"node_id":"n","state_dir":"/tmp/cv-legacy","repos":[{"repo":"ai-daming/clickvibe"}]}`
	cfg, err := Parse([]byte(data))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.ModelConnections != nil {
		t.Fatalf("expected no connections, got %v", cfg.ModelConnections)
	}
	roles := cfg.Repos[0].Roles
	if roles.Lead.Backend != BackendCodex || roles.Lead.Model != "default" ||
		roles.Worker.Backend != BackendPi || roles.Worker.Model != "zai/glm-5.3-flash" ||
		roles.Reviewer.Backend != BackendCodex || roles.Reviewer.Model != "default" {
		t.Fatalf("legacy role defaults changed: %+v", roles)
	}
	if cfg.IntakeAgent.Backend != IntakeBackendPi || cfg.IntakeAgent.Provider != "" {
		t.Fatalf("legacy intake defaults changed: %+v", cfg.IntakeAgent)
	}
}

func TestParseUnknownRoleProvider(t *testing.T) {
	data := `{"node_id":"n","state_dir":"/tmp/cv-x","model_connections":{"a":{"protocol":"openai-responses","base_url":"https://api.example.com/v1","credential_env":"A_KEY"}},"defaults":{"roles":{"lead":{"backend":"codex","provider":"missing","model":"gpt"}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	_, err := Parse([]byte(data))
	if err == nil || !strings.Contains(err.Error(), `roles.lead.provider "missing"`) {
		t.Fatalf("err = %v, want unknown provider error", err)
	}
}

func TestParseRoleProviderRequiresConcreteModel(t *testing.T) {
	for _, model := range []string{"", "default"} {
		data := `{"node_id":"n","state_dir":"/tmp/cv-x","model_connections":{"a":{"protocol":"openai-responses","base_url":"https://api.example.com/v1","credential_env":"A_KEY"}},"defaults":{"roles":{"lead":{"backend":"codex","provider":"a","model":"` + model + `"}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`
		_, err := Parse([]byte(data))
		if err == nil || !strings.Contains(err.Error(), "roles.lead.model must name a concrete model") {
			t.Fatalf("model %q: err = %v, want concrete-model error", model, err)
		}
	}
}

func TestParseRoleProviderProtocolCompatibility(t *testing.T) {
	// codex requires openai-responses, claude requires anthropic-messages,
	// pi accepts all three declared protocols.
	accept := map[string]string{
		"codex:" + ProtocolOpenAIResponses:    "",
		"claude:" + ProtocolAnthropicMessages: "",
		"pi:" + ProtocolAnthropicMessages:     "",
		"pi:" + ProtocolOpenAIResponses:       "",
		"pi:" + ProtocolOpenAICompletions:     "",
	}
	reject := map[string]string{
		"codex:" + ProtocolAnthropicMessages: "requires protocol",
		"claude:" + ProtocolOpenAIResponses:  "requires protocol",
		"pi:google-generative-ai":            "not supported by backend pi",
	}
	for key, wantErr := range accept {
		backend, protocol := key[:strings.IndexByte(key, ':')], key[strings.IndexByte(key, ':')+1:]
		if err := validateConnectionProtocol("test", backend, protocol); err != nil {
			t.Fatalf("%s: unexpected error %v", key, err)
		}
		_ = wantErr
	}
	for key, want := range reject {
		backend, protocol := key[:strings.IndexByte(key, ':')], key[strings.IndexByte(key, ':')+1:]
		err := validateConnectionProtocol("test", backend, protocol)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %v, want %q", key, err, want)
		}
	}
}

func TestParseRoleProviderOnACPRole(t *testing.T) {
	data := `{"node_id":"n","state_dir":"/tmp/cv-x","model_connections":{"a":{"protocol":"anthropic-messages","base_url":"https://api.example.com","credential_env":"A_KEY"}},"defaults":{"roles":{"lead":{"backend":"acp","provider":"a","model":"m"}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	_, err := Parse([]byte(data))
	if err == nil || !strings.Contains(err.Error(), "not supported with the acp backend") {
		t.Fatalf("err = %v, want acp rejection", err)
	}
	// Legacy acp without a provider keeps working.
	legacy := `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"lead":{"backend":"acp"}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	if _, err := Parse([]byte(legacy)); err != nil {
		t.Fatalf("legacy acp parse: %v", err)
	}
}

func TestParseModelConnectionsValidation(t *testing.T) {
	valid := func(name, protocol, url, env string) string {
		return `{"node_id":"n","state_dir":"/tmp/cv-x","model_connections":{"` + name + `":{"protocol":"` + protocol + `","base_url":"` + url + `","credential_env":"` + env + `"}},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	}
	if _, err := Parse([]byte(valid("ok", ProtocolOpenAICompletions, "http://127.0.0.1:11434/v1", "LOCAL_KEY"))); err != nil {
		t.Fatalf("valid local endpoint: %v", err)
	}
	cases := []struct{ name, data, want string }{
		{"bad name", valid("Bad Name", ProtocolOpenAIResponses, "https://api.example.com/v1", "K"), "not a valid connection name"},
		{"bad protocol", valid("a", "grpc", "https://api.example.com/v1", "K"), "protocol must be one of"},
		{"relative url", valid("a", ProtocolOpenAIResponses, "/api", "K"), "absolute http(s) URL"},
		{"non-http scheme", valid("a", ProtocolOpenAIResponses, "ftp://api.example.com", "K"), "absolute http(s) URL"},
		{"userinfo", valid("a", ProtocolOpenAIResponses, "https://user:pass@api.example.com/v1", "K"), "must not embed credentials"},
		{"query", valid("a", ProtocolOpenAIResponses, "https://api.example.com/v1?key=x", "K"), "must not contain a query or fragment"},
		{"fragment", valid("a", ProtocolOpenAIResponses, "https://api.example.com/v1#frag", "K"), "must not contain a query or fragment"},
		{"lowercase env", valid("a", ProtocolOpenAIResponses, "https://api.example.com/v1", "lower_key"), "uppercase environment variable name"},
		{"reserved env", valid("a", ProtocolOpenAIResponses, "https://api.example.com/v1", ControlTokenEnv), "reserved"},
		{"clickvibe env", valid("a", ProtocolOpenAIResponses, "https://api.example.com/v1", "CLICKVIBE_TOKEN"), "reserved"},
		{"github env", valid("a", ProtocolOpenAIResponses, "https://api.example.com/v1", "GH_TOKEN"), "reserved for GitHub credentials"},
		{"github config env", valid("a", ProtocolOpenAIResponses, "https://api.example.com/v1", "GH_CONFIG_DIR"), "reserved for GitHub credentials"},
		{"github enterprise env", valid("a", ProtocolOpenAIResponses, "https://api.example.com/v1", "GITHUB_ENTERPRISE_TOKEN"), "reserved for GitHub credentials"},
	}
	for _, tc := range cases {
		_, err := Parse([]byte(tc.data))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestRepoOverrideClearsStaleProviderAndModel(t *testing.T) {
	cfg, err := Parse([]byte(connectionsFixture))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	repo := cfg.Repos[0]
	// Switching the worker tool without a model or provider drops both
	// inherited values: the old model must not serve the new tool.
	changed, err := repo.WithOverride([]byte(`{"roles":{"worker":{"backend":"codex"}}}`))
	if err != nil {
		t.Fatalf("override: %v", err)
	}
	if changed.Roles.Worker.Backend != BackendCodex || changed.Roles.Worker.Provider != "" || changed.Roles.Worker.Model != "" {
		t.Fatalf("worker after tool change: %+v", changed.Roles.Worker)
	}
	// Other roles keep their resolved values.
	if changed.Roles.Lead.Provider != "zhipu" || changed.Roles.Reviewer.Provider != "deepseek" {
		t.Fatalf("unrelated roles changed: %+v", changed.Roles)
	}
	// Switching provider without a model clears the stale model, which then
	// fails concrete-model validation instead of silently mixing providers.
	_, err = repo.WithOverride([]byte(`{"roles":{"worker":{"provider":"deepseek"}}}`))
	if err == nil || !strings.Contains(err.Error(), "must name a concrete model") {
		t.Fatalf("provider-only override: err = %v", err)
	}
	// A provider change with an explicit model keeps both.
	changed, err = repo.WithOverride([]byte(`{"roles":{"worker":{"provider":"deepseek","model":"deepseek-chat"}}}`))
	if err != nil {
		t.Fatalf("provider override: %v", err)
	}
	if changed.Roles.Worker.Provider != "deepseek" || changed.Roles.Worker.Model != "deepseek-chat" {
		t.Fatalf("worker after provider change: %+v", changed.Roles.Worker)
	}
	// A provider change with an explicit model keeps both (reviewer moves
	// to pi so the zhipu anthropic-messages connection is compatible).
	changed, err = repo.WithOverride([]byte(`{"roles":{"reviewer":{"backend":"pi","provider":"zhipu","model":"zhipu/glm-5.3-flash"}}}`))
	if err != nil {
		t.Fatalf("reviewer override: %v", err)
	}
	if changed.Roles.Reviewer.Provider != "zhipu" || changed.Roles.Reviewer.Model != "zhipu/glm-5.3-flash" {
		t.Fatalf("reviewer after provider+model change: %+v", changed.Roles.Reviewer)
	}
	// A provider override that fails validation rejects the whole overlay.
	if _, err := repo.WithOverride([]byte(`{"roles":{"worker":{"backend":"codex","provider":"zhipu","model":"glm-5.3-flash"}}}`)); err == nil ||
		!strings.Contains(err.Error(), "requires protocol") {
		t.Fatalf("worker codex/deepseek protocol mismatch: err = %v", err)
	}
}

func TestDefaultsOverlayClearsInheritedModelOnToolChange(t *testing.T) {
	data := `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"worker":{"backend":"codex"}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	cfg, err := Parse([]byte(data))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	worker := cfg.Repos[0].Roles.Worker
	if worker.Backend != BackendCodex || worker.Model != "" {
		t.Fatalf("worker inherited a stale pi model: %+v", worker)
	}
}

func TestIntakeAgentValidation(t *testing.T) {
	base := `{"node_id":"n","state_dir":"/tmp/cv-x","model_connections":{"a":{"protocol":"%s","base_url":"https://api.example.com","credential_env":"K"}},"intake_agent":{"backend":"%s","provider":"a","model":"m"},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	if _, err := Parse([]byte(fmt.Sprintf(base, ProtocolAnthropicMessages, "claude"))); err != nil {
		t.Fatalf("intake claude+anthropic: %v", err)
	}
	if _, err := Parse([]byte(fmt.Sprintf(base, ProtocolOpenAIResponses, "codex"))); err != nil {
		t.Fatalf("intake codex+responses: %v", err)
	}
	if _, err := Parse([]byte(fmt.Sprintf(base, ProtocolOpenAICompletions, "claude"))); err == nil || !strings.Contains(err.Error(), "requires protocol") {
		t.Fatalf("intake protocol mismatch: err = %v", err)
	}
	unknown := `{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"backend":"pi","provider":"gone","model":"m"},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	if _, err := Parse([]byte(unknown)); err == nil || !strings.Contains(err.Error(), "intake_agent.provider") {
		t.Fatalf("intake unknown provider: err = %v", err)
	}
	defaultModel := `{"node_id":"n","state_dir":"/tmp/cv-x","model_connections":{"a":{"protocol":"anthropic-messages","base_url":"https://api.example.com","credential_env":"K"}},"intake_agent":{"backend":"pi","provider":"a","model":"default"},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	if _, err := Parse([]byte(defaultModel)); err == nil || !strings.Contains(err.Error(), "concrete model") {
		t.Fatalf("intake default model: err = %v", err)
	}
	if _, err := normalizeIntakeAgent(IntakeAgent{Backend: "gemini"}, nil); err == nil || !strings.Contains(err.Error(), "must be pi, codex or claude") {
		t.Fatalf("intake backend: err = %v", err)
	}
}
