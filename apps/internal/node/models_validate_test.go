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
