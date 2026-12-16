package main

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func TestDiscussionLeadSelectsConfiguredBackend(t *testing.T) {
	for _, test := range []struct {
		backend string
		want    intakeagent.Agent
	}{
		{config.BackendPi, (*intakeagent.PiAgent)(nil)},
		{config.BackendCodex, (*intakeagent.CodexAgent)(nil)},
		{config.BackendClaude, (*intakeagent.ClaudeAgent)(nil)},
	} {
		t.Run(test.backend, func(t *testing.T) {
			data := fmt.Appendf(nil, `{
				"node_id": "intake-test",
				"state_dir": %q,
				"defaults": {"roles": {"lead":{"backend": %q}}},
				"repos": [{"repo": "owner/repo"}]
			}`, t.TempDir(), test.backend)
			cfg, err := config.Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			if got := newDiscussionLead(cfg, cfg.Repos[0].Roles.Lead); reflect.TypeOf(got) != reflect.TypeOf(test.want) {
				t.Fatalf("newDiscussionLead(%q) = %T, want %T", test.backend, got, test.want)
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
				"legacy config": {Backend: cfg.IntakeAgent.Backend, Provider: cfg.IntakeAgent.Provider, Model: cfg.IntakeAgent.Model},
			} {
				if actual.Backend != test.backend || actual.Provider != "profile" || actual.Model != "model-fixture" {
					t.Errorf("%s resolved to %+v", name, actual)
				}
			}
		})
	}
}

func TestLeadResolverUsesRepositoryRoute(t *testing.T) {
	cfg, err := config.Parse(fmt.Appendf(nil, `{
		"node_id":"lead-route","state_dir":%q,
		"intake_agent":{"backend":"pi","model":"obsolete"},
		"defaults":{"roles":{"lead":{"backend":"codex","model":"default"}}},
		"repos":[{"repo":"example/a"},{"repo":"example/b","roles":{"lead":{"backend":"claude","model":"chosen"}}}]
	}`, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	resolve := newLeadResolver(cfg)
	for i, want := range []intakeagent.Agent{(*intakeagent.CodexAgent)(nil), (*intakeagent.ClaudeAgent)(nil)} {
		repo := cfg.Repos[i]
		role := repo.Roles.Lead
		got, backend, provider, model, err := resolve(repo)
		if err != nil || reflect.TypeOf(got) != reflect.TypeOf(want) || backend != role.Backend || provider != role.Provider || model != role.Model {
			t.Fatalf("%s got %T %s %s %s %v", repo.Repo, got, backend, provider, model, err)
		}
		reused, _, _, _, err := resolve(repo)
		if err != nil || reused != got {
			t.Fatalf("repository adapter was not reused: %v", err)
		}
		repo.Roles.Lead.Model = "changed"
		changed, _, _, _, err := resolve(repo)
		if err != nil || changed == got {
			t.Fatalf("reloaded role retained the old model: %v", err)
		}
		repo.Roles.Lead.Provider = "missing"
		if a, _, _, _, err := resolve(repo); err == nil || a != nil {
			t.Fatal("silently fell back on missing connection")
		}
	}
}
