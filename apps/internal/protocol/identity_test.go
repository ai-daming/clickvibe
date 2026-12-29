package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func boolPtr(b bool) *bool { return &b }

func TestValidIdentityRoleSingle(t *testing.T) {
	for _, r := range []IdentityRole{IdentityRoleLead, IdentityRoleWorker, IdentityRoleReviewer} {
		if !ValidIdentityRole(r) {
			t.Errorf("role %q must be valid", r)
		}
	}
	for _, r := range []IdentityRole{"", "Lead", "admin", "owner", "coordinator"} {
		if ValidIdentityRole(r) {
			t.Errorf("role %q must be invalid", r)
		}
	}
}

func TestBaseIdentityIDsAlwaysValid(t *testing.T) {
	// The three base identities exist forever and their IDs must pass
	// ValidIdentityID even though "lead"/"reviewer" are reserved participant
	// names elsewhere on the wire.
	for _, id := range BaseIdentityIDs {
		if !IsBaseIdentityID(id) || !ValidIdentityID(id) {
			t.Errorf("base identity id %q must be valid", id)
		}
	}
	for _, id := range []string{"review", "team", "system", "all", "", ".", "..", strings.Repeat("a", 65)} {
		if ValidIdentityID(id) {
			t.Errorf("identity id %q must be invalid", id)
		}
	}
	if !ValidIdentityID("design-reviewer") || !ValidIdentityID("ui_qa.v2") {
		t.Error("custom identity IDs in ValidID shape must pass")
	}
}

func TestNormalizeIdentityInputHappyPath(t *testing.T) {
	out, err := NormalizeIdentityInput(TeamIdentity{
		ID:          "integrator",
		Name:        "  整合者  ",
		Description: " merges worker outputs ",
		Role:        IdentityRoleWorker,
		Prompt:      "integrate carefully",
		SnippetIDs:  []string{"go-test-discipline", "go-test-discipline", "web-browser-qa"},
		Model:       &IdentityModel{CLI: IdentityCLIPi, Model: "m1", Effort: "high"},
		Tools:       []string{"cv_read", "cv_edit"},
		Enabled:     boolPtr(false),
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if out.Name != "整合者" || out.Description != "merges worker outputs" {
		t.Errorf("display fields not trimmed: %q %q", out.Name, out.Description)
	}
	if len(out.SnippetIDs) != 2 || out.SnippetIDs[0] != "go-test-discipline" || out.SnippetIDs[1] != "web-browser-qa" {
		t.Errorf("snippet IDs not deduped in order: %v", out.SnippetIDs)
	}
	if out.Model == nil || out.Model.CLI != IdentityCLIPi || out.Model.Effort != "high" {
		t.Errorf("model preference lost: %+v", out.Model)
	}
	if out.EnabledOrTrue() {
		t.Error("explicit disabled identity reported as enabled")
	}
}

func TestNormalizeIdentityInputRejections(t *testing.T) {
	cases := []struct {
		name string
		in   TeamIdentity
	}{
		{"reserved id", TeamIdentity{ID: "review", Name: "x", Role: IdentityRoleWorker}},
		{"empty name", TeamIdentity{ID: "a", Name: "   ", Role: IdentityRoleWorker}},
		{"unknown role", TeamIdentity{ID: "a", Name: "x", Role: "admin"}},
		{"empty role", TeamIdentity{ID: "a", Name: "x"}},
		{"bad snippet ref", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, SnippetIDs: []string{"bad id!"}}},
		{"bad tool", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Tools: []string{"read"}}},
		{"bad cli", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Model: &IdentityModel{CLI: "/bin/bash"}}},
		{"bad cli space", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Model: &IdentityModel{CLI: "claude code"}}},
		{"bad effort", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Model: &IdentityModel{Effort: "Maximum!"}}},
		{"bad effort space", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Model: &IdentityModel{Effort: "max effort"}}},
		{"bad model space", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Model: &IdentityModel{Model: "gpt 5"}}},
		{"bad model empty part", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Model: &IdentityModel{Model: "provider/"}}},
		{"bad model two slashes", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Model: &IdentityModel{Model: "a/b/c"}}},
		{"bad model leading hyphen", TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Model: &IdentityModel{Model: "-gpt"}}},
	}
	for _, c := range cases {
		_, err := NormalizeIdentityInput(c.in)
		if err == nil {
			t.Errorf("%s: expected rejection", c.name)
			continue
		}
		if !strings.Contains(err.Error(), ErrIdentityInvalid.Error()) {
			t.Errorf("%s: error must wrap ErrIdentityInvalid, got %v", c.name, err)
		}
	}
}

