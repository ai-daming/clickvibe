package protocol

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestResultHasCheckpoint(t *testing.T) {
	for _, status := range []string{"failed", "wait", "needs_input", "ready", "no_changes", "", "unknown"} {
		result := Result{Status: status, Head: "integrated", CheckpointBase: "base"}
		want := status == "failed" || status == "wait" || status == "needs_input"
		if got := result.HasCheckpoint(); got != want {
			t.Errorf("HasCheckpoint for %q = %v, want %v", status, got, want)
		}
	}
	if (Result{Status: "failed", CheckpointBase: "base"}).HasCheckpoint() {
		t.Fatal("accepted a checkpoint without a head")
	}
}

func TestResultCheckpointJSONCompatibility(t *testing.T) {
	var result Result
	if err := json.Unmarshal([]byte(`{"status":"failed","head":"integrated"}`), &result); err != nil {
		t.Fatal(err)
	}
	if result.Head != "integrated" || result.HasCheckpoint() {
		t.Fatalf("unexpected legacy result: %+v", result)
	}

	for _, base := range []string{"", "base"} {
		result.CheckpointBase = base
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		raw, present := fields["checkpoint_base"]
		if base == "" && present || base != "" && string(raw) != `"base"` {
			t.Fatalf("unexpected checkpoint_base for %q: %s", base, data)
		}
	}
}

func TestValidID(t *testing.T) {
	for _, id := range []string{"designer", "ui-1", "a.b_c-d", "A9_"} {
		if !ValidID(id) {
			t.Fatalf("ValidID(%q) = false", id)
		}
	}
	for _, id := range []string{"", ".", "..", "lead", "review", "reviewer", "team", "system", "has space", "slash/ed", "emoji🙂", strings.Repeat("a", 65)} {
		if ValidID(id) {
			t.Fatalf("ValidID(%q) = true", id)
		}
	}
}

func TestValidToolName(t *testing.T) {
	for _, name := range []string{"cv_done", "cv_board_read", "cv_x1_"} {
		if !ValidToolName(name) {
			t.Fatalf("ValidToolName(%q) = false", name)
		}
	}
	for _, name := range []string{"", "cv_", "cv-approve", "cv_Approve", "cv_a b", "approve"} {
		if ValidToolName(name) {
			t.Fatalf("ValidToolName(%q) = true", name)
		}
	}
}

func TestValidateSpecialistsAcceptsDistinctDefinitions(t *testing.T) {
	m := Models{
		Specialists: []Specialist{
			// A large definition is valid: the runtime sets no size gate.
			{ID: "designer", Name: "设计师", Prompt: strings.Repeat("看组件。", 1<<17), Model: []string{"pi"}, Skills: []string{"/opt/skills/design.md"}, Tools: []string{"cv_done", "cv_exec"}},
			{ID: "auditor", Prompt: "先复现。"},
		},
		// The same definition may serve several roles.
		Bindings: map[string]string{"worker": "designer", "reviewer": "auditor", "lead": "auditor"},
	}
	if err := m.ValidateSpecialists(); err != nil {
		t.Fatalf("ValidateSpecialists: %v", err)
	}
}

func TestValidateSpecialistsAcceptsEmptyBindings(t *testing.T) {
	m := Models{Bindings: map[string]string{}}
	if err := m.ValidateSpecialists(); err != nil {
		t.Fatalf("ValidateSpecialists: %v", err)
	}
}

func TestModelsCommandResolvesSpecialistModel(t *testing.T) {
	m := Models{
		Lead:        []string{"lead-cli"},
		Worker:      []string{"worker-cli"},
		Reviewer:    []string{"reviewer-cli"},
		Specialists: []Specialist{{ID: "designer", Model: []string{"designer-cli"}}, {ID: "auditor"}},
		Bindings:    map[string]string{"lead": "designer", "worker": "auditor"},
	}
	cases := []struct {
		role string
		want []string
	}{
		{"lead", []string{"designer-cli"}},     // bound definition carries its own model
		{"worker", []string{"worker-cli"}},     // bound definition without a model keeps the role default
		{"reviewer", []string{"reviewer-cli"}}, // unbound role keeps its default
		{"ghost", nil},                         // unknown role has no command
	}
	for _, tc := range cases {
		if got := m.Command(tc.role); !slices.Equal(got, tc.want) {
			t.Fatalf("Command(%q) = %v, want %v", tc.role, got, tc.want)
		}
	}
}

func TestValidateSpecialistsRejectsConflicts(t *testing.T) {
	cases := []struct {
		name string
		m    Models
		want string
	}{
		{"duplicate", Models{Specialists: []Specialist{{ID: "a"}, {ID: "a"}}}, "more than once"},
		{"reserved", Models{Specialists: []Specialist{{ID: "reviewer"}}}, "invalid id"},
		{"unsafe", Models{Specialists: []Specialist{{ID: "bad id"}}}, "invalid id"},
		{"empty model arg", Models{Specialists: []Specialist{{ID: "a", Model: []string{"pi", ""}}}}, "empty model command argument"},
		{"empty skill path", Models{Specialists: []Specialist{{ID: "a", Skills: []string{""}}}}, "empty skill file path"},
		{"bad tool", Models{Specialists: []Specialist{{ID: "a", Tools: []string{"approve"}}}}, "invalid tool name"},
		{"unknown binding role", Models{Specialists: []Specialist{{ID: "a"}}, Bindings: map[string]string{"designer": "a"}}, `binding "designer": unknown role`},
		{"dangling binding", Models{Specialists: []Specialist{{ID: "a"}}, Bindings: map[string]string{"worker": "ghost"}}, `binding "worker": references undefined specialist "ghost"`},
	}
	for _, tc := range cases {
		err := tc.m.ValidateSpecialists()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want error containing %q", tc.name, err, tc.want)
		}
	}
}
