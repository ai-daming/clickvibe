package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRepoRequireSpecOptIn(t *testing.T) {
	parsed, err := Parse([]byte(`{"node_id":"n","state_dir":"state","repos":[{"repo":"team/old"},{"repo":"team/pilot","require_spec":true}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Repos[0].RequireSpec || !parsed.Repos[1].RequireSpec {
		t.Fatal("require_spec must be opt-in per repository")
	}
}

func TestRepoMaxActiveTasksConfiguration(t *testing.T) {
	cfg, err := Parse([]byte(`{"node_id":"n","state_dir":"state","repos":[
		{"repo":"acme/omitted"},{"repo":"acme/zero","max_active_tasks":0},
		{"repo":"acme/positive","max_active_tasks":2}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"", "", "2"} {
		data, err := json.Marshal(cfg.Repos[i])
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(data, &doc); err != nil || string(doc["max_active_tasks"]) != want {
			t.Fatalf("repo %d effective JSON = %s, err = %v; want max_active_tasks %q", i, data, err, want)
		}
	}

	for _, input := range []string{"-1", "1.0", "1e0", "null", "false", "[]", "{}", strings.Repeat("9", 80), `"untrusted"`} {
		file := fmt.Sprintf(`{"node_id":"n","state_dir":"state","repos":[{"repo":"acme/test","max_active_tasks":%s}]}`, input)
		if _, err := Parse([]byte(file)); !errors.Is(err, ErrInvalidMaxActiveTasks) {
			t.Errorf("Parse cap %s returned %v", input, err)
		}
		base := cfg.Repos[2]
		repo, supplied, err := base.WithOverrideFields([]byte(`{"max_active_tasks":` + input + `}`))
		if !errors.Is(err, ErrInvalidMaxActiveTasks) || supplied.MaxActiveTasks != nil || repo.MaxActiveTasks != 2 {
			t.Errorf("WithOverride cap %s returned cap %d, supplied %v, err %v", input, repo.MaxActiveTasks, supplied, err)
		}
	}
}

func configJSONWithProxy(proxy string) []byte {
	return []byte(strings.Replace(baseConfigJSON(), `"node_id":`, `"proxy":`+proxy+`,"node_id":`, 1))
}

func TestParseProxy(t *testing.T) {
	for _, tc := range []struct {
		name, raw, wantURL string
		wantNoProxy        []string
	}{
		{name: "shorthand", raw: `"http://127.0.0.1:7890"`, wantURL: "http://127.0.0.1:7890"},
		{name: "object", raw: `{"url":"socks5h://127.0.0.1:1080","no_proxy":[".corp.local"]}`,
			wantURL: "socks5h://127.0.0.1:1080", wantNoProxy: []string{".corp.local"}},
		{name: "scheme case", raw: `"HtTpS://user:secret@proxy.example:8443"`, wantURL: "https://user:secret@proxy.example:8443"},
		{name: "socks5", raw: `"socks5://[::1]:1080"`, wantURL: "socks5://[::1]:1080"},
		{name: "omitted"},
		{name: "null", raw: "null"},
		{name: "empty string", raw: `""`},
		{name: "empty object", raw: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(baseConfigJSON())
			if tc.raw != "" {
				data = configJSONWithProxy(tc.raw)
			}
			cfg, err := Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			enabled := tc.wantURL != ""
			if cfg.Proxy.Enabled() != enabled || cfg.Proxy.URL != tc.wantURL || !slices.Equal(cfg.Proxy.NoProxy, tc.wantNoProxy) {
				t.Fatal("parsed proxy did not match the configuration")
			}
			if !enabled {
				base := []string{"HTTP_PROXY=http://ambient.example", "no_proxy=.ambient.example"}
				got := cfg.Proxy.ApplyEnv(base)
				if !slices.Equal(got, base) || &got[0] != &base[0] {
					t.Fatalf("disabled proxy changed the environment: %v", got)
				}
			}
			out, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(out), `"proxy"`) || strings.Contains(string(out), "user:secret") {
				t.Fatal("proxy configuration was serialized")
			}
		})
	}
}

func TestParseProxyRejectsInvalidValuesWithoutCredentials(t *testing.T) {
	for _, tc := range []struct{ name, raw, reason string }{
		{"scheme", `"ftp://user:secret@host:21"`, "scheme"},
		{"missing host", `"http://"`, "host"},
		{"empty hostname", `"http://user:secret@:80"`, "host"},
		{"unknown field", `{"url":"http://user:secret@host","http://user:secret@host":true}`, "unknown field"},
		{"missing url", `{"no_proxy":[".corp.local"]}`, "requires a url"},
		{"newline", `"http://user:secret@host\n"`, "control characters"},
		{"invalid url", `"http://user:secret@host:bad-port"`, "invalid"},
		{"wrong field type", `{"url":["http://user:secret@host"]}`, "string url"},
		{"wrong proxy type", `["http://user:secret@host"]`, "string or object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(configJSONWithProxy(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected proxy error containing %q, got %v", tc.reason, err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatal("proxy credentials appeared in the validation error")
			}
		})
	}
}

func TestProxyApplyEnv(t *testing.T) {
	proxy := Proxy{URL: "https://proxy.example", NoProxy: []string{".corp.local", " localhost ", "", ".host.local", ".new.local, .other.local"}}
	base := []string{
		"PATH=/bin", "HTTP_PROXY=old", "http_proxy=old", "HTTPS_PROXY=old", "https_proxy=old",
		"ALL_PROXY=old", "all_proxy=old", "NO_PROXY=.host.local, localhost, , .corp.local",
		"no_proxy=::1, .lower.local,.host.local", "CUSTOM_PROXY=keep",
	}
	original := slices.Clone(base)
	const bypass = "127.0.0.1,localhost,::1,.host.local,.corp.local,.lower.local,.new.local,.other.local"
	want := []string{
		"PATH=/bin", "CUSTOM_PROXY=keep", "HTTP_PROXY=https://proxy.example", "http_proxy=https://proxy.example",
		"HTTPS_PROXY=https://proxy.example", "https_proxy=https://proxy.example",
		"ALL_PROXY=https://proxy.example", "all_proxy=https://proxy.example", "NO_PROXY=" + bypass, "no_proxy=" + bypass,
	}
	got := proxy.ApplyEnv(base)
	if !slices.Equal(got, want) || !slices.Equal(proxy.ApplyEnv(got), want) {
		t.Fatalf("proxy environment = %v, want %v after one or two applications", got, want)
	}
	if !slices.Equal(base, original) {
		t.Fatal("ApplyEnv mutated the base environment")
	}
}