func TestToolsNilVsExplicitEmptyOnWire(t *testing.T) {
	// nil Tools keeps the role's full set; an explicit empty whitelist is a
	// deliberate "no tools" narrowing. The wire must distinguish the two.
	full, _ := NormalizeIdentityInput(TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker})
	fullJSON, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fullJSON), `"tools":null`) {
		t.Errorf("nil tools must marshal as null, got %s", fullJSON)
	}
	none := TeamIdentity{ID: "b", Name: "x", Role: IdentityRoleWorker, Tools: []string{}}
	noneJSON, err := json.Marshal(none)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(noneJSON), `"tools":[]`) {
		t.Errorf("explicit empty whitelist must marshal as [], got %s", noneJSON)
	}
	var back TeamIdentity
	if err := json.Unmarshal(fullJSON, &back); err != nil {
		t.Fatal(err)
	}
	if back.Tools != nil {
		t.Errorf("nil tools did not survive the round trip: %v", back.Tools)
	}
	if err := json.Unmarshal(noneJSON, &back); err != nil {
		t.Fatal(err)
	}
	if back.Tools == nil || len(back.Tools) != 0 {
		t.Errorf("explicit empty whitelist did not survive the round trip: %v", back.Tools)
	}
}

func TestNormalizePreservesExplicitEmptyToolsAcrossPersistence(t *testing.T) {
	// The bug: NormalizeIdentityInput appended into a nil slice, so an
	// explicit empty Tools whitelist ("narrow to no tools") collapsed to nil
	// ("inherit the role's full set") the moment an identity was written.
	// The distinction must survive normalization AND a persistence-style JSON
	// round trip (store as a generic document, reload into the type).
	for _, in := range []TeamIdentity{
		{ID: "a", Name: "x", Role: IdentityRoleWorker, Tools: []string{}},
		{ID: "a", Name: "x", Role: IdentityRoleWorker, Tools: []string{"cv_team", "cv_talk"}},
		{ID: "a", Name: "x", Role: IdentityRoleWorker},
	} {
		out, err := NormalizeIdentityInput(in)
		if err != nil {
			t.Fatalf("normalize %#v: %v", in.Tools, err)
		}
		if in.Tools != nil && out.Tools == nil {
			t.Fatalf("explicit tools %#v lost their non-nil-ness in normalization: got nil", in.Tools)
		}
		if in.Tools == nil && out.Tools != nil {
			t.Fatalf("nil tools must stay nil (inherit), got %#v", out.Tools)
		}
		if len(out.Tools) != len(in.Tools) {
			t.Fatalf("tools length changed: in %#v out %#v", in.Tools, out.Tools)
		}
		// Persistence-style round trip: marshal, decode into a generic
		// document (what a JSON file store holds), re-marshal, decode back.
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		stored, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var back TeamIdentity
		if err := json.Unmarshal(stored, &back); err != nil {
			t.Fatal(err)
		}
		if in.Tools == nil {
			if back.Tools != nil {
				t.Errorf("nil tools did not survive persistence: %#v (json %s)", back.Tools, stored)
			}
			continue
		}
		if back.Tools == nil || len(back.Tools) != len(in.Tools) {
			t.Errorf("explicit tools %#v did not survive persistence: %#v (json %s)", in.Tools, back.Tools, stored)
		}
	}
}

func TestNormalizeIdentityInputDoesNotAliasInput(t *testing.T) {
	in := TeamIdentity{ID: "a", Name: "x", Role: IdentityRoleWorker, Tools: []string{"cv_team"}, Model: &IdentityModel{CLI: IdentityCLICodex}}
	out, err := NormalizeIdentityInput(in)
	if err != nil {
		t.Fatal(err)
	}
	out.Tools[0] = "cv_talk"
	out.Model.CLI = IdentityCLIClaude
	if in.Tools[0] != "cv_team" || in.Model.CLI != IdentityCLICodex {
		t.Errorf("normalized output aliases the caller's input: %#v %+v", in.Tools, in.Model)
	}
}

