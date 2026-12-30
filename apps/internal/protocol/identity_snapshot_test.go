package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSnapshotFreezeDigestIsDeterministicAndSensitive(t *testing.T) {
	s := testSnapshot()
	frozen := s.Freeze()
	if frozen.Version == "" {
		t.Fatal("freeze left an empty version")
	}
	if again := s.Freeze(); again.Version != frozen.Version {
		t.Fatalf("digest not deterministic: %q vs %q", again.Version, frozen.Version)
	}
	if frozen.Version != SnapshotDigest(s) {
		t.Fatalf("Freeze version %q != SnapshotDigest %q", frozen.Version, SnapshotDigest(s))
	}
	// Any change that would alter a Team's judgment basis must yield a new
	// digest: prompt byte, tool order, identity order, model effort.
	mutations := []func(*IdentitySnapshot){
		func(s *IdentitySnapshot) { s.Identities[1].Prompt += "x" },
		func(s *IdentitySnapshot) {
			s.Identities[1].Tools = []string{"cv_done", "cv_team", "cv_talk", "cv_inbox"}
		},
		func(s *IdentitySnapshot) { s.Identities[0], s.Identities[1] = s.Identities[1], s.Identities[0] },
		func(s *IdentitySnapshot) { s.Identities[2].Model.Effort = "high" },
		func(s *IdentitySnapshot) { s.Identities[2].Description = "changed" },
		func(s *IdentitySnapshot) {
			s.Identities[1].Tools = append(s.Identities[1].Tools, "cv_exec")
		},
	}
	for i, mutate := range mutations {
		var m IdentitySnapshot
		if err := json.Unmarshal(mustJSON(t, s), &m); err != nil {
			t.Fatal(err)
		}
		mutate(&m)
		if d := SnapshotDigest(m); d == frozen.Version {
			t.Fatalf("mutation %d left the digest unchanged", i)
		}
	}
}

func TestSnapshotValidateAcceptsWellFormed(t *testing.T) {
	s := testSnapshot().Freeze()
	if err := s.Validate(); err != nil {
		t.Fatalf("valid snapshot refused: %v", err)
	}
}

func TestSnapshotValidateRefusesBadInputs(t *testing.T) {
	base := testSnapshot().Freeze()
	cases := []struct {
		name     string
		mutate   func(*IdentitySnapshot)
		wantErr  string
		refreeze bool // mutations other than the digest ones stay self-consistent
	}{
		{"missing digest", func(s *IdentitySnapshot) { s.Version = "" }, "missing content digest", false},
		{"digest mismatch", func(s *IdentitySnapshot) { s.Version = strings.Repeat("0", 64) }, "digest mismatch", false},
		{"no identities", func(s *IdentitySnapshot) { s.Identities = nil }, "no identities", true},
		{"duplicate id", func(s *IdentitySnapshot) { s.Identities = append(s.Identities, s.Identities[0]) }, "frozen more than once", true},
		{"invalid id", func(s *IdentitySnapshot) { s.Identities[0].ID = "../evil" }, "invalid id", true},
		{"empty name", func(s *IdentitySnapshot) { s.Identities[0].Name = " " }, "name is empty", true},
		{"unknown role", func(s *IdentitySnapshot) { s.Identities[0].Role = "boss" }, "unknown role", true},
		{"bad model", func(s *IdentitySnapshot) { s.Identities[2].Model.Effort = "High" }, "invalid effort", true},
		{"missing lead", func(s *IdentitySnapshot) { s.Identities = s.Identities[1:] }, "no lead identity", true},
		{"missing reviewer", func(s *IdentitySnapshot) { s.Identities = s.Identities[:2] }, "no reviewer identity", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s IdentitySnapshot
			if err := json.Unmarshal(mustJSON(t, base), &s); err != nil {
				t.Fatal(err)
			}
			tc.mutate(&s)
			if tc.refreeze {
				s = s.Freeze()
			}
			err := s.Validate()
			if err == nil {
				t.Fatal("invalid snapshot accepted")
			}
			if !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), ErrSnapshotInvalid.Error()) {
				t.Fatalf("error %q lacks %q / %v", err, tc.wantErr, ErrSnapshotInvalid)
			}
		})
	}
}