func loginProxyJSON(lp string) []byte {
	return []byte(strings.Replace(baseConfigJSON(), `"listen":`, `"login_proxy":`+lp+`,"listen":`, 1))
}

func TestParseLoginProxy(t *testing.T) {
	for _, tc := range []struct {
		name, raw, wantSocket, wantProvider string
		wantNil                             bool
	}{
		{name: "caddy", raw: `{"socket":"/run/clickvibe/login.sock","provider":"caddy"}`,
			wantSocket: "/run/clickvibe/login.sock", wantProvider: LoginProxyCaddy},
		{name: "cloudflare", raw: `{"socket":"/var/run/clickvibe/login.sock","provider":"cloudflare"}`,
			wantSocket: "/var/run/clickvibe/login.sock", wantProvider: LoginProxyCloudflare},
		{name: "omitted", wantNil: true},
		{name: "null", raw: "null", wantNil: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(baseConfigJSON())
			if tc.raw != "" {
				data = loginProxyJSON(tc.raw)
			}
			cfg, err := Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantNil {
				if cfg.LoginProxy != nil {
					t.Fatalf("expected nil LoginProxy, got %+v", cfg.LoginProxy)
				}
			} else if cfg.LoginProxy == nil || cfg.LoginProxy.Socket != tc.wantSocket || cfg.LoginProxy.Provider != tc.wantProvider {
				t.Fatalf("parsed login proxy did not match: %+v", cfg.LoginProxy)
			}
			out, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(out), `"login_proxy"`) || strings.Contains(string(out), "login.sock") {
				t.Fatal("login_proxy configuration was serialized")
			}
		})
	}
}

func TestParseLoginProxyRejectsInvalid(t *testing.T) {
	for _, tc := range []struct{ name, raw, reason string }{
		{"string", `"caddy"`, "login_proxy"},
		{"array", `[]`, "login_proxy"},
		{"unknown field", `{"socket":"/run/login.sock","provider":"caddy","port":8080}`, "unknown field"},
		{"missing socket", `{"provider":"caddy"}`, "socket is required"},
		{"empty socket", `{"socket":"","provider":"caddy"}`, "socket is required"},
		{"missing provider", `{"socket":"/run/login.sock"}`, "provider"},
		{"relative socket", `{"socket":"run/clickvibe/login.sock","provider":"caddy"}`, "absolute"},
		{"surrounding whitespace", `{"socket":" /run/login.sock","provider":"caddy"}`, "surrounding whitespace"},
		{"nul byte", `{"socket":"/run/\u0000login.sock","provider":"caddy"}`, "control characters"},
		{"newline", `{"socket":"/run/login.sock\n","provider":"caddy"}`, "control characters"},
		{"root path", `{"socket":"/","provider":"caddy"}`, "clean path"},
		{"trailing slash", `{"socket":"/run/login.sock/","provider":"caddy"}`, "clean path"},
		{"double slash", `{"socket":"/run//login.sock","provider":"caddy"}`, "clean path"},
		{"dot component", `{"socket":"/run/./login.sock","provider":"caddy"}`, "clean path"},
		{"dotdot traversal", `{"socket":"/run/other/../login.sock","provider":"caddy"}`, "clean path"},
		{"unknown provider", `{"socket":"/run/login.sock","provider":"nginx"}`, "provider"},
		{"provider case", `{"socket":"/run/login.sock","provider":"Caddy"}`, "provider"},
		{"provider whitespace", `{"socket":"/run/login.sock","provider":"caddy "}`, "provider"},
		{"socket wrong type", `{"socket":7,"provider":"caddy"}`, "login_proxy"},
		{"provider wrong type", `{"socket":"/run/login.sock","provider":true}`, "login_proxy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(loginProxyJSON(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected login_proxy error containing %q, got %v", tc.reason, err)
			}
		})
	}
}

func TestValidateStartupValidatesLoginProxy(t *testing.T) {
	missing := Config{ControlToken: ""}
	if err := missing.ValidateStartup(); err == nil || !strings.Contains(err.Error(), ControlTokenEnv) {
		t.Fatalf("expected missing-token error, got %v", err)
	}
	valid := Config{ControlToken: "startup-token", LoginProxy: &LoginProxy{Socket: "/run/clickvibe/login.sock", Provider: LoginProxyCloudflare}}
	if err := valid.ValidateStartup(); err != nil {
		t.Fatalf("valid login proxy rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		lp     *LoginProxy
		reason string
	}{
		{"relative socket", &LoginProxy{Socket: "run/login.sock", Provider: LoginProxyCaddy}, "absolute"},
		{"nul socket", &LoginProxy{Socket: "/run/\x00sock", Provider: LoginProxyCaddy}, "control characters"},
		{"unclean socket", &LoginProxy{Socket: "/run//sock", Provider: LoginProxyCaddy}, "clean path"},
		{"empty socket", &LoginProxy{Socket: "", Provider: LoginProxyCaddy}, "socket is required"},
		{"unknown provider", &LoginProxy{Socket: "/run/sock", Provider: "traefik"}, "provider"},
		{"provider case", &LoginProxy{Socket: "/run/sock", Provider: "Cloudflare"}, "provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{ControlToken: "startup-token", LoginProxy: tc.lp}
			err := cfg.ValidateStartup()
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected error containing %q, got %v", tc.reason, err)
			}
		})
	}
}

func TestReloadCapacityIgnoresLoginProxy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	doc := loginProxyJSON(`{"socket":"/run/clickvibe/login.sock","provider":"caddy"}`)
	if err := os.WriteFile(path, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReloadCapacity(path)
	if err != nil || got != 4 {
		t.Fatalf("ReloadCapacity = %d, %v; want 4, nil", got, err)
	}
}

