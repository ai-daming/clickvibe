package node

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestValidateSpecialistCommands covers Runner-side validation: a role needs
// a runnable command from exactly one source — its own configuration or the
// model of the bound specialist — and structurally invalid definitions or
// bindings are rejected before the runner starts.
func TestValidateSpecialistCommands(t *testing.T) {
	cfg := Config{Server: "http://127.0.0.1:8787", Runtime: t.TempDir()}
	// A definition without its own model keeps the role default, which must
	// then be configured; a definition with a model replaces an empty default.
	cfg.Models = p.Models{
		Worker:      []string{"worker-cli"},
		Reviewer:    []string{"reviewer-cli"},
		Specialists: []p.Specialist{{ID: "designer", Model: []string{"designer-cli"}}, {ID: "auditor", Prompt: "复现。"}},
		Bindings:    map[string]string{"lead": "designer", "reviewer": "auditor"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("specialist models must replace empty role defaults: %v", err)
	}
	cfg.Models = p.Models{Lead: []string{"l"}, Worker: []string{"w"}, Reviewer: []string{"r"}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("plain models must still validate: %v", err)
	}
	for role, cfgName := range map[string]string{"lead": "lead", "worker": "worker", "reviewer": "reviewer"} {
		m := p.Models{Lead: []string{"l"}, Worker: []string{"w"}, Reviewer: []string{"r"}}
		switch role {
		case "lead":
			m.Lead = nil
		case "worker":
			m.Worker = nil
		case "reviewer":
			m.Reviewer = nil
		}
		cfg.Models = m
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "configure a "+cfgName+" command") {
			t.Fatalf("%s without command or model: got %v", role, err)
		}
	}
	bad := []struct {
		name string
		m    p.Models
		want string
	}{
		{"invalid id", p.Models{Specialists: []p.Specialist{{ID: "has space"}}}, "invalid id"},
		{"duplicate id", p.Models{Specialists: []p.Specialist{{ID: "d"}, {ID: "d"}}}, "more than once"},
		{"empty model arg", p.Models{Specialists: []p.Specialist{{ID: "d", Model: []string{"x", ""}}}}, "empty model command argument"},
		{"empty skill path", p.Models{Specialists: []p.Specialist{{ID: "d", Skills: []string{""}}}}, "empty skill file path"},
		{"invalid tool", p.Models{Specialists: []p.Specialist{{ID: "d", Tools: []string{"approve"}}}}, "invalid tool name"},
		{"unknown binding role", p.Models{Bindings: map[string]string{"designer": "d"}}, `binding "designer": unknown role`},
		{"undefined reference", p.Models{Bindings: map[string]string{"worker": "ghost"}}, "references undefined specialist"},
	}
	for _, tc := range bad {
		cfg.Models = tc.m
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestValidateGuardrailThresholds: unattended-run guardrail thresholds take
// safe defaults when unset and are rejected when negative, at runner load.
func TestValidateGuardrailThresholds(t *testing.T) {
	base := p.Models{Lead: []string{"l"}, Worker: []string{"w"}, Reviewer: []string{"r"}}
	cfg := Config{Server: "http://127.0.0.1:8787", Runtime: t.TempDir()}
	cfg.Models = base
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unset guardrails must keep safe defaults: %v", err)
	}
	positive := base
	positive.TimeoutSeconds, positive.MaxWorkers = 90, 2
	positive.MaxRunSeconds, positive.MaxConsecReviews, positive.MaxConsecResets = 3600, 4, 2
	positive.NoProgressSeconds, positive.RotateContextKB = 120, 64
	cfg.Models = positive
	if err := cfg.Validate(); err != nil {
		t.Fatalf("positive guardrails must be accepted: %v", err)
	}
	for _, field := range []string{"timeout_seconds", "max_run_seconds", "max_consecutive_reviews", "max_consecutive_resets", "no_progress_seconds", "rotate_context_kb"} {
		neg := base
		neg.TimeoutSeconds = 90
		switch field {
		case "timeout_seconds":
			neg.TimeoutSeconds = -1
		case "max_run_seconds":
			neg.MaxRunSeconds = -1
		case "max_consecutive_reviews":
			neg.MaxConsecReviews = -1
		case "max_consecutive_resets":
			neg.MaxConsecResets = -1
		case "no_progress_seconds":
			neg.NoProgressSeconds = -1
		case "rotate_context_kb":
			neg.RotateContextKB = -1
		}
		cfg.Models = neg
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), "negative") {
			t.Fatalf("%s = -1 must be rejected at load: got %v", field, err)
		}
	}
}

func TestConfigValidateFallbacks(t *testing.T) {
	t.Parallel()
	base := func() Config {
		return Config{
			Server:  "http://127.0.0.1:8080",
			Runtime: t.TempDir(),
			Models: p.Models{
				Lead:     []string{"lead-cmd"},
				Worker:   []string{"worker-cmd"},
				Reviewer: []string{"reviewer-cmd"},
			},
		}
	}

	c := base()
	c.Models.LeadFallbacks = [][]string{{"lead-fb", "-p"}}
	c.Models.WorkerFallbacks = [][]string{{"worker-fb"}}
	c.Models.ReviewerFallbacks = [][]string{{"rev-fb", "--model", "m"}}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid fallbacks rejected: %v", err)
	}
	if got := c.Models.Fallbacks("lead"); len(got) != 1 || got[0][0] != "lead-fb" {
		t.Fatalf("unexpected lead fallbacks: %v", got)
	}
	if got := c.Models.Fallbacks("worker"); len(got) != 1 || got[0][0] != "worker-fb" {
		t.Fatalf("unexpected worker fallbacks: %v", got)
	}
	if got := c.Models.Fallbacks("reviewer"); len(got) != 1 || got[0][0] != "rev-fb" {
		t.Fatalf("unexpected reviewer fallbacks: %v", got)
	}
	if got := c.Models.Fallbacks("unknown"); got != nil {
		t.Fatalf("expected nil for unknown role, got %v", got)
	}

	c = base()
	c.Models.LeadFallbacks = [][]string{{}}
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for empty lead fallback command")
	}

	c = base()
	c.Models.WorkerFallbacks = [][]string{{"worker-fb", ""}}
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for empty worker fallback argument")
	}

	c = base()
	c.Models.ReviewerFallbacks = [][]string{{""}}
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for empty reviewer fallback binary")
	}
}
