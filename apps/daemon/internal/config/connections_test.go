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

func TestLegacyIntakeDeprecatedFieldsAccepted(t *testing.T) {
	base := `{"node_id":"n","state_dir":"/tmp/cv-x","model_connections":{"a":{"protocol":"%s","base_url":"https://api.example.com","credential_env":"K"}},"intake_agent":{"backend":"%s","provider":"a","model":"m"},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	cases := []string{
		fmt.Sprintf(base, ProtocolAnthropicMessages, "claude"),
		fmt.Sprintf(base, ProtocolOpenAIResponses, "codex"),
		fmt.Sprintf(base, ProtocolOpenAICompletions, "claude"),
		`{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"backend":"pi","provider":"gone","model":"m"},"repos":[{"repo":"ai-daming/clickvibe"}]}`,
		`{"node_id":"n","state_dir":"/tmp/cv-x","model_connections":{"a":{"protocol":"anthropic-messages","base_url":"https://api.example.com","credential_env":"K"}},"intake_agent":{"backend":"pi","provider":"a","model":"default"},"repos":[{"repo":"ai-daming/clickvibe"}]}`,
		`{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"backend":123,"provider":null,"model":["not-a-string"]},"repos":[{"repo":"ai-daming/clickvibe"}]}`,
		`{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"backend":{"x":1},"provider":false,"model":99},"repos":[{"repo":"ai-daming/clickvibe"}]}`,
	}
	for i, data := range cases {
		cfg, err := Parse([]byte(data))
		if err != nil {
			t.Fatalf("case %d: legacy intake deprecated fields must be ignored: %v", i, err)
		}
		lead := cfg.Repos[0].Roles.Lead
		if lead.Backend != BackendCodex || lead.Model != "default" || lead.Provider != "" {
			t.Fatalf("case %d: legacy intake overwrote lead: %+v", i, lead)
		}
	}
}

func TestLegacyIntakeStillRejectsUnknownFields(t *testing.T) {
	cases := []string{
		`{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"backend":"pi","bogus":1},"repos":[{"repo":"ai-daming/clickvibe"}]}`,
		`{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"backend":"pi"},"extra":1,"repos":[{"repo":"ai-daming/clickvibe"}]}`,
	}
	for i, data := range cases {
		if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Fatalf("case %d: err = %v, want unknown field rejection", i, err)
		}
	}
}

func TestLeadTimeSparsePriority(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	cases := []struct {
		name         string
		legacy       string
		defaults     string
		repo         string
		wantTimeout  *int
		wantFetchMin *int
	}{
		{"legacy only", `{"timeout_seconds":10,"fetch_min_interval_seconds":20}`, ``, ``, intPtr(10), intPtr(20)},
		{"defaults override timeout only", `{"timeout_seconds":10,"fetch_min_interval_seconds":20}`, `{"roles":{"lead":{"timeout_seconds":30}}}`, ``, intPtr(30), intPtr(20)},
		{"repo override defaults per field", `{"timeout_seconds":10,"fetch_min_interval_seconds":20}`, `{"roles":{"lead":{"timeout_seconds":30,"fetch_min_interval_seconds":40}}}`, `{"lead":{"timeout_seconds":50}}`, intPtr(50), intPtr(40)},
		{"defaults zero clears legacy", `{"timeout_seconds":10,"fetch_min_interval_seconds":20}`, `{"roles":{"lead":{"timeout_seconds":0}}}`, ``, intPtr(0), intPtr(20)},
		{"repo zero clears inherited", `{"timeout_seconds":10,"fetch_min_interval_seconds":20}`, `{"roles":{"lead":{"timeout_seconds":30,"fetch_min_interval_seconds":40}}}`, `{"lead":{"timeout_seconds":0,"fetch_min_interval_seconds":0}}`, intPtr(0), intPtr(0)},
		{"new values without legacy", ``, `{"roles":{"lead":{"fetch_min_interval_seconds":25}}}`, `{"lead":{"timeout_seconds":5}}`, intPtr(5), intPtr(25)},
		{"unset everywhere", ``, ``, ``, nil, nil},
	}
	for _, tc := range cases {
		legacyJSON := ""
		if tc.legacy != "" {
			legacyJSON = `,"intake_agent":` + tc.legacy
		}
		defJSON := ""
		if tc.defaults != "" {
			defJSON = `,"defaults":` + tc.defaults
		}
		repoJSON := ""
		if tc.repo != "" {
			repoJSON = `,"roles":` + tc.repo
		}
		data := `{"node_id":"n","state_dir":"/tmp/cv-x"` + legacyJSON + defJSON +
			`,"repos":[{"repo":"ai-daming/clickvibe"` + repoJSON + `}]}`
		cfg, err := Parse([]byte(data))
		if err != nil {
			t.Fatalf("%s: parse: %v", tc.name, err)
		}
		lead := cfg.Repos[0].Roles.Lead
		if !equalIntPtr(lead.TimeoutSeconds, tc.wantTimeout) {
			t.Fatalf("%s: timeout = %s, want %s", tc.name, formatIntPtr(lead.TimeoutSeconds), formatIntPtr(tc.wantTimeout))
		}
		if !equalIntPtr(lead.FetchMinIntervalSeconds, tc.wantFetchMin) {
			t.Fatalf("%s: fetch_min_interval = %s, want %s", tc.name, formatIntPtr(lead.FetchMinIntervalSeconds), formatIntPtr(tc.wantFetchMin))
		}
	}
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func formatIntPtr(p *int) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprintf("%d", *p)
}

func TestLeadTimeValidation(t *testing.T) {
	max := fmt.Sprintf("%d", maxRoleTimeSeconds)
	over := fmt.Sprintf("%d", maxRoleTimeSeconds+1)
	cases := []struct {
		name string
		data string
		want string
	}{
		{"defaults negative timeout", `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"lead":{"timeout_seconds":-1}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`, "defaults.roles.lead.timeout_seconds"},
		{"defaults overflow fetch", `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"lead":{"fetch_min_interval_seconds":` + over + `}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`, "defaults.roles.lead.fetch_min_interval_seconds"},
		{"defaults invalid even when repo overrides", `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"lead":{"timeout_seconds":` + over + `}}},"repos":[{"repo":"ai-daming/clickvibe","roles":{"lead":{"timeout_seconds":10}}}]}`, "defaults.roles.lead.timeout_seconds"},
		{"repo negative timeout", `{"node_id":"n","state_dir":"/tmp/cv-x","repos":[{"repo":"ai-daming/clickvibe","roles":{"lead":{"timeout_seconds":-1}}}]}`, "roles.lead.timeout_seconds"},
		{"repo overflow fetch", `{"node_id":"n","state_dir":"/tmp/cv-x","repos":[{"repo":"ai-daming/clickvibe","roles":{"lead":{"fetch_min_interval_seconds":` + over + `}}}]}`, "roles.lead.fetch_min_interval_seconds"},
		{"legacy negative timeout", `{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"timeout_seconds":-1},"repos":[{"repo":"ai-daming/clickvibe"}]}`, "intake_agent.timeout_seconds"},
		{"legacy overflow fetch", `{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"fetch_min_interval_seconds":` + over + `},"repos":[{"repo":"ai-daming/clickvibe"}]}`, "intake_agent.fetch_min_interval_seconds"},
	}
	for _, tc := range cases {
		_, err := Parse([]byte(tc.data))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	allowed := []string{
		`{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"timeout_seconds":0,"fetch_min_interval_seconds":` + max + `},"repos":[{"repo":"ai-daming/clickvibe"}]}`,
		`{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"lead":{"timeout_seconds":0}}},"repos":[{"repo":"ai-daming/clickvibe","roles":{"lead":{"timeout_seconds":` + max + `,"fetch_min_interval_seconds":0}}}]}`,
	}
	for i, data := range allowed {
		if _, err := Parse([]byte(data)); err != nil {
			t.Fatalf("allowed case %d: parse: %v", i, err)
		}
	}
}

func TestNonLeadTimeFieldsRejected(t *testing.T) {
	cases := []struct {
		name string
		data string
		want string
	}{
		{"defaults worker timeout", `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"worker":{"timeout_seconds":1}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`, "roles.worker.timeout_seconds is only supported on the lead role"},
		{"defaults reviewer fetch", `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"reviewer":{"fetch_min_interval_seconds":0}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`, "roles.reviewer.fetch_min_interval_seconds is only supported on the lead role"},
		{"defaults worker invalid even with repo override", `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"worker":{"timeout_seconds":1}}},"repos":[{"repo":"ai-daming/clickvibe","roles":{"worker":{"timeout_seconds":2}}}]}`, "defaults.roles.worker.timeout_seconds"},
		{"repo worker timeout", `{"node_id":"n","state_dir":"/tmp/cv-x","repos":[{"repo":"ai-daming/clickvibe","roles":{"worker":{"timeout_seconds":0}}}]}`, "roles.worker.timeout_seconds is only supported on the lead role"},
		{"repo reviewer fetch", `{"node_id":"n","state_dir":"/tmp/cv-x","repos":[{"repo":"ai-daming/clickvibe","roles":{"reviewer":{"fetch_min_interval_seconds":5}}}]}`, "roles.reviewer.fetch_min_interval_seconds is only supported on the lead role"},
	}
	for _, tc := range cases {
		_, err := Parse([]byte(tc.data))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestLeadTimeAPIOverride(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	base := `{"node_id":"n","state_dir":"/tmp/cv-x","defaults":{"roles":{"lead":{"timeout_seconds":30,"fetch_min_interval_seconds":40}}},"repos":[{"repo":"ai-daming/clickvibe"}]}`
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	repo := cfg.Repos[0]
	cases := []struct {
		name      string
		override  string
		wantTime  *int
		wantFetch *int
	}{
		{"sparse timeout", `{"roles":{"lead":{"timeout_seconds":60}}}`, intPtr(60), intPtr(40)},
		{"sparse fetch", `{"roles":{"lead":{"fetch_min_interval_seconds":70}}}`, intPtr(30), intPtr(70)},
		{"explicit zero clears", `{"roles":{"lead":{"timeout_seconds":0,"fetch_min_interval_seconds":0}}}`, intPtr(0), intPtr(0)},
	}
	for _, tc := range cases {
		changed, err := repo.WithOverride([]byte(tc.override))
		if err != nil {
			t.Fatalf("%s: override: %v", tc.name, err)
		}
		lead := changed.Roles.Lead
		if !equalIntPtr(lead.TimeoutSeconds, tc.wantTime) || !equalIntPtr(lead.FetchMinIntervalSeconds, tc.wantFetch) {
			t.Fatalf("%s: got (%s, %s), want (%s, %s)", tc.name,
				formatIntPtr(lead.TimeoutSeconds), formatIntPtr(lead.FetchMinIntervalSeconds),
				formatIntPtr(tc.wantTime), formatIntPtr(tc.wantFetch))
		}
	}
	legacyCfg, err := Parse([]byte(`{"node_id":"n","state_dir":"/tmp/cv-x","intake_agent":{"timeout_seconds":10,"fetch_min_interval_seconds":20},"repos":[{"repo":"ai-daming/clickvibe"}]}`))
	if err != nil {
		t.Fatalf("parse legacy: %v", err)
	}
	cleared, err := legacyCfg.Repos[0].WithOverride([]byte(`{"roles":{"lead":{"timeout_seconds":0}}}`))
	if err != nil {
		t.Fatalf("clear legacy via override: %v", err)
	}
	if !equalIntPtr(cleared.Roles.Lead.TimeoutSeconds, intPtr(0)) || !equalIntPtr(cleared.Roles.Lead.FetchMinIntervalSeconds, intPtr(20)) {
		t.Fatalf("override after legacy: got (%s, %s), want (0, 20)",
			formatIntPtr(cleared.Roles.Lead.TimeoutSeconds), formatIntPtr(cleared.Roles.Lead.FetchMinIntervalSeconds))
	}

	over := fmt.Sprintf("%d", maxRoleTimeSeconds+1)
	invalid := []struct {
		name     string
		override string
		want     string
	}{
		{"negative timeout", `{"roles":{"lead":{"timeout_seconds":-1}}}`, "roles.lead.timeout_seconds"},
		{"overflow fetch", `{"roles":{"lead":{"fetch_min_interval_seconds":` + over + `}}}`, "roles.lead.fetch_min_interval_seconds"},
		{"worker timeout", `{"roles":{"worker":{"timeout_seconds":1}}}`, "roles.worker.timeout_seconds is only supported on the lead role"},
		{"reviewer fetch", `{"roles":{"reviewer":{"fetch_min_interval_seconds":1}}}`, "roles.reviewer.fetch_min_interval_seconds is only supported on the lead role"},
	}
	for _, tc := range invalid {
		if _, err := repo.WithOverride([]byte(tc.override)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}