func baseConfigJSON() string {
	return `{
  "node_id": "test-node",
  "state_dir": "/tmp/clickvibe-state",
  "skills_dir": "/opt/clickvibe/skills",
  "max_concurrent_tasks": 4,
  "listen": "127.0.0.1:17857",
  "defaults": {
    "gh_config_dir": "/etc/clickvibe/gh-default",
    "base_branch": "main",
    "merge_policy": "manual",
    "required_label": "ready",
    "github_comment_feedback": true,
    "max_review_rounds": 3,
    "roles": {
      "lead": { "backend": "codex", "model": "lead-fixture" },
      "worker": { "backend": "pi", "model": "default" },
      "reviewer": { "backend": "codex", "model": "default" }
    }
  },
  "repos": [
    { "repo": "ai-daming/clickvibe", "base_branch": "v2" },
	  { "repo": "ai-daming/side-project", "merge_policy": "auto-if-green", "max_workers_per_task": 1, "required_label": "", "github_comment_feedback": false },
    { "repo": "company-org/private-app", "gh_config_dir": "/etc/clickvibe/gh-company", "enabled": true }
  ]
}`
}

func TestParseDefaultsAndOverrides(t *testing.T) {
	cfg, err := Parse([]byte(baseConfigJSON()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.NodeID != "test-node" || cfg.MaxConcurrentTasks != 4 || cfg.Listen != "127.0.0.1:17857" {
		t.Fatalf("top-level fields wrong: %+v", cfg)
	}
	if cfg.StateDir != "/tmp/clickvibe-state" || cfg.Database != filepath.Join(cfg.StateDir, "daemon.sqlite") ||
		cfg.WorkRoot != filepath.Join(cfg.StateDir, "worktrees") || cfg.LogRoot != filepath.Join(cfg.StateDir, "logs") {
		t.Fatalf("state paths were not derived from state_dir: %+v", cfg)
	}
	r, ok := cfg.FindRepo("ai-daming/clickvibe")
	if !ok {
		t.Fatal("expected to find clickvibe repo")
	}
	// inherited defaults
	if r.BaseBranch != "v2" {
		t.Errorf("override base_branch = %q", r.BaseBranch)
	}
	if r.GHConfigDir != "/etc/clickvibe/gh-default" {
		t.Errorf("gh_config_dir default not inherited: %q", r.GHConfigDir)
	}
	if r.MergePolicy != "manual" || r.RequiredLabel != "ready" || r.MaxReviewRounds != 3 {
		t.Errorf("defaults not inherited: %+v", r)
	}
	if !r.Enabled {
		t.Error("default enabled should be true")
	}
	if !r.GitHubCommentFeedback {
		t.Errorf("feedback override not inherited: %+v", r)
	}
	if len(r.AuthorizedResponders) != 0 {
		t.Errorf("authorized_responders should default to empty: %v", r.AuthorizedResponders)
	}
	if r.Roles.Worker.Backend != "pi" || r.Roles.Lead.Model != "lead-fixture" {
		t.Errorf("role defaults not inherited: %+v", r.Roles)
	}
	// per-repo override of ints and policy
	r2, _ := cfg.FindRepo("ai-daming/side-project")
	if r2.MergePolicy != "auto-if-green" || r2.MaxWorkersPerTask != 1 {
		t.Errorf("side-project overrides not applied: %+v", r2)
	}
	if r2.RequiredLabel != "" || r2.GitHubCommentFeedback {
		t.Errorf("explicit empty and false overrides lost: %+v", r2)
	}
	if r2.MaxReviewRounds != 3 {
		t.Errorf("max_review_rounds should inherit default: %d", r2.MaxReviewRounds)
	}

	// credential override per repo
	r3, _ := cfg.FindRepo("company-org/private-app")
	if r3.GHConfigDir != "/etc/clickvibe/gh-company" {
		t.Errorf("gh_config_dir override: %q", r3.GHConfigDir)
	}
}

func TestFindRepoCaseInsensitive(t *testing.T) {
	cfg, err := Parse([]byte(baseConfigJSON()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if _, ok := cfg.FindRepo("AI-DAMING/ClickVibe"); !ok {
		t.Error("FindRepo should be case-insensitive")
	}
	if _, ok := cfg.FindRepo("  ai-daming/clickvibe "); !ok {
		t.Error("FindRepo should trim whitespace")
	}
	if _, ok := cfg.FindRepo("nope/missing"); ok {
		t.Error("unexpected repo found")
	}
}

func TestDuplicateRepoCaseInsensitiveRejected(t *testing.T) {
	doc := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "repos":[{"repo":"a/b"},{"repo":"A/B"}]
    }`
	if _, err := Parse([]byte(doc)); err == nil {
		t.Fatal("expected duplicate repo rejection")
	}
}

func TestTokenFromEnvNeverSerialized(t *testing.T) {
	t.Setenv(ControlTokenEnv, "super-secret-value")
	cfg, err := Parse([]byte(baseConfigJSON()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.ControlToken != "super-secret-value" {
		t.Fatalf("token not resolved from env: %q", cfg.ControlToken)
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(out), "super-secret-value") {
		t.Fatal("token leaked into JSON serialization")
	}
	if strings.Contains(string(out), "token") && strings.Contains(string(out), "secret") {
		t.Fatal("token fields leaked")
	}
	for _, field := range []string{"database", "work_root", "log_root"} {
		if strings.Contains(string(out), fmt.Sprintf("%q:", field)) {
			t.Errorf("derived path %s was serialized", field)
		}
	}
}

func TestControlDefaultsAndStartupToken(t *testing.T) {
	t.Setenv("CLICKVIBE_DAEMON_TOKEN", "")
	doc := `{"node_id":"n","state_dir":"/state","skills_dir":"/s"}`
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("offline config load: %v", err)
	}
	if cfg.Listen != DefaultListen {
		t.Fatalf("unexpected listen address: %q", cfg.Listen)
	}
	if err := cfg.ValidateStartup(); err == nil || !strings.Contains(err.Error(), ControlTokenEnv) {
		t.Fatalf("expected an actionable missing-token error, got %v", err)
	}
	t.Setenv(ControlTokenEnv, "temporary-token")
	cfg, err = Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateStartup(); err != nil {
		t.Fatalf("startup validation: %v", err)
	}
}

func TestListenAddress(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "127.0.0.1:65536", "localhost", "localhost:api", "::1:7857"} {
		doc := fmt.Sprintf(`{"node_id":"n","state_dir":"/state","skills_dir":"/s","listen":%q}`, address)
		if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), "listen") {
			t.Errorf("invalid listen address %q: %v", address, err)
		}
	}
	const ipv6 = `{"node_id":"n","state_dir":"/state","skills_dir":"/s","listen":"[::1]:7857"}`
	if cfg, err := Parse([]byte(ipv6)); err != nil || cfg.Listen != "[::1]:7857" {
		t.Fatalf("IPv6 listen: %q, %v", cfg.Listen, err)
	}
}

func TestMalformedRepositoryRejected(t *testing.T) {
	for _, id := range []string{"a/b/c", "a/", "/b", "a/..", "../b", "-a/b", "a/b?x", "a/ b"} {
		t.Run(id, func(t *testing.T) {
			doc := fmt.Sprintf(`{"node_id":"n","state_dir":"/state","skills_dir":"/s","repos":[{"repo":%q}]}`, id)
			if _, err := Parse([]byte(doc)); err == nil {
				t.Fatal("invalid repo accepted")
			}
		})
	}
}

func TestZeroVsUnsetInts(t *testing.T) {
	for _, capacity := range []int{0, -1} {
		doc := fmt.Sprintf(`{"node_id":"n","state_dir":"/state","skills_dir":"/s","max_concurrent_tasks":%d}`, capacity)
		if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), "max_concurrent_tasks") {
			t.Errorf("invalid global capacity %d: %v", capacity, err)
		}
	}
}

func TestEnabledFalseOverride(t *testing.T) {
	doc := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "defaults":{"enabled":true},
      "repos":[{"repo":"a/b","enabled":false}]
    }`
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	r, ok := cfg.FindRepo("a/b")
	if !ok || r.Enabled {
		t.Fatalf("enabled=false override lost: %+v", r)
	}
}

func TestDefaultsCompletelyAbsent(t *testing.T) {
	doc := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "repos":[{"repo":"a/b"}]
    }`
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse without defaults: %v", err)
	}
	r, _ := cfg.FindRepo("a/b")
	if r.BaseBranch != "main" || r.MergePolicy != "manual" || !r.Enabled {
		t.Errorf("built-in defaults missing: %+v", r)
	}
	if cfg.MaxConcurrentTasks != 3 || r.GitHubCommentFeedback {
		t.Errorf("unexpected concurrency or feedback defaults: %+v %+v", cfg, r)
	}
	if r.Roles.Worker.Backend != BackendPi {
		t.Errorf("built-in worker backend: %q", r.Roles.Worker.Backend)
	}
	if r.Roles.Worker.Model != "zai/glm-5.3-flash" {
		t.Errorf("built-in worker model: %q", r.Roles.Worker.Model)
	}
}

func TestRetiredConfigFieldsAreRejected(t *testing.T) {
	const root = `{"node_id":"n","state_dir":"/state","skills_dir":"/s",`
	for _, field := range []string{
		`"control_api":{"enabled":false}`, `"log_retention_days":30`, `"poll_interval_seconds":60`,
		`"event_retention":10000`, `"defaults":{"admission":{"mode":"label","required_label":"ready"}}`,
		`"repos":[{"repo":"a/b","max_concurrency_per_repo":1}]`,
		`"repos":[{"repo":"a/b","max_task_duration_hours":8}]`,
	} {
		if _, err := Parse([]byte(root + field + "}")); err == nil {
			t.Errorf("accepted retired config field %s", field)
		}
	}
}

func TestInvalidBackendRejected(t *testing.T) {
	doc := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "repos":[{"repo":"a/b","roles":{"worker":{"backend":"gpt4cli","model":"x"}}}]
    }`
	if _, err := Parse([]byte(doc)); err == nil {
		t.Fatal("invalid backend accepted")
	}
}

func TestRoleSandboxInheritOverrideAndRejectInvalid(t *testing.T) {
	doc := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "defaults":{"roles":{"lead":{"sandbox":"danger-full-access"},"reviewer":{"sandbox":"danger-full-access"}}},
      "repos":[{"repo":"a/b","roles":{"reviewer":{"sandbox":"read-only"}}}]
    }`
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	r, _ := cfg.FindRepo("a/b")
	if r.Roles.Lead.Sandbox != SandboxDangerFullAccess {
		t.Fatalf("lead sandbox = %q, want %q", r.Roles.Lead.Sandbox, SandboxDangerFullAccess)
	}
	if r.Roles.Reviewer.Sandbox != SandboxReadOnly {
		t.Fatalf("reviewer sandbox = %q, want %q", r.Roles.Reviewer.Sandbox, SandboxReadOnly)
	}
	if r.Roles.Worker.Sandbox != "" {
		t.Fatalf("worker sandbox = %q, want empty", r.Roles.Worker.Sandbox)
	}

	invalid := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "repos":[{"repo":"a/b","roles":{"lead":{"sandbox":"unrestricted"}}}]
    }`
	if _, err := Parse([]byte(invalid)); err == nil {
		t.Fatal("invalid sandbox accepted")
	}
}

func TestWithOverrideSparseOverlay(t *testing.T) {
	doc := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "defaults":{"gh_config_dir":"/etc/clickvibe/gh-default","merge_policy":"manual","required_label":"ready","max_review_rounds":3,"github_comment_feedback":true},
      "repos":[{"repo":"a/b","gh_config_dir":"/etc/clickvibe/gh-company","base_branch":"main"}]
    }`
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	r, _ := cfg.FindRepo("a/b")

	overlay := []byte(`{"merge_policy":"auto-if-green","max_workers_per_task":1}`)
	updated, err := r.WithOverride(overlay)
	if err != nil {
		t.Fatalf("WithOverride: %v", err)
	}
	if updated.MergePolicy != "auto-if-green" || updated.MaxWorkersPerTask != 1 {
		t.Errorf("overlay not applied: %+v", updated)
	}
	// credential preserved
	if updated.GHConfigDir != "/etc/clickvibe/gh-company" {
		t.Errorf("gh_config_dir not preserved: %q", updated.GHConfigDir)
	}
	// untouched members preserved
	if updated.BaseBranch != "main" || updated.MaxReviewRounds != 3 {
		t.Errorf("untouched members lost: %+v", updated)
	}
	// identity immutable
	if updated.Repo != "a/b" {
		t.Errorf("repo identity changed: %q", updated.Repo)
	}
	// original untouched
	if r.MergePolicy != "manual" || r.RequiredLabel != "ready" {
		t.Error("WithOverride mutated receiver")
	}

	// role backend overlay
	upd2, err := r.WithOverride([]byte(`{"roles":{"worker":{"backend":"claude","model":"opus"}}}`))
	if err != nil {
		t.Fatalf("WithOverride roles: %v", err)
	}
	if upd2.Roles.Worker.Backend != "claude" || upd2.Roles.Worker.Model != "opus" {
		t.Errorf("role overlay wrong: %+v", upd2.Roles.Worker)
	}
	if upd2.Roles.Reviewer.Backend != "codex" {
		t.Error("reviewer role should be untouched")
	}

	for _, payload := range []string{
		`{"repo":"other/repo"}`, `{"gh_config_dir":"/other"}`,
		`{"authorized_responders":["nobody"]}`, `{"max_review_rounds":6}`, `null`, `[]`,
		`{"max_ci_repair_rounds":0}`,
		`{"roles":{"worker":{"backend":"unknown"}}}`, `{"admission":{"mode":"label"}}`, `{"max_task_duration_hours":1}`, `{"max_concurrency_per_repo":1}`, `{"merge_policy":"unknown"}`,
	} {
		if _, err := r.WithOverride([]byte(payload)); err == nil {
			t.Errorf("unexpectedly accepted %s", payload)
		}
	}

	disabled, err := r.WithOverride([]byte(`{"enabled":false,"github_comment_feedback":false,"required_label":""}`))
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Enabled || disabled.GitHubCommentFeedback || disabled.RequiredLabel != "" {
		t.Fatalf("lost explicit false or empty label: %+v", disabled)
	}
}

func TestWithOverrideBaseBranch(t *testing.T) {
	cfg, err := Parse([]byte(`{"node_id":"n","state_dir":"state","repos":[{"repo":"acme/test"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	base := cfg.Repos[0]
	for _, branch := range []string{"main", "release/2026.12", "功能/版本", "release/@next"} {
		payload := fmt.Appendf(nil, `{"base_branch":%q}`, branch)
		got, supplied, err := base.WithOverrideFields(payload)
		if err != nil || got.BaseBranch != branch || supplied.BaseBranch != branch {
			t.Errorf("branch %q: got %q, supplied %q, err = %v", branch, got.BaseBranch, supplied.BaseBranch, err)
		}
	}
	for _, payload := range []string{
		`null`, `true`, `""`, `" HEAD"`, `"HEAD"`, `"-leading"`, `"refs/heads/main"`,
		`"release//next"`, `"release/.next"`, `"release.lock/next"`, `"release/next."`,
		`"release/..next"`, `"release/@{next}"`, `"release/*"`, `"release\tnext"`,
	} {
		got, supplied, err := base.WithOverrideFields([]byte(`{"base_branch":` + payload + `}`))
		const diagnostic = "config: repo override base_branch must be a nonempty short Git branch name"
		if err == nil || err.Error() != diagnostic || got.BaseBranch != base.BaseBranch || supplied.BaseBranch != "" {
			t.Errorf("branch %s: got %q, supplied %q, err = %v", payload, got.BaseBranch, supplied.BaseBranch, err)
		}
	}
}

func TestWithOverrideEmpty(t *testing.T) {
	var r Repo
	r.Repo = "a/b"
	out, err := r.WithOverride(nil)
	if err != nil || out.Repo != "a/b" {
		t.Fatalf("empty override: %v %+v", err, out)
	}
}

func TestMaxConsecutiveDesignTripsDefaultsAndOverrides(t *testing.T) {
	// Omitted everywhere: the early-escalation default is 2.
	omitted := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "repos":[{"repo":"a/b"}]
    }`
	cfg, err := Parse([]byte(omitted))
	if err != nil {
		t.Fatalf("Parse omitted: %v", err)
	}
	r, _ := cfg.FindRepo("a/b")
	if r.MaxConsecutiveDesignTrips != 2 {
		t.Fatalf("default max_consecutive_design_trips = %d, want 2", r.MaxConsecutiveDesignTrips)
	}

	// Defaults block and per-repo overrides both apply; explicit 0 is valid and
	// disables early escalation.
	explicit := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "defaults":{"max_consecutive_design_trips":5},
      "repos":[{"repo":"a/b","max_consecutive_design_trips":0},{"repo":"c/d"}]
    }`
	cfg, err = Parse([]byte(explicit))
	if err != nil {
		t.Fatalf("Parse explicit: %v", err)
	}
	if r, _ = cfg.FindRepo("a/b"); r.MaxConsecutiveDesignTrips != 0 {
		t.Fatalf("per-repo max_consecutive_design_trips = %d, want 0", r.MaxConsecutiveDesignTrips)
	}
	if r, _ = cfg.FindRepo("c/d"); r.MaxConsecutiveDesignTrips != 5 {
		t.Fatalf("defaulted max_consecutive_design_trips = %d, want 5", r.MaxConsecutiveDesignTrips)
	}

	// Negative values are rejected in every lookup path, including a negative
	// default that no resolved repo ever inherits (all repos override it, or
	// there are no repositories at all).
	for _, doc := range []string{
		`{"node_id":"n","state_dir":"/state","skills_dir":"/s","defaults":{"max_consecutive_design_trips":-1},"repos":[{"repo":"a/b"}]}`,
		`{"node_id":"n","state_dir":"/state","skills_dir":"/s","repos":[{"repo":"a/b","max_consecutive_design_trips":-3}]}`,
		`{"node_id":"n","state_dir":"/state","skills_dir":"/s","defaults":{"max_consecutive_design_trips":-1},"repos":[{"repo":"a/b","max_consecutive_design_trips":1}]}`,
		`{"node_id":"n","state_dir":"/state","skills_dir":"/s","defaults":{"max_consecutive_design_trips":-1}}`,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("negative max_consecutive_design_trips accepted: %s", doc)
		}
	}

	// Runtime (hot) overrides apply sparsely and validate like startup config.
	overlay, err := r.WithOverride([]byte(`{"max_consecutive_design_trips":1}`))
	if err != nil {
		t.Fatalf("WithOverride: %v", err)
	}
	if overlay.MaxConsecutiveDesignTrips != 1 || overlay.BaseBranch != r.BaseBranch {
		t.Fatalf("hot override not applied sparsely: %+v", overlay)
	}
	disabled, err := r.WithOverride([]byte(`{"max_consecutive_design_trips":0}`))
	if err != nil || disabled.MaxConsecutiveDesignTrips != 0 {
		t.Fatalf("explicit zero hot override: %+v, %v", disabled, err)
	}
	if _, err := r.WithOverride([]byte(`{"max_consecutive_design_trips":-1}`)); err == nil {
		t.Fatal("negative max_consecutive_design_trips hot override accepted")
	}
}

func TestMaxCIRepairRoundsDefaultsAndOverrides(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		want     int
	}{
		{"omitted", `"repos":[{"repo":"a/b"}]`, 3},
		{"inherited", `"defaults":{"max_ci_repair_rounds":5},"repos":[{"repo":"a/b"}]`, 5},
		{"repo override", `"defaults":{"max_ci_repair_rounds":5},"repos":[{"repo":"a/b","max_ci_repair_rounds":2}]`, 2},
		{"zero default", `"defaults":{"max_ci_repair_rounds":0},"repos":[{"repo":"a/b"}]`, 0},
		{"zero repo override", `"defaults":{"max_ci_repair_rounds":5},"repos":[{"repo":"a/b","max_ci_repair_rounds":0}]`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(`{"node_id":"n","state_dir":"/state",` + tc.settings + `}`))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			repo, ok := cfg.FindRepo("a/b")
			if !ok || repo.MaxCIRepairRounds != tc.want {
				t.Fatalf("FindRepo(a/b) returned max_ci_repair_rounds = %d, found = %t, want %d", repo.MaxCIRepairRounds, ok, tc.want)
			}

			data, err := json.Marshal(repo)
			if err != nil {
				t.Fatalf("Marshal repo: %v", err)
			}
			var effective map[string]json.RawMessage
			if err := json.Unmarshal(data, &effective); err != nil {
				t.Fatalf("Unmarshal effective repo: %v", err)
			}
			if got := string(effective["max_ci_repair_rounds"]); got != fmt.Sprint(tc.want) {
				t.Errorf("serialized max_ci_repair_rounds = %q, want %d", got, tc.want)
			}
		})
	}
}

