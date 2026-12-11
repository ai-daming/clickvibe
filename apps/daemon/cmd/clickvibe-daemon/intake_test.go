package main

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func TestNewIntakeAgentSelectsConfiguredBackend(t *testing.T) {
	for _, test := range []struct {
		backend string
		want    intakeagent.Agent
	}{
		{config.IntakeBackendPi, (*intakeagent.PiAgent)(nil)},
		{config.IntakeBackendCodex, (*intakeagent.CodexAgent)(nil)},
		{config.IntakeBackendClaude, (*intakeagent.ClaudeAgent)(nil)},
	} {
		t.Run(test.backend, func(t *testing.T) {
			data := fmt.Appendf(nil, `{
				"node_id": "intake-test",
				"state_dir": %q,
				"intake_agent": {"backend": %q},
				"repos": [{"repo": "owner/repo"}]
			}`, t.TempDir(), test.backend)
			cfg, err := config.Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			if got := newIntakeAgent(cfg); reflect.TypeOf(got) != reflect.TypeOf(test.want) {
				t.Fatalf("newIntakeAgent(%q) = %T, want %T", test.backend, got, test.want)
			}
		})
	}
}

func TestConfiguredAgentBackendsAcrossRoles(t *testing.T) {
	for _, test := range []struct {
		backend, protocol string
	}{
		{config.BackendCodex, "openai-responses"},
		{config.BackendPi, "openai-completions"},
		{config.BackendClaude, "anthropic-messages"},
	} {
		t.Run(test.backend, func(t *testing.T) {
			role := fmt.Sprintf(`{"backend":%q,"provider":"profile","model":"model-fixture"}`, test.backend)
			cfg, err := config.Parse(fmt.Appendf(nil, `{
				"node_id": "roles-test",
				"state_dir": %q,
				"model_connections": {"profile": {
					"protocol": %q,
					"base_url": "https://provider.example/v1",
					"credential_env": "MODEL_TEST_KEY"
				}},
				"intake_agent": %s,
				"defaults": {"roles": {"lead":%s,"worker":%s,"reviewer":%s}},
				"repos": [{"repo": "owner/repo"}]
			}`, t.TempDir(), test.protocol, role, role, role, role))
			if err != nil {
				t.Fatal(err)
			}
			resolved := cfg.Repos[0].Roles
			for name, actual := range map[string]config.Role{
				"lead": resolved.Lead, "worker": resolved.Worker, "reviewer": resolved.Reviewer,
				"intake": {Backend: cfg.IntakeAgent.Backend, Provider: cfg.IntakeAgent.Provider, Model: cfg.IntakeAgent.Model},
			} {
				if actual.Backend != test.backend || actual.Provider != "profile" || actual.Model != "model-fixture" {
					t.Errorf("%s resolved to %+v", name, actual)
				}
			}
		})
	}
}
