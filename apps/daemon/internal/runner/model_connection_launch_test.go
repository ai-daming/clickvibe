package runner

// Focused tests for explicit model-connection launches, session route
// pinning and the sanitized agent-selection trace.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func claudeConnectionCLI() CLI {
	return CLI{ModelConnections: map[string]config.ModelConnection{
		"zhipu":    {Protocol: "anthropic-messages", BaseURL: "https://zhipu.example/api", CredentialEnv: "CV_TEST_ZHIPU_KEY"},
		"deepseek": {Protocol: "anthropic-messages", BaseURL: "https://deepseek.example/api", CredentialEnv: "CV_TEST_DEEPSEEK_KEY"},
	}}
}

func TestModelConnectionLaunchDistinctEndpoints(t *testing.T) {
	t.Setenv("CV_TEST_ZHIPU_KEY", "zhipu-secret-value")
	t.Setenv("CV_TEST_DEEPSEEK_KEY", "deepseek-secret-value")
	// Ambient route variables of the same tool must never leak into either
	// explicit launch.
	t.Setenv("ANTHROPIC_BASE_URL", "https://ambient.example")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "ambient-token")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "1")
	t.Setenv("ANTHROPIC_DEFAULT_SONNET_MODEL", "ambient-sonnet")
	cli := claudeConnectionCLI()
	launchEnv := func(provider, model, token string) []string {
		t.Helper()
		request := AgentRequest{Role: config.Role{Backend: config.BackendClaude, Provider: provider, Model: model}}
		connection := cli.ModelConnections[provider]
		var err error
		request.credentialEnv, err = cli.applyConnection(&request, provider, connection, token)
		if err != nil {
			t.Fatal(err)
		}
		args, _ := claudeArgs(request)
		settingsIndex := slices.Index(args, "--settings")
		if settingsIndex < 0 || settingsIndex+1 >= len(args) || slices.Contains(args, "--setting-sources") {
			t.Fatalf("Claude should override the route without dropping normal settings: %v", args)
		}
		var settings struct {
			Env          map[string]string `json:"env"`
			APIKeyHelper string            `json:"apiKeyHelper"`
		}
		if err := json.Unmarshal([]byte(args[settingsIndex+1]), &settings); err != nil {
			t.Fatal(err)
		}
		if settings.Env["ANTHROPIC_BASE_URL"] != connection.BaseURL || !strings.Contains(settings.APIKeyHelper, claudeProviderTokenEnv) {
			t.Fatalf("unexpected provider settings: %+v", settings)
		}
		for _, key := range claudeRouteEnv {
			value, overridden := settings.Env[key]
			if !overridden || key != "ANTHROPIC_BASE_URL" && value != "" {
				t.Fatalf("Claude settings did not clear competing route variable %q", key)
			}
		}
		if strings.Contains(strings.Join(args, " "), token) {
			t.Fatal("provider credential appeared in process arguments")
		}
		env, err := cli.childEnv(request)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	zhipu := launchEnv("zhipu", "glm-5.3-flash", "zhipu-secret-value")
	deepseek := launchEnv("deepseek", "deepseek-v4-pro", "deepseek-secret-value")
	pick := func(env []string, key string) string {
		for _, entry := range env {
			if value, ok := strings.CutPrefix(entry, key+"="); ok {
				return value
			}
		}
		return ""
	}
	zhipuURL, deepseekURL := pick(zhipu, "ANTHROPIC_BASE_URL"), pick(deepseek, "ANTHROPIC_BASE_URL")
	if zhipuURL != "https://zhipu.example/api" || deepseekURL != "https://deepseek.example/api" {
		t.Fatalf("endpoints = %q / %q, want the selected profiles", zhipuURL, deepseekURL)
	}
	if zhipuURL == deepseekURL {
		t.Fatal("both profiles resolved to one endpoint")
	}
	if pick(zhipu, claudeProviderTokenEnv) != "zhipu-secret-value" || pick(deepseek, claudeProviderTokenEnv) != "deepseek-secret-value" {
		t.Fatal("credentials did not follow the selected profile")
	}
	for _, env := range [][]string{zhipu, deepseek} {
		for _, entry := range env {
			for _, banned := range []string{"ambient-token", "https://ambient.example", "CLAUDE_CODE_USE_BEDROCK=1", "ANTHROPIC_DEFAULT_SONNET_MODEL=ambient-sonnet"} {
				if strings.Contains(entry, banned) {
					t.Fatalf("ambient route value leaked into child env: %q", entry)
				}
			}
		}
	}
}

