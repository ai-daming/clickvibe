package config

import (
	"slices"
	"strings"
	"testing"
)

func TestProtectedPathGlob(t *testing.T) {
	for _, tt := range []struct {
		pattern, name string
		match         bool
	}{
		{"AGENTS.md", "AGENTS.md", true},
		{"AGENTS.md", "docs/AGENTS.md", false},
		{"AGENTS.md", "agents.md", false},
		{"apps/*/config.?", "apps/api/config.y", true},
		{"apps/*/config.?", "apps/api/internal/config.y", false},
		{"apps/*/config.?", "outside/apps/api/config.y", false},
		{"apps/**/config.[jy]", "apps/config.j", true},
		{"apps/**/config.[jy]", "apps/api/internal/config.y", true},
		{"apps/**/config.[jy]", "apps/api/config.yaml", false},
		{"**/AGENTS.md", "AGENTS.md", true},
		{"**/AGENTS.md", "a/b/AGENTS.md", true},
		{"deploy/**", "deploy/run.sh", true},
		{"deploy/**", "deploy/staging/run.sh", true},
		{"deploy/**", "other/deploy/run.sh", false},
		{"a/**/b/**/c", "a/b/c", true},
		{"a/**/b/**/c", "a/x/b/y/z/c", true},
		{"a/**/b/**/c", "a/x/y/z/c", false},
		{`configs/\[literal\].json`, "configs/[literal].json", true},
		{"a**b/end", "ax/b/end", false},
	} {
		if err := validateProtectedPaths([]string{tt.pattern}); err != nil {
			t.Fatalf("rejecting %q: %v", tt.pattern, err)
		}
		if got := MatchProtectedPath(tt.pattern, tt.name); got != tt.match {
			t.Errorf("MatchProtectedPath(%q, %q) = %t, want %t", tt.pattern, tt.name, got, tt.match)
		}
	}
}

func TestProtectedPathsRejectMalformedPatterns(t *testing.T) {
	for _, pattern := range []string{"", " \t\n", "/root", "./root", "foo/../bar", "foo//bar", "foo/", "unmatched/[ab", "unmatched/seg*[", "different/[z-]", `unmatched/trailing\`} {
		if err := validateProtectedPaths([]string{"valid/**", pattern}); err == nil || !strings.Contains(err.Error(), "protected_paths[1]") {
			t.Errorf("pattern %q: expected indexed error, got %v", pattern, err)
		}
	}
}

func TestProtectedPathsFileOverlays(t *testing.T) {
	const document = `{
		"node_id":"test", "state_dir":"/tmp/clickvibe",
		"defaults":{"protected_paths":["core/**"]},
		"repos":[{"repo":"acme/inherit"}, {"repo":"acme/replace","protected_paths":["OWNERS"]},
		         {"repo":"acme/clear","protected_paths":[]}, {"repo":"acme/null","protected_paths":null}]
	}`
	cfg, err := Load(writeTempConfig(t, document))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range [][]string{{"core/**"}, {"OWNERS"}, {}, {"core/**"}} {
		if got := cfg.Repos[i].ProtectedPaths; !slices.Equal(got, want) {
			t.Errorf("repo %s paths = %v, want %v", cfg.Repos[i].Repo, got, want)
		}
	}
	repo, err := cfg.Repos[0].WithOverride([]byte(`{"merge_policy":"auto-if-green"}`))
	if err != nil || repo.MergePolicy != "auto-if-green" || !slices.Equal(repo.ProtectedPaths, []string{"core/**"}) {
		t.Fatalf("existing sparse override lost file settings: %+v, %v", repo, err)
	}
	if _, err := repo.WithOverride([]byte(`{"protected_paths":[]}`)); err == nil {
		t.Fatal("accepted protected_paths through the repo runtime override")
	}
}

func TestProtectedPathsLoadAndCapacityReloadValidation(t *testing.T) {
	for _, tt := range []struct {
		fields, location string
	}{
		{`"defaults":{"protected_paths":["not/[valid"]},"repos":[{"repo":"acme/clear","protected_paths":[]}]`, "defaults.protected_paths[0]"},
		{`"repos":[{"repo":"acme/invalid","protected_paths":[" \t"]}]`, "repos[0]"},
		{`"repos":[{"repo":"acme/invalid","protected_paths":"not-array"}]`, "repos"},
	} {
		path := writeTempConfig(t, `{"node_id":"n","state_dir":"/tmp/state","max_concurrent_tasks":6,`+tt.fields+"}")
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), tt.location) {
			t.Errorf("Load expected %s error, got %v", tt.location, err)
		}
		if got, err := ReloadCapacity(path); got != 0 || err == nil || !strings.Contains(err.Error(), "protected_paths") ||
			!strings.Contains(err.Error(), tt.location) {
			t.Errorf("ReloadCapacity expected %s error, got %d, %v", tt.location, got, err)
		}
	}

	for _, document := range []string{
		`{"max_concurrent_tasks":6,"defaults":{"protected_paths":["core/**"],"unrelated":19},"repos":[{"protected_paths":[],"merge_policy":42}]}`,
		`{"max_concurrent_tasks":6,"defaults":19,"repos":{"unrelated":true}}`,
	} {
		if got, err := ReloadCapacity(writeTempConfig(t, document)); err != nil || got != 6 {
			t.Errorf("legacy capacity-only input returned %d, %v", got, err)
		}
	}
}