func TestSnapshotValidateRoleTools(t *testing.T) {
	freeze := func(s IdentitySnapshot) IdentitySnapshot { return s.Freeze() }
	// nil tools: inherit the role's full set.
	s := testSnapshot()
	s.Identities[1].Tools = nil
	if err := freeze(s).Validate(); err != nil {
		t.Fatalf("nil tools refused: %v", err)
	}
	// explicit empty: preserved on the wire, accepted by the shared rule
	// (the Runner treats it as no narrowing for formal handoffs).
	s.Identities[1].Tools = []string{}
	if err := freeze(s).Validate(); err != nil {
		t.Fatalf("explicit empty tools refused: %v", err)
	}
	// narrowing within the ceiling is fine.
	s.Identities[1].Tools = []string{"cv_team", "cv_talk", "cv_inbox", "cv_done", "cv_exec"}
	if err := freeze(s).Validate(); err != nil {
		t.Fatalf("valid narrowing refused: %v", err)
	}
	// removing a required tool is refused.
	s.Identities[1].Tools = []string{"cv_team", "cv_talk", "cv_inbox"}
	if err := freeze(s).Validate(); err == nil || !strings.Contains(err.Error(), "cv_done") {
		t.Fatalf("required-tool removal not refused: %v", err)
	}
	// granting beyond the role's ceiling is refused.
	s.Identities[1].Tools = []string{"cv_team", "cv_talk", "cv_inbox", "cv_done", "cv_comment"}
	if err := freeze(s).Validate(); err == nil || !strings.Contains(err.Error(), "cv_comment") {
		t.Fatalf("beyond-ceiling grant not refused: %v", err)
	}
	// malformed tool name is refused.
	s.Identities[1].Tools = []string{"cv_team", "cv_talk", "cv_inbox", "cv_done", "shell"}
	if err := freeze(s).Validate(); err == nil || !strings.Contains(err.Error(), "invalid tool name") {
		t.Fatalf("malformed tool name not refused: %v", err)
	}
}

func TestIdentityRoleOfferedToolsMatchesServerCatalogShape(t *testing.T) {
	offered := IdentityRoleOfferedTools(IdentityRoleWorker)
	for _, want := range []string{"cv_team", "cv_talk", "cv_inbox", "cv_done", "cv_board_read", "cv_board_post", "cv_exec", "cv_sync"} {
		if len(offered) == 0 {
			t.Fatal("worker offered set empty")
		}
		found := false
		for _, got := range offered {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("worker offered set lacks %q: %v", want, offered)
		}
	}
	if got := IdentityRoleOfferedTools(IdentityRoleWorker); len(got) != len(offered) {
		t.Fatal("offered set not stable")
	}
	for _, name := range IdentityRoleOfferedTools(IdentityRoleLead) {
		if name == "cv_comment" {
			continue
		}
	}
	// cv_comment is lead-only.
	for _, role := range []IdentityRole{IdentityRoleWorker, IdentityRoleReviewer} {
		for _, name := range IdentityRoleOfferedTools(role) {
			if name == "cv_comment" {
				t.Fatalf("%s offered lead-only cv_comment", role)
			}
		}
	}
	if IdentityRoleOfferedTools("boss") != nil {
		t.Fatal("unknown role returned tools")
	}
	if got := IdentityRoleRequiredTools(IdentityRoleWorker); len(got) == 0 || got[0] != "cv_team" {
		t.Fatalf("worker required floor wrong: %v", got)
	}
}

