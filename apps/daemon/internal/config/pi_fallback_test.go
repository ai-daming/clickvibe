package config

import (
	"testing"
)

func TestWorkerPiFallbackModelDefaultAbsent(t *testing.T) {
	cfg, err := Parse([]byte(`{"node_id":"n","state_dir":"/state","repos":[{"repo":"a/b"}]}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	r, _ := cfg.FindRepo("a/b")
	if r.Roles.Worker.FallbackModel != "" || r.Roles.Lead.FallbackModel != "" || r.Roles.Reviewer.FallbackModel != "" {
		t.Fatalf("default roles must not configure a fallback model: %+v", r.Roles)
	}
	if r.Roles.Worker.Model != "zai/glm-5.3-flash" {
		t.Fatalf("worker primary = %q, want the shipped default", r.Roles.Worker.Model)
	}
}

func TestWorkerPiFallbackModelParseAndSparseOverlay(t *testing.T) {
	doc := `{
      "node_id":"n","state_dir":"/state",
      "defaults":{"roles":{"worker":{"backend":"pi","model":"zai/glm-5.3-flash","fallback_model":"deepseek/deepseek-flash"}}},
      "repos":[{"repo":"a/b"},{"repo":"c/d","roles":{"worker":{"fallback_model":"deepseek/deepseek-flash"}}}]
    }`
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	r, _ := cfg.FindRepo("a/b")
	if r.Roles.Worker.FallbackModel != "deepseek/deepseek-flash" {
		t.Fatalf("defaults fallback = %q", r.Roles.Worker.FallbackModel)
	}
	or, _ := cfg.FindRepo("c/d")
	if or.Roles.Worker.FallbackModel != "deepseek/deepseek-flash" || or.Roles.Worker.Model != "zai/glm-5.3-flash" {
		t.Fatalf("sparse repo overlay changed unrelated fields: %+v", or.Roles.Worker)
	}

	// An empty fallback_model never clears an inherited value; a new value
	// replaces it.
	base, _ := cfg.FindRepo("a/b")
	override, err := base.WithOverride([]byte(`{"roles":{"worker":{"fallback_model":"xai/grok-4"}}}`))
	if err != nil {
		t.Fatalf("WithOverride: %v", err)
	}
	if override.Roles.Worker.FallbackModel != "xai/grok-4" || override.Roles.Worker.Model != "zai/glm-5.3-flash" {
		t.Fatalf("override = %+v", override.Roles.Worker)
	}
}

func TestWorkerPiFallbackModelRejections(t *testing.T) {
	for _, tc := range []struct {
		name, role string
	}{
		{"lead", `"lead":{"backend":"pi","model":"zai/glm-5.3-flash","fallback_model":"deepseek/deepseek-flash"}`},
		{"reviewer", `"reviewer":{"backend":"pi","model":"zai/glm-5.3-flash","fallback_model":"deepseek/deepseek-flash"}`},
		{"codex-worker", `"worker":{"backend":"codex","model":"default","fallback_model":"deepseek/deepseek-flash"}`},
		{"unqualified", `"worker":{"backend":"pi","model":"zai/glm-5.3-flash","fallback_model":"deepseek-flash"}`},
		{"empty-part", `"worker":{"backend":"pi","model":"zai/glm-5.3-flash","fallback_model":"deepseek/"}`},
		{"whitespace", `"worker":{"backend":"pi","model":"zai/glm-5.3-flash","fallback_model":"deep seek/flash"}`},
		{"same-as-primary", `"worker":{"backend":"pi","model":"deepseek/deepseek-flash","fallback_model":"deepseek/deepseek-flash"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := `{"node_id":"n","state_dir":"/state","repos":[{"repo":"a/b","roles":{` + tc.role + `}}]}`
			if _, err := Parse([]byte(doc)); err == nil {
				t.Fatal("invalid fallback_model accepted")
			}
		})
	}
}