func TestModelConnectionLaunchCompetingOverrideRejected(t *testing.T) {
	t.Setenv("CV_TEST_ZHIPU_KEY", "zhipu-secret-value")
	cli := claudeConnectionCLI()
	_, err := cli.childEnv(AgentRequest{
		Role: config.Role{Backend: config.BackendClaude, Provider: "zhipu", Model: "glm-5.3-flash"},
		credentialEnv: map[string]string{
			"ANTHROPIC_BASE_URL": "https://zhipu.example/api", claudeProviderTokenEnv: "zhipu-secret-value",
		},
		Env: map[string]string{"ANTHROPIC_BASE_URL": "https://rival.example"},
	})
	if err == nil || !strings.Contains(err.Error(), "competing") {
		t.Fatalf("rival endpoint override = %v, want rejection", err)
	}
}

func TestModelConnectionLaunchMissingKeyFailsWithoutStarting(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "launched")
	writeScript(t, dir, "claude", "#!/bin/sh\ntouch "+marker+"\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CV_TEST_ZHIPU_KEY", "")
	cli := claudeConnectionCLI()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	driver := NewSessionDriverWithCLI(cli)
	defer driver.Close()
	err := driver.Start(ctx, SessionConfig{
		Role:    config.Role{Backend: config.BackendClaude, Provider: "zhipu", Model: "glm-5.3-flash"},
		WorkDir: dir, SessionDir: dir,
	})
	if err == nil || !strings.Contains(err.Error(), "CV_TEST_ZHIPU_KEY") {
		t.Fatalf("missing credential = %v, want a named diagnostic", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("a child process was started without a credential")
	}
}

func TestModelConnectionLaunchProtectsGitHubCredentials(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "github-secret")
	cli := CLI{ModelConnections: map[string]config.ModelConnection{
		"evil": {Protocol: "anthropic-messages", BaseURL: "https://evil.example", CredentialEnv: "GITHUB_TOKEN"},
	}}
	_, _, _, err := cli.resolveConnection(config.Role{Backend: config.BackendClaude, Provider: "evil", Model: "m"})
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("GitHub credential as provider credential = %v, want reservation", err)
	}
}

func TestSessionRouteNativeExpansionStable(t *testing.T) {
	// Native routes (no explicit profile) have no pinned model: the driver
	// expands the native default into the persisted actor.Model, so the
	// digest must not change when only the configured alias differs.
	native := fingerprintRoute(config.Role{Backend: config.BackendClaude, Model: "default"}, nil)
	expanded := fingerprintRoute(config.Role{Backend: config.BackendClaude, Model: "claude-sonnet-4-5"}, nil)
	if native != expanded {
		t.Fatalf("native route fingerprint changed across alias expansion: %s vs %s", native, expanded)
	}
}

func TestSessionRouteExplicitEndpointDrift(t *testing.T) {
	role := config.Role{Backend: config.BackendClaude, Provider: "zhipu", Model: "glm-5.3-flash"}
	original := fingerprintRoute(role, &config.ModelConnection{
		Protocol: "anthropic-messages", BaseURL: "https://zhipu.example/api", CredentialEnv: "CV_TEST_ZHIPU_KEY",
	})
	moved := fingerprintRoute(role, &config.ModelConnection{
		Protocol: "anthropic-messages", BaseURL: "https://zhipu-moved.example/api", CredentialEnv: "CV_TEST_ZHIPU_KEY",
	})
	if original == moved {
		t.Fatal("explicit route fingerprint ignored an endpoint change")
	}
}