func TestMaxCIRepairRoundsRejectsNegative(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		want     string
	}{
		{"repo", `"repos":[{"repo":"a/b","max_ci_repair_rounds":-1}]`, "config: repos[0]: max_ci_repair_rounds must be >= 0"},
		{"inherited default", `"defaults":{"max_ci_repair_rounds":-1},"repos":[{"repo":"a/b"}]`, "config: defaults.max_ci_repair_rounds must be >= 0"},
		{"overridden default", `"defaults":{"max_ci_repair_rounds":-1},"repos":[{"repo":"a/b","max_ci_repair_rounds":1}]`, "config: defaults.max_ci_repair_rounds must be >= 0"},
		{"default without repos", `"defaults":{"max_ci_repair_rounds":-1}`, "config: defaults.max_ci_repair_rounds must be >= 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(`{"node_id":"n","state_dir":"/state",` + tc.settings + `}`))
			if err == nil || err.Error() != tc.want {
				t.Errorf("Parse error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLeadSessionResetTokensDefaultsAndOverrides(t *testing.T) {
	// Omitted everywhere: the session-rotation threshold defaults to 200000.
	omitted := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "repos":[{"repo":"a/b"}]
    }`
	cfg, err := Parse([]byte(omitted))
	if err != nil {
		t.Fatalf("Parse omitted: %v", err)
	}
	r, _ := cfg.FindRepo("a/b")
	if r.LeadSessionResetTokens != DefaultLeadSessionResetTokens {
		t.Fatalf("default lead_session_reset_tokens = %d, want %d", r.LeadSessionResetTokens, DefaultLeadSessionResetTokens)
	}

	// Defaults block inheritance and per-repo overrides both apply; explicit 0
	// is valid and disables token-based session rotation.
	explicit := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "defaults":{"lead_session_reset_tokens":150000},
      "repos":[{"repo":"a/b","lead_session_reset_tokens":0},{"repo":"c/d"}]
    }`
	cfg, err = Parse([]byte(explicit))
	if err != nil {
		t.Fatalf("Parse explicit: %v", err)
	}
	if r, _ = cfg.FindRepo("a/b"); r.LeadSessionResetTokens != 0 {
		t.Fatalf("per-repo lead_session_reset_tokens = %d, want 0", r.LeadSessionResetTokens)
	}
	if r, _ = cfg.FindRepo("c/d"); r.LeadSessionResetTokens != 150000 {
		t.Fatalf("defaulted lead_session_reset_tokens = %d, want 150000", r.LeadSessionResetTokens)
	}

	// Negative values are rejected in every lookup path, including a negative
	// default that no resolved repo ever inherits (all repos override it, or
	// there are no repositories at all).
	for _, doc := range []string{
		`{"node_id":"n","state_dir":"/state","skills_dir":"/s","defaults":{"lead_session_reset_tokens":-1},"repos":[{"repo":"a/b"}]}`,
		`{"node_id":"n","state_dir":"/state","skills_dir":"/s","repos":[{"repo":"a/b","lead_session_reset_tokens":-5}]}`,
		`{"node_id":"n","state_dir":"/state","skills_dir":"/s","defaults":{"lead_session_reset_tokens":-1},"repos":[{"repo":"a/b","lead_session_reset_tokens":1}]}`,
		`{"node_id":"n","state_dir":"/state","skills_dir":"/s","defaults":{"lead_session_reset_tokens":-1}}`,
	} {
		_, err := Parse([]byte(doc))
		if err == nil || !strings.Contains(err.Error(), "lead_session_reset_tokens") {
			t.Errorf("negative lead_session_reset_tokens accepted or unclear error: %s -> %v", doc, err)
		}
	}

	// Startup-only member: the Control API hot override must reject it like
	// any other unknown field.
	if _, err := r.WithOverride([]byte(`{"lead_session_reset_tokens":100000}`)); err == nil {
		t.Fatal("lead_session_reset_tokens hot override accepted")
	}
}

func TestLoadAndValidateSkills(t *testing.T) {
	dir := t.TempDir()
	skills := filepath.Join(dir, "skills")
	if err := os.MkdirAll(filepath.Join(skills, ReviewerSkillDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skills, ReviewerSkillDir, "SKILL.md"), []byte("# Reviewer override\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	doc := strings.Replace(baseConfigJSON(), `"/opt/clickvibe/skills"`, fmt.Sprintf("%q", skills), 1)
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.ValidateSkills(); err != nil {
		t.Errorf("ValidateSkills with skill present: %v", err)
	}

	missing := cfg
	missing.SkillsDir = filepath.Join(dir, "nope")
	if err := missing.ValidateSkills(); err == nil {
		t.Error("ValidateSkills should fail when skill dir missing")
	}
}

func TestRequiredTopLevelFields(t *testing.T) {
	for _, key := range []string{"node_id", "state_dir"} {
		doc := `{"node_id":"n","state_dir":"/state","skills_dir":"/s"}`
		var m map[string]any
		if err := json.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatal(err)
		}
		delete(m, key)
		b, _ := json.Marshal(m)
		if _, err := Parse(b); err == nil {
			t.Errorf("missing %s should be rejected", key)
		}
	}
}

func TestValidateSkillsWithNoExternalDirectory(t *testing.T) {
	cfg, err := Parse([]byte(`{"node_id":"n","state_dir":"/state"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateSkills(); err != nil {
		t.Fatal(err)
	}
}

func TestGitMergeQueueConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := Parse([]byte(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project","git_merge_queue":{"remote":"/git/project.git","check_command":"go test ./..."}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		q := cfg.Repos[0].GitMergeQueue
		if q == nil || q.Remote != "/git/project.git" || q.CheckCommand != "go test ./..." ||
			q.BatchSize != 4 || q.ParallelChecks != 2 || cfg.GitMergeQueueMaxChecks != 4 {
			t.Fatalf("unexpected queue config: %+v, global checks %d", q, cfg.GitMergeQueueMaxChecks)
		}
	})

	t.Run("fetch_timeout", func(t *testing.T) {
		cfg, err := Parse([]byte(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project","git_merge_queue":{"remote":"/git/project.git","check_command":"go test ./...","fetch_timeout":"1h30m"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Repos[0].GitMergeQueue.FetchTimeoutDuration(); got != 90*time.Minute {
			t.Fatalf("fetch timeout = %v, want 1h30m0s", got)
		}

		// A JSON-escaped duration must decode before validation.
		cfg, err = Parse([]byte(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project","git_merge_queue":{"remote":"/git/project.git","check_command":"go test ./...","fetch_timeout":"\u0031h"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Repos[0].GitMergeQueue.FetchTimeoutDuration(); got != time.Hour {
			t.Fatalf("escaped fetch timeout = %v, want 1h", got)
		}

		// Omission conveys the zero duration so the queue applies its own default.
		cfg, err = Parse([]byte(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project","git_merge_queue":{"remote":"/git/project.git","check_command":"go test ./..."}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Repos[0].GitMergeQueue.FetchTimeoutDuration(); got != 0 {
			t.Fatalf("omitted fetch timeout = %v, want 0", got)
		}

		for _, tc := range []struct {
			name  string
			value string
		}{
			{"empty", `""`},
			{"zero", `"0s"`},
			{"negative", `"-5m"`},
			{"malformed", `"soonish"`},
			{"null", `null`},
			{"nonstring", `42`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				data := fmt.Sprintf(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project","git_merge_queue":{"remote":"/git/project.git","check_command":"go test ./...","fetch_timeout":%s}}]}`, tc.value)
				_, err := Parse([]byte(data))
				if err == nil {
					t.Fatal("expected fetch_timeout rejection")
				}
				detail := err.Error()
				if !strings.Contains(detail, "git_merge_queue.fetch_timeout") || strings.Contains(detail, "\n") ||
					len(detail) > 200 || strings.Contains(detail, tc.value) {
					t.Fatalf("want bounded single-line error naming git_merge_queue.fetch_timeout without echo, got %q", detail)
				}
			})
		}
	})

	t.Run("fetch_timeout marshal round-trip", func(t *testing.T) {
		cfg, err := Parse([]byte(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project","git_merge_queue":{"remote":"/git/project.git","check_command":"go test ./...","fetch_timeout":"45m"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(cfg.Repos[0])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"fetch_timeout":"45m0s"`) {
			t.Fatalf("marshal lost fetch_timeout: %s", data)
		}
		back, err := Parse([]byte(fmt.Sprintf(`{"node_id":"test","state_dir":"/tmp/test","repos":[%s]}`, data)))
		if err != nil {
			t.Fatalf("re-parse marshaled repo: %v", err)
		}
		if got := back.Repos[0].GitMergeQueue.FetchTimeoutDuration(); got != 45*time.Minute {
			t.Fatalf("round-trip fetch timeout = %v, want 45m", got)
		}

		unset, err := Parse([]byte(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project","git_merge_queue":{"remote":"/git/project.git","check_command":"go test ./..."}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		data, err = json.Marshal(unset.Repos[0])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "fetch_timeout") {
			t.Fatalf("unset fetch_timeout must stay omitted: %s", data)
		}
	})

	t.Run("requires remote and integration check", func(t *testing.T) {
		for _, invalid := range []string{
			`{"remote":"/git/project.git"}`,
			`{"check_command":"go test ./..."}`,
			`{"remote":"/git/project.git","check_command":"go test ./...","batch_size":-1}`,
			`{"remote":"/git/project.git","check_command":"go test ./...","parallel_checks":33}`,
		} {
			data := fmt.Sprintf(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project","git_merge_queue":%s}]}`, invalid)
			if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), "git_merge_queue") {
				t.Fatalf("expected queue configuration error for %s, got %v", invalid, err)
			}
		}
	})
}