func TestJobIdentitySnapshotWireCompat(t *testing.T) {
	// Absent field decodes as nil: an old Server's Job stays untouched.
	var legacy Job
	if err := json.Unmarshal([]byte(`{"claim":"x"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.IdentitySnapshot != nil {
		t.Fatal("absent identity_snapshot decoded non-nil")
	}
	out, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "identity_snapshot") {
		t.Fatalf("nil snapshot not omitted: %s", out)
	}

	// Present field round-trips with nil vs explicit empty Tools preserved.
	frozen := testSnapshot().Freeze()
	job := Job{IdentitySnapshot: &frozen}
	b := mustJSON(t, *job.IdentitySnapshot)
	var back IdentitySnapshot
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Identities[1].Tools == nil || len(back.Identities[1].Tools) != 0 {
		t.Fatalf("explicit empty tools lost: %#v", back.Identities[1].Tools)
	}
	if back.Identities[2].Tools != nil {
		t.Fatalf("nil tools not preserved: %#v", back.Identities[2].Tools)
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("round-tripped snapshot no longer valid: %v", err)
	}
}

// testSnapshot returns an unfrozen snapshot covering the three base roles:
// the default lead/worker/reviewer convention, one custom worker identity,
// a resolved model with effort, nil tools inheriting the role set, and an
// explicit empty whitelist demonstrating the narrowing contract.
func TestSnapshotValidateCanonicalIdentitiesAndConcreteModel(t *testing.T) {
	load := func(t *testing.T, mutate func(*IdentitySnapshot)) IdentitySnapshot {
		t.Helper()
		var s IdentitySnapshot
		if err := json.Unmarshal(mustJSON(t, testSnapshot()), &s); err != nil {
			t.Fatal(err)
		}
		mutate(&s)
		return s.Freeze()
	}

	// Custom identities sharing a base role stay valid: a second worker
	// alongside the canonical worker is the documented shape.
	s := load(t, func(s *IdentitySnapshot) {
		s.Identities = append(s.Identities, FrozenIdentity{ID: "ops", Name: "运维", Role: IdentityRoleWorker})
	})
	if err := s.Validate(); err != nil {
		t.Fatalf("custom same-role identity refused: %v", err)
	}

	// Wrong canonical role pair: an ID reserved for a base role must carry
	// exactly that role.
	cases := []struct {
		name    string
		mutate  func(*IdentitySnapshot)
		wantErr string
	}{
		{"lead as worker", func(s *IdentitySnapshot) { s.Identities[0].Role = IdentityRoleWorker }, "canonical identity \"lead\" must carry the lead role"},
		{"worker as reviewer", func(s *IdentitySnapshot) { s.Identities[1].Role = IdentityRoleReviewer }, "canonical identity \"worker\" must carry the worker role"},
		{"reviewer as lead", func(s *IdentitySnapshot) { s.Identities[2].Role = IdentityRoleLead }, "canonical identity \"reviewer\" must carry the reviewer role"},
		// A role must not be covered by a custom identity alone: the canonical
		// member itself is required.
		{"custom substitute", func(s *IdentitySnapshot) {
			s.Identities[0].ID = "chief"
			s.Identities = append(s.Identities, FrozenIdentity{ID: "boss", Name: "老板", Role: IdentityRoleLead})
		}, "no lead identity"},
		// A frozen model preference is resolved: concrete CLI and model,
		// effort optional. Partial preferences are accepted only by the
		// catalog's Normalize, never in a snapshot.
		{"model without cli", func(s *IdentitySnapshot) { s.Identities[2].Model.CLI = " " }, "frozen model must be concrete"},
		{"model without model", func(s *IdentitySnapshot) { s.Identities[2].Model.Model = "" }, "frozen model must be concrete"},
		{"model without effort ok", func(s *IdentitySnapshot) { s.Identities[2].Model.Effort = "" }, ""},
		{"nil model ok", func(s *IdentitySnapshot) { s.Identities[2].Model = nil }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := load(t, tc.mutate)
			err := s.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("valid snapshot refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), ErrSnapshotInvalid.Error()) {
				t.Fatalf("error %q lacks %q / %v", err, tc.wantErr, ErrSnapshotInvalid)
			}
		})
	}

	// IdentityModel.Normalize itself still accepts partial preferences:
	// inheritance is a catalog-layer concept and stays unchanged.
	for _, m := range []IdentityModel{
		{Model: "glm-5.3"},
		{CLI: IdentityCLIPi},
		{Effort: "high"},
	} {
		if _, err := m.Normalize(); err != nil {
			t.Fatalf("Normalize refused partial preference %+v: %v", m, err)
		}
	}
}

func testSnapshot() IdentitySnapshot {
	effort := "medium"
	return IdentitySnapshot{
		Identities: []FrozenIdentity{
			{ID: "lead", Name: "统筹者", Role: IdentityRoleLead},
			{ID: "worker", Name: "工程师", Role: IdentityRoleWorker,
				Prompt: "## 专业指导\n\n展开后的层 2 全文，含已挂载片段。", Tools: []string{}},
			{ID: "reviewer", Name: "评审者", Role: IdentityRoleReviewer,
				Model: &IdentityModel{CLI: IdentityCLIPi, Model: "glm-5.3", Effort: effort}},
			{ID: "video-editor", Name: "视频剪辑", Description: "内容创作", Role: IdentityRoleWorker,
				Prompt: "自定义层 2", Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}},
		},
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