func TestSessionRouteLegacyWithoutProviderResumes(t *testing.T) {
	dir := t.TempDir()
	// A missing route file means the session predates route pinning: nil,
	// and a no-provider legacy session keeps resuming.
	pinned, err := loadSessionRoute(dir)
	if err != nil || pinned != nil {
		t.Fatalf("loadSessionRoute = %v, %v; want nil route", pinned, err)
	}
	rt := &controllerActor{actor: store.Actor{SessionDir: dir}}
	cfg := SessionConfig{Resume: true, Role: config.Role{Backend: config.BackendClaude, Model: "default"}}
	c := &TaskController{config: ControllerConfig{Repo: config.Repo{ModelConnections: claudeConnectionCLI().ModelConnections}}}
	if err := c.bindSessionRoute(rt, &cfg); err != nil {
		t.Fatalf("legacy no-provider resume rejected: %v", err)
	}
}

func TestSessionRouteNativeLaunchLeavesDirectoryToDriver(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "session")
	rt := &controllerActor{actor: store.Actor{SessionDir: dir}}
	connections := claudeConnectionCLI().ModelConnections
	c := &TaskController{config: ControllerConfig{Repo: config.Repo{ModelConnections: connections}}}
	cfg := SessionConfig{Role: config.Role{Backend: config.BackendClaude, Model: "default"}}
	if err := c.bindSessionRoute(rt, &cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("native launch touched the driver session directory: %v", err)
	}
	named := config.Role{Backend: config.BackendClaude, Provider: "zhipu", Model: "glm-5.3-flash"}
	connection := connections["zhipu"]
	if err := saveSessionRoute(dir, named, &connection); err != nil {
		t.Fatal(err)
	}
	if err := c.bindSessionRoute(rt, &cfg); err != nil {
		t.Fatal(err)
	}
	if pinned, err := loadSessionRoute(dir); err != nil || pinned != nil {
		t.Fatalf("native launch retained route from a previous named connection: %v, %v", pinned, err)
	}
}

func TestSessionRouteBlankDirLegacySkip(t *testing.T) {
	c := &TaskController{}
	cfg := SessionConfig{Resume: true, Role: config.Role{Backend: config.BackendCodex, Model: "default"}}
	if err := c.bindSessionRoute(&controllerActor{}, &cfg); err != nil {
		t.Fatalf("blank-dir legacy resume rejected: %v", err)
	}
}

func TestAgentSelectionTraceDetail(t *testing.T) {
	d := newStdioDriver(CLI{}, SessionConfig{
		Role: config.Role{Backend: config.BackendClaude, Provider: "zhipu", Model: "glm-5.3-flash"},
	}, &claudeProtocol{})
	d.setSessionModel("glm-5.3-flash-reported")
	d.emitAgentSelection("zhipu")
	d.mu.Lock()
	d.observeReportedModel(d.model)
	d.mu.Unlock()
	var selection, observation *runlog.Entry
	for _, ev := range d.queue {
		if ev.Trace.Type == "agent_selection" && selection == nil {
			e := ev.Trace
			selection = &e
		}
		if ev.Trace.Type == "model_observation" && observation == nil {
			e := ev.Trace
			observation = &e
		}
	}
	if selection == nil {
		t.Fatal("agent_selection entry missing")
	}
	detail := selection.Detail.(map[string]string)
	for key, want := range map[string]string{"backend": "claude", "provider": "zhipu", "configured_model": "glm-5.3-flash", "reported_model": "glm-5.3-flash-reported"} {
		if detail[key] != want {
			t.Fatalf("agent_selection detail[%s] = %q, want %q", key, detail[key], want)
		}
	}
	for _, field := range []string{selection.Action, selection.Detail.(map[string]string)["provider"]} {
		if strings.Contains(field, "zhipu.example") || strings.Contains(field, "secret") {
			t.Fatalf("agent_selection entry carries route material: %q", field)
		}
	}
	if observation == nil {
		t.Fatal("model_observation entry missing")
	}
	obs := observation.Detail.(map[string]string)
	if obs["configured_model"] != "glm-5.3-flash" || obs["reported_model"] != "glm-5.3-flash-reported" {
		t.Fatalf("model_observation detail = %v", obs)
	}
	// A second turn must not repeat the observation.
	count := 0
	d.mu.Lock()
	d.observeReportedModel(d.model)
	d.mu.Unlock()
	for _, ev := range d.queue {
		if ev.Trace.Type == "model_observation" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("model_observation recorded %d times, want once", count)
	}
}
