package protocol

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestJobResumeUnavailableReasonJSON(t *testing.T) {
	const reason = "没有已归档的就绪回执"
	for _, tc := range []struct {
		name   string
		input  string
		reason string
	}{
		{name: "legacy dispatch", input: `{"head":"48402809"}`},
		{name: "reason provided", input: `{"head":"48402809","resume_unavailable_reason":"` + reason + `"}`, reason: reason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var job Job
			if err := json.Unmarshal([]byte(tc.input), &job); err != nil {
				t.Fatal(err)
			}
			if job.ResumeUnavailableReason != tc.reason {
				t.Fatalf("decoded reason = %q, want %q", job.ResumeUnavailableReason, tc.reason)
			}
			encoded, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			got := fields["resume_unavailable_reason"]
			if tc.reason == "" {
				if got != nil {
					t.Fatalf("empty reason must be omitted, got %s", got)
				}
				return
			}
			want, err := json.Marshal(tc.reason)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("encoded reason = %s, want %s", got, want)
			}
		})
	}
}

func TestValidID(t *testing.T) {
	for _, id := range []string{"designer", "ui-1", "a.b_c-d", "A9_"} {
		if !ValidID(id) {
			t.Fatalf("ValidID(%q) = false", id)
		}
	}
	for _, id := range []string{"", ".", "..", "lead", "review", "reviewer", "team", "system", "all", "has space", "slash/ed", "emoji🙂", strings.Repeat("a", 65)} {
		if ValidID(id) {
			t.Fatalf("ValidID(%q) = true", id)
		}
	}
}

func TestEventMentionsJSON(t *testing.T) {
	plain, err := json.Marshal(Event{Kind: "message", To: "all", Text: "fyi"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "mentions") {
		t.Fatalf("empty mentions must be omitted: %s", plain)
	}
	grouped, err := json.Marshal(Event{Kind: "message", To: "all", Text: "fyi", Mentions: []string{"lead", "rev"}})
	if err != nil {
		t.Fatal(err)
	}
	var got Event
	if err := json.Unmarshal(grouped, &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Mentions, []string{"lead", "rev"}) {
		t.Fatalf("mentions round trip = %v", got.Mentions)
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

func TestBoardTopicRequestJSON(t *testing.T) {
	var omitted BoardTopicRequest
	if err := json.Unmarshal([]byte(`{"project":"alpha","text":"open topic"}`), &omitted); err != nil {
		t.Fatal(err)
	}
	if omitted.Project != "alpha" || omitted.Text != "open topic" || omitted.TTLHours != nil {
		t.Fatalf("omitted ttl_hours = %+v, want nil", omitted)
	}
	zero := 0.0
	var explicitZero BoardTopicRequest
	if err := json.Unmarshal([]byte(`{"project":"alpha","text":"x","ttl_hours":0}`), &explicitZero); err != nil {
		t.Fatal(err)
	}
	if explicitZero.TTLHours == nil || *explicitZero.TTLHours != zero {
		t.Fatalf("explicit zero ttl_hours = %v, want non-nil 0", explicitZero.TTLHours)
	}
	encoded, err := json.Marshal(explicitZero)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"ttl_hours":0`) {
		t.Fatalf("explicit zero ttl_hours must be encoded: %s", encoded)
	}
	encoded, err = json.Marshal(omitted)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "ttl_hours") {
		t.Fatalf("omitted ttl_hours must stay omitted: %s", encoded)
	}
}

func TestPostPinExpiresAtAndHumanDisplay(t *testing.T) {
	post := Post{BoardRequest: BoardRequest{Role: "human"}}
	encoded, err := json.Marshal(post)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "pin_expires_at") {
		t.Fatalf("empty pin_expires_at must be omitted: %s", encoded)
	}
	post.PinExpiresAt = "2026-12-27T12:00:00Z"
	encoded, err = json.Marshal(post)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Post
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.PinExpiresAt != post.PinExpiresAt {
		t.Fatalf("pin_expires_at round trip = %q, want %q", decoded.PinExpiresAt, post.PinExpiresAt)
	}
	if got := post.DisplayAuthor(); got != "human" {
		t.Fatalf("human DisplayAuthor = %q, want human", got)
	}
	post.AuthorDisplay = "管理员"
	if got := post.DisplayAuthor(); got != "管理员" {
		t.Fatalf("captured DisplayAuthor = %q", got)
	}
}
