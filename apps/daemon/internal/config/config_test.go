package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func baseConfigJSON() string {
	return `{
  "node_id": "test-node",
  "state_dir": "/tmp/clickvibe-state",
  "skills_dir": "/opt/clickvibe/skills",
  "max_concurrent_tasks": 4,
  "poll_interval_seconds": 30,
  "control_api": {
    "enabled": true,
    "host": "127.0.0.1",
    "port": 7857,
    "token_env": "CLICKVIBE_TEST_TOKEN",
    "event_retention": 500
  },
  "defaults": {
    "gh_config_dir": "/etc/clickvibe/gh-default",
    "base_branch": "main",
    "merge_policy": "manual",
    "max_concurrency_per_repo": 2,
    "max_task_duration_hours": 18,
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
	  { "repo": "ai-daming/side-project", "merge_policy": "auto-if-green", "max_concurrency_per_repo": 1, "max_task_duration_hours": 0, "github_comment_feedback": false },
    { "repo": "company-org/private-app", "gh_config_dir": "/etc/clickvibe/gh-company", "enabled": true }
  ]
}`
}

func TestParseDefaultsAndOverrides(t *testing.T) {
	cfg, err := Parse([]byte(baseConfigJSON()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.NodeID != "test-node" || cfg.MaxConcurrentTasks != 4 || cfg.PollIntervalSeconds != 30 {
		t.Fatalf("top-level fields wrong: %+v", cfg)
	}
	if cfg.StateDir != "/tmp/clickvibe-state" || cfg.Database != filepath.Join(cfg.StateDir, "daemon.sqlite") ||
		cfg.WorkRoot != filepath.Join(cfg.StateDir, "worktrees") || cfg.LogRoot != filepath.Join(cfg.StateDir, "logs") {
		t.Fatalf("state paths were not derived from state_dir: %+v", cfg)
	}
	if !cfg.ControlAPI.Enabled || cfg.ControlAPI.Port != 7857 || cfg.ControlAPI.EventRetention != 500 {
		t.Fatalf("control api wrong: %+v", cfg.ControlAPI)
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
	if r.MergePolicy != "manual" || r.MaxConcurrencyPerRepo != 2 || r.MaxReviewRounds != 3 {
		t.Errorf("defaults not inherited: %+v", r)
	}
	if !r.Enabled {
		t.Error("default enabled should be true")
	}
	if !r.GitHubCommentFeedback || r.MaxTaskDurationHours != 18 {
		t.Errorf("feedback and time overrides not inherited: %+v", r)
	}
	if len(r.AuthorizedResponders) != 0 {
		t.Errorf("authorized_responders should default to empty: %v", r.AuthorizedResponders)
	}
	if r.Roles.Worker.Backend != "pi" || r.Roles.Lead.Model != "lead-fixture" {
		t.Errorf("role defaults not inherited: %+v", r.Roles)
	}
	if r.Admission.Mode != "all_open" {
		t.Errorf("admission mode default: %q", r.Admission.Mode)
	}
	if len(r.Admission.IgnoreLabels) == 0 {
		t.Error("admission ignore_labels default not applied")
	}

	// per-repo override of ints and policy
	r2, _ := cfg.FindRepo("ai-daming/side-project")
	if r2.MergePolicy != "auto-if-green" || r2.MaxConcurrencyPerRepo != 1 {
		t.Errorf("side-project overrides not applied: %+v", r2)
	}
	if r2.MaxTaskDurationHours != 0 || r2.GitHubCommentFeedback {
		t.Errorf("explicit zero and false overrides lost: %+v", r2)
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
	t.Setenv("CLICKVIBE_TEST_TOKEN", "super-secret-value")
	cfg, err := Parse([]byte(baseConfigJSON()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.ControlAPI.Token != "super-secret-value" {
		t.Fatalf("token not resolved from env: %q", cfg.ControlAPI.Token)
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
	api := cfg.ControlAPI
	if !api.Enabled || api.Host != "127.0.0.1" || api.Port != 7857 || api.TokenEnv != "CLICKVIBE_DAEMON_TOKEN" {
		t.Fatalf("unexpected control defaults: %+v", api)
	}
	if err := api.ValidateStartup(); err == nil || !strings.Contains(err.Error(), api.TokenEnv) {
		t.Fatalf("expected an actionable missing-token error, got %v", err)
	}
	t.Setenv(api.TokenEnv, "temporary-token")
	cfg, err = Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ControlAPI.ValidateStartup(); err != nil {
		t.Fatalf("startup validation: %v", err)
	}
	api.Enabled = false
	if err := api.ValidateStartup(); err != nil {
		t.Fatalf("disabled controller should not need credentials: %v", err)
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
	// Explicit 0 in defaults (invalid for max_concurrency) must surface as an
	// error rather than silently falling back, distinguishing zero from unset.
	doc := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "defaults":{"max_concurrency_per_repo":0},
      "repos":[{"repo":"a/b"}]
    }`
	if _, err := Parse([]byte(doc)); err == nil {
		t.Fatal("explicit zero max_concurrency_per_repo must be rejected")
	}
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
	if cfg.MaxConcurrentTasks != 3 || r.MaxTaskDurationHours != 24 || r.GitHubCommentFeedback {
		t.Errorf("unexpected concurrency, time or feedback defaults: %+v %+v", cfg, r)
	}
	if r.Roles.Worker.Backend != BackendPi {
		t.Errorf("built-in worker backend: %q", r.Roles.Worker.Backend)
	}
	if r.Roles.Worker.Model != "zai/glm-5.3-flash" {
		t.Errorf("built-in worker model: %q", r.Roles.Worker.Model)
	}
}

func TestTaskDurationHoursBounds(t *testing.T) {
	const maxHours = int(math.MaxInt64 / int64(time.Hour))
	base := resolveDefaults(nil)
	base.Repo = "a/b"
	for _, tc := range []struct {
		hours int
		valid bool
	}{{0, true}, {maxHours, true}, {-1, false}, {maxHours + 1, false}} {
		overlay := fmt.Sprintf(`{"max_task_duration_hours":%d}`, tc.hours)
		doc := fmt.Sprintf(`{"node_id":"n","state_dir":"/state","skills_dir":"/s","defaults":%s,"repos":[{"repo":"a/b"}]}`, overlay)
		cfg, parseErr := Parse([]byte(doc))
		repo, overrideErr := base.WithOverride([]byte(overlay))
		if tc.valid {
			got, ok := cfg.FindRepo("a/b")
			if parseErr != nil || overrideErr != nil || !ok || got.MaxTaskDurationHours != tc.hours || repo.MaxTaskDurationHours != tc.hours {
				t.Errorf("did not retain %d hours: config error %v, override error %v", tc.hours, parseErr, overrideErr)
			}
		} else if parseErr == nil || overrideErr == nil ||
			!strings.Contains(parseErr.Error(), "max_task_duration_hours") ||
			!strings.Contains(overrideErr.Error(), "max_task_duration_hours") {
			t.Errorf("invalid duration %d hours: config error %v, override error %v", tc.hours, parseErr, overrideErr)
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

func TestWithOverrideSparseOverlay(t *testing.T) {
	doc := `{
      "node_id":"n","state_dir":"/state","skills_dir":"/s",
      "defaults":{"gh_config_dir":"/etc/clickvibe/gh-default","merge_policy":"manual","max_concurrency_per_repo":2,"max_review_rounds":3,"github_comment_feedback":true},
      "repos":[{"repo":"a/b","gh_config_dir":"/etc/clickvibe/gh-company","base_branch":"main"}]
    }`
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	r, _ := cfg.FindRepo("a/b")

	overlay := []byte(`{"merge_policy":"auto-if-green","max_concurrency_per_repo":1}`)
	updated, err := r.WithOverride(overlay)
	if err != nil {
		t.Fatalf("WithOverride: %v", err)
	}
	if updated.MergePolicy != "auto-if-green" || updated.MaxConcurrencyPerRepo != 1 {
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
	if r.MergePolicy != "manual" || r.MaxConcurrencyPerRepo != 2 {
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
		`{"repo":"other/repo"}`, `{"gh_config_dir":"/other"}`, `{"base_branch":"elsewhere"}`,
		`{"authorized_responders":["nobody"]}`, `{"max_review_rounds":6}`, `null`, `[]`,
		`{"roles":{"worker":{"backend":"unknown"}}}`, `{"admission":{"mode":"label"}}`, `{"merge_policy":"unknown"}`,
	} {
		if _, err := r.WithOverride([]byte(payload)); err == nil {
			t.Errorf("unexpectedly accepted %s", payload)
		}
	}

	disabled, err := r.WithOverride([]byte(`{"enabled":false,"github_comment_feedback":false,"max_task_duration_hours":0,"admission":{"mode":"label","required_label":"ready","ignore_labels":[],"ignore_title_prefixes":[],"ignore_body_marker":""}}`))
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Enabled || disabled.GitHubCommentFeedback || disabled.MaxTaskDurationHours != 0 ||
		len(disabled.Admission.IgnoreLabels) != 0 || len(disabled.Admission.IgnoreTitlePrefixes) != 0 ||
		disabled.Admission.IgnoreBodyMarker != "" || disabled.Admission.Mode != "label" {
		t.Fatalf("lost explicit false or admission settings: %+v", disabled)
	}
	payload, err := json.Marshal(struct {
		Admission Admission `json:"admission"`
	}{disabled.Admission})
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := r.WithOverride(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Admission.IgnoreLabels) != 0 || len(reloaded.Admission.IgnoreTitlePrefixes) != 0 ||
		reloaded.Admission.IgnoreBodyMarker != "" {
		t.Fatalf("explicit opt-outs were restored on reload: %+v", reloaded.Admission)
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

func TestLoadAndValidateSkills(t *testing.T) {
	dir := t.TempDir()
	skills := filepath.Join(dir, "skills")
	if err := os.MkdirAll(filepath.Join(skills, ReviewerSkillDir), 0o755); err != nil {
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
	for _, key := range []string{"node_id", "state_dir", "skills_dir"} {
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