func TestMaxConcurrentPiTurns(t *testing.T) {
	const marker = "pi-turn-secret-marker"
	wantErr := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		detail := err.Error()
		if !strings.Contains(detail, "max_concurrent_pi_turns") ||
			!strings.Contains(detail, "positive integer") ||
			len(detail) > 200 ||
			strings.Contains(detail, "\n") ||
			strings.Contains(detail, marker) {
			t.Fatalf("expected bounded single-line sanitized cause naming max_concurrent_pi_turns as positive integer, got %q", detail)
		}
	}
	for _, tc := range []struct {
		name  string
		field string
		want  int
	}{
		{"omitted uses default", "", 4},
		{"explicit positive", `,"max_concurrent_pi_turns":5`, 5},
		{"explicit two", `,"max_concurrent_pi_turns":2`, 2},
		{"zero rejected", `,"max_concurrent_pi_turns":0`, 0},
		{"negative rejected", `,"max_concurrent_pi_turns":-1`, 0},
		{"null rejected", `,"max_concurrent_pi_turns":null`, 0},
		{"fraction rejected", `,"max_concurrent_pi_turns":1.5`, 0},
		{"string rejected", `,"max_concurrent_pi_turns":"3"`, 0},
		{"overflow rejected", `,"max_concurrent_pi_turns":` + strings.Repeat("9", 30), 0},
		{"secret string rejected", `,"max_concurrent_pi_turns":"` + strings.Repeat(marker, 50) + `"`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(`{"node_id":"test","state_dir":"/tmp/test","repos":[{"repo":"team/project"}]` + tc.field + `}`))
			if tc.want == 0 {
				wantErr(t, err)
			} else if err != nil || cfg.MaxConcurrentPiTurns != tc.want || cfg.MaxConcurrentTasks != 3 {
				t.Fatalf("Parse config limit = %d, tasks = %d, err = %v", cfg.MaxConcurrentPiTurns, cfg.MaxConcurrentTasks, err)
			}
			got, err := ReloadSettings(writeTempConfig(t, `{"max_concurrent_tasks":5`+tc.field+`}`))
			if tc.want == 0 {
				wantErr(t, err)
				if got.Capacity != 0 || got.RepoCaps != nil || got.MaxConcurrentPiTurns != 0 {
					t.Fatalf("ReloadSettings expected empty settings, got %+v", got)
				}
			} else if err != nil || got.MaxConcurrentPiTurns != tc.want || got.Capacity != 5 {
				t.Fatalf("ReloadSettings pi turns = %d, capacity = %d, err = %v", got.MaxConcurrentPiTurns, got.Capacity, err)
			}
		})
	}
}