func TestIdentityModelGrammarAcceptsRepoEvidencedIdentifiers(t *testing.T) {
	// Real identifiers seen in the repository: bare model names, dated names,
	// provider/model (team/fallback.go modelLabel; Pi provider/id), and CLI
	// names beyond the three canonical ones (a wrapper CLI). None of these may
	// be refused by an invented enumeration.
	for _, m := range []IdentityModel{
		{CLI: IdentityCLICodex, Model: "gpt-5.4", Effort: "high"},
		{CLI: IdentityCLIClaude, Model: "claude-sonnet-4-6", Effort: "low"},
		{CLI: IdentityCLIClaude, Model: "claude-sonnet-4-5-20250929"},
		{CLI: IdentityCLIClaude, Model: "glm-5.3"},
		{CLI: IdentityCLIPi, Model: "zai-coding-cn/glm-5.3", Effort: "medium"},
		{CLI: IdentityCLIPi, Model: "anthropic/claude-opus-4-6", Effort: "xhigh"},
		{CLI: IdentityCLIPi, Model: "sonnet"},
		{CLI: "claude-wrapper", Model: "m1", Effort: "minimal"},
		{CLI: "codex.cmd", Model: "m1"},
		{},
	} {
		if _, err := m.Normalize(); err != nil {
			t.Errorf("well-formed model %+v refused: %v", m, err)
		}
	}
	for _, m := range []IdentityModel{
		{CLI: "Claude"}, // uppercase start
		{CLI: "-claude"},
		{CLI: "claude code"},
		{CLI: "/bin/claude"},
		{Model: "gpt 5"},
		{Model: "provider/"},
		{Model: "/model"},
		{Model: "a/b/c"},
		{Model: "-gpt"},
		{Model: "gpt-5\n5"}, // interior control/whitespace is refused (outer trimming is fine)
		{Model: strings.Repeat("a", 129)},
		{Effort: "High"},
		{Effort: "max effort"},
		{Effort: "1high"},
	} {
		if _, err := m.Normalize(); err == nil {
			t.Errorf("malformed model %+v accepted", m)
		}
	}
}

func TestIdentityPreviewRequestValidate(t *testing.T) {
	ok := IdentityPreviewRequest{ID: "worker"}
	if err := ok.Validate(); err != nil {
		t.Errorf("absent preview role must be valid (defaults to the identity's own role): %v", err)
	}
	for _, r := range []IdentityRole{IdentityRoleLead, IdentityRoleWorker, IdentityRoleReviewer} {
		req := IdentityPreviewRequest{ID: "integrator", PreviewRole: r}
		if err := req.Validate(); err != nil {
			t.Errorf("valid simulated role %q refused: %v", r, err)
		}
	}
	bad := IdentityPreviewRequest{ID: "integrator", PreviewRole: "admin"}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), ErrIdentityInvalid.Error()) {
		t.Errorf("explicitly invalid preview role must be refused with ErrIdentityInvalid, got %v", err)
	}
	badID := IdentityPreviewRequest{ID: "review"}
	if err := badID.Validate(); err == nil || !strings.Contains(err.Error(), ErrIdentityInvalid.Error()) {
		t.Errorf("invalid identity id must be refused with ErrIdentityInvalid, got %v", err)
	}
}

func TestNormalizeIdentityOverlay(t *testing.T) {
	out, err := NormalizeIdentityOverlay(IdentityOverlay{SnippetIDsAppend: []string{"b", "a", "b"}})
	if err != nil {
		t.Fatalf("append overlay: %v", err)
	}
	if out.Mode != IdentityOverlayAppend {
		t.Errorf("empty mode must canonicalize to append, got %q", out.Mode)
	}
	if len(out.SnippetIDsAppend) != 2 || out.SnippetIDsAppend[0] != "b" || out.SnippetIDsAppend[1] != "a" {
		t.Errorf("append snippet refs not deduped first-seen: %v", out.SnippetIDsAppend)
	}
	out, err = NormalizeIdentityOverlay(IdentityOverlay{Mode: IdentityOverlayOverride, Prompt: "own", SnippetIDs: []string{"s1", "s1", "s2"}})
	if err != nil {
		t.Fatalf("override overlay: %v", err)
	}
	if len(out.SnippetIDs) != 2 || out.SnippetIDs[0] != "s1" || out.SnippetIDs[1] != "s2" {
		t.Errorf("override snippet refs not deduped first-seen: %v", out.SnippetIDs)
	}
	// Mixing fields of the other mode is refused, never silently dropped.
	if _, err := NormalizeIdentityOverlay(IdentityOverlay{PromptAppend: "a", Prompt: "b"}); err == nil {
		t.Error("append overlay with override prompt must be refused")
	}
	if _, err := NormalizeIdentityOverlay(IdentityOverlay{Mode: "fork"}); err == nil {
		t.Error("unknown mode must be refused")
	}
	if _, err := NormalizeIdentityOverlay(IdentityOverlay{SnippetIDsAppend: []string{"no good"}}); err == nil {
		t.Error("invalid snippet ref must be refused")
	}
}

