package main

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func intPtr(value int) *int { return &value }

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
				"intake_agent": {"backend":"pi","provider":"retired","model":"obsolete"},
				"defaults": {"roles": {"lead":%s,"worker":%s,"reviewer":%s}},
				"repos": [{"repo": "owner/repo"}]
			}`, t.TempDir(), test.protocol, role, role, role))
			if err != nil {
				t.Fatal(err)
			}
			resolved := cfg.Repos[0].Roles
			for name, actual := range map[string]config.Role{
				"lead": resolved.Lead, "worker": resolved.Worker, "reviewer": resolved.Reviewer,
			} {
				if actual.Backend != test.backend || actual.Provider != "profile" || actual.Model != "model-fixture" {
					t.Errorf("%s resolved to %+v", name, actual)
				}
			}
		})
	}
}

func TestDiscussionLeadTimeoutOptionsUseLeadRole(t *testing.T) {
	for _, test := range []struct {
		name, role, legacy             string
		wantTimeout, wantFetchInterval time.Duration
	}{
		{
			name:              "defaults",
			role:              `{"backend":"pi","model":"model-fixture"}`,
			legacy:            `{}`,
			wantTimeout:       0,
			wantFetchInterval: 0,
		},
		{
			name:              "explicit zero",
			role:              `{"backend":"pi","model":"model-fixture","timeout_seconds":0,"fetch_min_interval_seconds":0}`,
			legacy:            `{"timeout_seconds":111,"fetch_min_interval_seconds":22}`,
			wantTimeout:       0,
			wantFetchInterval: 0,
		},
		{
			name:              "new timeout with legacy fetch interval",
			role:              `{"backend":"pi","model":"model-fixture","timeout_seconds":900}`,
			legacy:            `{"timeout_seconds":111,"fetch_min_interval_seconds":22}`,
			wantTimeout:       15 * time.Minute,
			wantFetchInterval: 22 * time.Second,
		},
		{
			name:              "configured",
			role:              `{"backend":"pi","model":"model-fixture","timeout_seconds":900,"fetch_min_interval_seconds":45}`,
			legacy:            `{}`,
			wantTimeout:       15 * time.Minute,
			wantFetchInterval: 45 * time.Second,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := config.Parse(fmt.Appendf(nil, `{
				"node_id":"lead-timeouts",
				"state_dir":%q,
				"intake_agent":%s,
				"defaults":{"roles":{"lead":%s}},
				"repos":[{"repo":"owner/repo"}]
			}`, t.TempDir(), test.legacy, test.role))
			if err != nil {
				t.Fatal(err)
			}
			opts := newDiscussionLeadOptions(cfg, cfg.Repos[0].Roles.Lead)
			if opts.Timeout != test.wantTimeout || opts.FetchMinInterval != test.wantFetchInterval {
				t.Fatalf("lead timeouts = (%v, %v), want (%v, %v)", opts.Timeout, opts.FetchMinInterval, test.wantTimeout, test.wantFetchInterval)
			}
		})
	}
}

func TestLeadResolverRefreshesAdaptersOnLeadTimeoutChanges(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir(), ModelConnections: map[string]config.ModelConnection{}}
	resolve := newLeadResolver(cfg)
	mustResolve := func(repo config.Repo) intakeagent.Agent {
		t.Helper()
		agent, _, _, _, err := resolve(repo)
		if err != nil {
			t.Fatal(err)
		}
		return agent
	}
	repo := config.Repo{
		Repo:  "example/a",
		Roles: config.Roles{Lead: config.Role{Backend: config.BackendPi, Model: "model-fixture"}},
	}
	reused := mustResolve(repo)

	sameDefault := repo
	sameDefault.Roles.Lead.TimeoutSeconds = intPtr(0)
	sameDefault.Roles.Lead.FetchMinIntervalSeconds = intPtr(0)
	if got := mustResolve(sameDefault); got != reused {
		t.Fatal("nil and explicit zero timeouts did not reuse the cached adapter")
	}

	configuredTimeout := repo
	configuredTimeout.Roles.Lead.TimeoutSeconds = intPtr(120)
	withTimeout := mustResolve(configuredTimeout)
	if withTimeout == reused {
		t.Fatal("timeout change did not rebuild the adapter")
	}
	sameTimeout := configuredTimeout
	sameTimeout.Roles.Lead.TimeoutSeconds = intPtr(120)
	if got := mustResolve(sameTimeout); got != withTimeout {
		t.Fatal("equal timeout with a different pointer did not reuse the cached adapter")
	}

	configuredFetch := configuredTimeout
	configuredFetch.Roles.Lead.FetchMinIntervalSeconds = intPtr(45)
	withFetch := mustResolve(configuredFetch)
	if withFetch == withTimeout {
		t.Fatal("fetch interval change did not rebuild the adapter")
	}
	sameFetch := configuredFetch
	sameFetch.Roles.Lead.FetchMinIntervalSeconds = intPtr(45)
	if got := mustResolve(sameFetch); got != withFetch {
		t.Fatal("equal fetch interval with a different pointer did not reuse the cached adapter")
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