func TestWorkerDelegatePiLegacyConfigIgnored(t *testing.T) {
	cfg, err := Parse([]byte(`{"node_id":"n","state_dir":"/s","intake_agent":{"timeout_seconds":45,"fetch_min_interval_seconds":12},
		"defaults":{"roles":{"worker":{"backend":"codex","model":"default","delegate_pi":{"provider":"invalid; provider"}}}},
		"repos":[{"repo":"acme/inherited"},{"repo":"acme/legacy-types","roles":{"worker":{"delegate_pi":[1,2,3]}}},
			{"repo":"acme/pi","roles":{"worker":{"backend":"pi","model":"zai/glm-5.3-flash","fallback_model":"deepseek/deepseek-flash"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][3]string{
		"acme/inherited":    {"codex", "default", ""},
		"acme/legacy-types": {"codex", "default", ""},
		"acme/pi":           {"pi", "zai/glm-5.3-flash", "deepseek/deepseek-flash"},
	}
	for repo, w := range want {
		got, ok := cfg.FindRepo(repo)
		if !ok || got.Roles.Worker.Backend != w[0] || got.Roles.Worker.Model != w[1] || got.Roles.Worker.FallbackModel != w[2] {
			t.Fatalf("%s worker = %+v (ok=%v), want %v", repo, got.Roles.Worker, ok, w)
		}
	}
	lead, _ := cfg.FindRepo("acme/inherited")
	if lead.Roles.Lead.TimeoutSeconds == nil || *lead.Roles.Lead.TimeoutSeconds != 45 || lead.Roles.Lead.FetchMinIntervalSeconds == nil || *lead.Roles.Lead.FetchMinIntervalSeconds != 12 {
		t.Fatalf("legacy intake Lead timings changed: %+v", lead.Roles.Lead)
	}
	if data, err := json.Marshal(cfg); err != nil || strings.Contains(string(data), "delegate_pi") {
		t.Fatalf("config serialized delegate_pi: %s, err %v", data, err)
	}
}

func TestWorkerLegacyDelegatePiOverride(t *testing.T) {
	cfg, err := Parse([]byte(`{"node_id":"n","state_dir":"/s","repos":[{"repo":"acme/test","roles":{"worker":{"backend":"codex","model":"default"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	base := cfg.Repos[0]
	for _, value := range []string{`{"provider":"zai-coding-cn","model":"glm-5.3-flash"}`, `null`, `"SECRET-DELEGATE-PI"`} {
		payload := []byte(`{"roles":{"worker":{"model":"gpt-5","delegate_pi":` + value + `}}}`)
		got, _, err := base.WithOverrideFields(payload)
		if err != nil || got.Roles.Worker.Model != "gpt-5" || got.Roles.Worker.Backend != "codex" {
			t.Fatalf("WithOverrideFields(%s) = %+v, err %v", value, got.Roles.Worker, err)
		}
		if data, err := json.Marshal(got); err != nil || strings.Contains(string(data), "delegate_pi") {
			t.Fatalf("marshal legacy override: %s, err %v", data, err)
		}
		unchanged, _, err := base.WithOverrideUpdate(payload)
		if err == nil || !strings.Contains(err.Error(), "delegate_pi") {
			t.Fatalf("WithOverrideUpdate(%s) err = %v, want delegate_pi rejection", value, err)
		}
		for _, leaked := range []string{"zai-coding-cn", "glm-5.3-flash", "SECRET-DELEGATE-PI"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("update error leaked %q: %q", leaked, err)
			}
		}
		if unchanged.Roles.Worker != base.Roles.Worker {
			t.Fatalf("rejected update changed worker role: %+v", unchanged.Roles.Worker)
		}
	}
}

func TestDelegatePiStrictRejections(t *testing.T) {
	cfg, err := Parse([]byte(`{"node_id":"n","state_dir":"/s","repos":[{"repo":"a/b"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	base := cfg.Repos[0]
	for _, tc := range []struct{ name, role string }{
		{"lead delegate_pi", `"lead":{"delegate_pi":{}}`},
		{"reviewer delegate_pi", `"reviewer":{"delegate_pi":null}`},
		{"unknown worker field", `"worker":{"unexpected":true}`},
	} {
		roles := `"roles":{` + tc.role + `}`
		payload := []byte(`{` + roles + `}`)
		if _, err := Parse([]byte(`{"node_id":"n","state_dir":"/s","repos":[{"repo":"a/b",` + roles + `}]}`)); err == nil {
			t.Errorf("%s: Parse accepted", tc.name)
		}
		if _, err := base.WithOverride(payload); err == nil {
			t.Errorf("%s: WithOverride accepted", tc.name)
		}
		if _, _, err := base.WithOverrideUpdate(payload); err == nil {
			t.Errorf("%s: WithOverrideUpdate accepted", tc.name)
		}
	}
}