func TestIdentityOverlayModelAndTools(t *testing.T) {
	// Per-project Model edits the base preference (per field: an empty
	// sub-field still inherits) and Tools narrows the base tool set; both
	// apply in append and override modes alike, and Tools keeps nil (inherit)
	// vs explicit empty (narrow to nothing) across normalization and a
	// persistence-style JSON round trip.
	for _, o := range []IdentityOverlay{
		{Mode: IdentityOverlayAppend, PromptAppend: "+go", Model: &IdentityModel{CLI: IdentityCLIPi, Effort: "high"}},
		{Mode: IdentityOverlayOverride, Prompt: "own", Model: &IdentityModel{Model: "zai-coding-cn/glm-5.3"}},
	} {
		out, err := NormalizeIdentityOverlay(o)
		if err != nil {
			t.Fatalf("overlay with model %+v refused: %v", o, err)
		}
		if out.Model == nil || out.Model.CLI != o.Model.CLI || out.Model.Model != o.Model.Model || out.Model.Effort != o.Model.Effort {
			t.Errorf("overlay model not carried: %+v", out.Model)
		}
	}
	if _, err := NormalizeIdentityOverlay(IdentityOverlay{Model: &IdentityModel{Effort: "Max Effort"}}); err == nil {
		t.Error("malformed overlay model must be refused")
	}
	if _, err := NormalizeIdentityOverlay(IdentityOverlay{Tools: []string{"read"}}); err == nil {
		t.Error("malformed overlay tool name must be refused")
	}
	for _, in := range []IdentityOverlay{
		{Tools: []string{}},
		{Tools: []string{"cv_team", "cv_talk"}},
		{},
	} {
		out, err := NormalizeIdentityOverlay(in)
		if err != nil {
			t.Fatalf("normalize overlay %#v: %v", in.Tools, err)
		}
		if in.Tools != nil && out.Tools == nil {
			t.Fatalf("explicit overlay tools %#v collapsed to nil", in.Tools)
		}
		if in.Tools == nil && out.Tools != nil {
			t.Fatalf("nil overlay tools must stay nil, got %#v", out.Tools)
		}
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		stored, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var back IdentityOverlay
		if err := json.Unmarshal(stored, &back); err != nil {
			t.Fatal(err)
		}
		if in.Tools == nil {
			if back.Tools != nil {
				t.Errorf("nil overlay tools did not survive persistence: %#v (%s)", back.Tools, stored)
			}
			continue
		}
		if back.Tools == nil || len(back.Tools) != len(in.Tools) {
			t.Errorf("explicit overlay tools %#v did not survive persistence: %#v (%s)", in.Tools, back.Tools, stored)
		}
	}
	in := IdentityOverlay{Model: &IdentityModel{CLI: IdentityCLICodex}, Tools: []string{"cv_team"}}
	out, err := NormalizeIdentityOverlay(in)
	if err != nil {
		t.Fatal(err)
	}
	out.Model.CLI = IdentityCLIClaude
	out.Tools[0] = "cv_talk"
	if in.Model.CLI != IdentityCLICodex || in.Tools[0] != "cv_team" {
		t.Errorf("normalized overlay aliases the caller's input: %+v %#v", in.Model, in.Tools)
	}
}

func TestEnabledTriState(t *testing.T) {
	var absent TeamIdentity
	if err := json.Unmarshal([]byte(`{"id":"lead","name":"x","role":"lead"}`), &absent); err != nil {
		t.Fatal(err)
	}
	if !absent.EnabledOrTrue() {
		t.Error("absent enabled must mean enabled")
	}
	var off TeamIdentity
	if err := json.Unmarshal([]byte(`{"id":"lead","name":"x","role":"lead","enabled":false}`), &off); err != nil {
		t.Fatal(err)
	}
	if off.EnabledOrTrue() {
		t.Error("explicit false must mean disabled")
	}
}

func TestLegacyProfileIDCarriesOver(t *testing.T) {
	// A legacy WorkerProfiles entry maps to a worker-scope identity whose ID
	// is exactly the old Profile.ID, so log and board attribution stay
	// continuous.
	p := Profile{ID: "yinwm", Name: "老王", Description: "后端"}
	id, err := LegacyProfileIdentity(p)
	if err != nil {
		t.Fatalf("legacy mapping: %v", err)
	}
	if id.ID != "yinwm" || id.Name != "老王" || id.Description != "后端" {
		t.Errorf("legacy fields not carried: %+v", id)
	}
	if id.Role != IdentityRoleWorker {
		t.Errorf("legacy profile must map to worker scope, got %q", id.Role)
	}
	if !id.EnabledOrTrue() {
		t.Error("mapped legacy identity must be enabled")
	}
	var bad Profile
	_, err = LegacyProfileIdentity(bad)
	if err == nil {
		t.Error("empty legacy profile ID must be refused")
	}
}

func TestValidateIdentityOverlayModes(t *testing.T) {
	appendOnly := IdentityOverlay{PromptAppend: "extra", SnippetIDsAppend: []string{"go-test-discipline"}}
	if err := ValidateIdentityOverlay(appendOnly); err != nil {
		t.Errorf("append overlay: %v", err)
	}
	mixed := IdentityOverlay{Mode: IdentityOverlayAppend, PromptAppend: "a", Prompt: "b"}
	if err := ValidateIdentityOverlay(mixed); err == nil {
		t.Error("append overlay must not set override fields")
	}
	clone := IdentityOverlay{Mode: IdentityOverlayOverride, Prompt: "own", SnippetIDs: []string{"s1"}}
	if err := ValidateIdentityOverlay(clone); err != nil {
		t.Errorf("override overlay: %v", err)
	}
	mixedOverride := IdentityOverlay{Mode: IdentityOverlayOverride, Prompt: "own", SnippetIDsAppend: []string{"s1"}}
	if err := ValidateIdentityOverlay(mixedOverride); err == nil {
		t.Error("override overlay must not set append fields")
	}
	badMode := IdentityOverlay{Mode: "fork"}
	if err := ValidateIdentityOverlay(badMode); err == nil {
		t.Error("unknown overlay mode must be refused")
	}
	badRef := IdentityOverlay{SnippetIDsAppend: []string{"no good"}}
	if err := ValidateIdentityOverlay(badRef); err == nil {
		t.Error("invalid snippet reference must be refused")
	}
	if !(IdentityOverlay{}).EnabledOrTrue() {
		t.Error("absent overlay enabled must mean enabled")
	}
}

func TestPreviewRequestEffectiveRole(t *testing.T) {
	worker := TeamIdentity{ID: "w", Name: "x", Role: IdentityRoleWorker}
	req := IdentityPreviewRequest{ID: "w"}
	if got := req.EffectiveRole(worker); got != IdentityRoleWorker {
		t.Errorf("default preview role must be the identity's own, got %q", got)
	}
	req.PreviewRole = IdentityRoleReviewer
	if got := req.EffectiveRole(worker); got != IdentityRoleReviewer {
		t.Errorf("simulated role must win, got %q", got)
	}
	req.PreviewRole = "bogus"
	if got := req.EffectiveRole(worker); got != IdentityRoleWorker {
		t.Errorf("invalid simulation must fall back to own role, got %q", got)
	}
}

func TestPreviewSegmentKindOrderContract(t *testing.T) {
	// The preview response's segments follow one fixed order: the layer-1
	// base first, then layer-2 guidance (global → project override/append;
	// a local project identity has only its own segment), then mounted
	// snippets in mount order, then the notice. This test pins the kind
	// vocabulary and the canonical sequence so the composition wave and the
	// Server API cannot disagree.
	order := []string{
		PreviewSegmentBase,
		PreviewSegmentGlobal,
		PreviewSegmentProjectOverride,
		PreviewSegmentProjectAppend,
		PreviewSegmentSnippet,
		PreviewSegmentNotice,
	}
	seen := make(map[string]int, len(order))
	for i, k := range order {
		if seen[k] != 0 {
			t.Fatalf("segment kind %q repeated in the canonical order", k)
		}
		seen[k] = i + 1
	}
	if len(seen) != 6 {
		t.Fatalf("expected 6 segment kinds, got %d", len(seen))
	}
	resp := IdentityPreviewResponse{
		ID:      "w",
		Role:    IdentityRoleWorker,
		Enabled: true,
		Segments: []PreviewSegment{
			{Kind: PreviewSegmentBase, Body: "layer-1 invariants"},
			{Kind: PreviewSegmentGlobal, Body: "global guidance"},
			{Kind: PreviewSegmentProjectAppend, Body: "project extra"},
			{Kind: PreviewSegmentSnippet, Source: "go-test-discipline", Body: "snippet text"},
			{Kind: PreviewSegmentNotice, Body: "guidance never changes authorization"},
		},
	}
	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var back IdentityPreviewResponse
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Segments) != len(resp.Segments) || back.Segments[0].Kind != PreviewSegmentBase || back.Segments[3].Source != "go-test-discipline" {
		t.Errorf("preview segments did not survive the round trip: %+v", back.Segments)
	}
}
