package config

import (
	"slices"
	"strings"
	"testing"
)

func TestProtectedBranchGlob(t *testing.T) {
	for _, tt := range []struct {
		pattern, branch string
		want            bool
	}{
		{"main", "main", true},
		{"main", "Main", false},
		{"main", "main-next", false},
		{"main", "refs/heads/main", false},
		{"release/*", "release/v1", true},
		{"release/*", "release", false},
		{"release/*", "release/2026/v1", false},
		{"release/*", "feature/release/v1", false},
		{"release/**/v[12]", "release/v2", true},
		{"release/**/v[12]", "release/2026/v2", true},
		{"release/**/v[12]", "release/2026/v3", false},
		{"**", "", false},
	} {
		if err := validateProtectedBranches([]string{tt.pattern}); err != nil {
			t.Fatalf("valid pattern %q was rejected: %v", tt.pattern, err)
		}
		if got := MatchProtectedBranch(tt.pattern, tt.branch); got != tt.want {
			t.Errorf("MatchProtectedBranch(%q, %q) = %t, want %t", tt.pattern, tt.branch, got, tt.want)
		}
	}
}

func TestProtectedBranchesFileOverlays(t *testing.T) {
	const document = `{
		"node_id":"test", "state_dir":"/tmp/clickvibe",
		"defaults":{"protected_branches":["main","release/*"]},
		"repos":[{"repo":"acme/inherit"}, {"repo":"acme/replace","protected_branches":["dev"]},
		         {"repo":"acme/clear","protected_branches":[]}, {"repo":"acme/null","protected_branches":null}]
	}`
	cfg, err := Load(writeTempConfig(t, document))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range [][]string{{"main", "release/*"}, {"dev"}, {}, {"main", "release/*"}} {
		if got := cfg.Repos[i].ProtectedBranches; got == nil || !slices.Equal(got, want) {
			t.Errorf("repo %s branches = %#v, want %#v", cfg.Repos[i].Repo, got, want)
		}
	}

	const omitted = `{"node_id":"test","state_dir":"/tmp/clickvibe","repos":[{"repo":"acme/legacy"}]}`
	legacy, err := Load(writeTempConfig(t, omitted))
	if err != nil {
		t.Fatal(err)
	}
	if repo := legacy.Repos[0]; repo.ProtectedBranches != nil || repo.BaseBranch != "main" || repo.MergePolicy != "manual" {
		t.Fatalf("omitted protection changed repo defaults: %+v", repo)
	}
}

func TestProtectedBranchesRepoOverride(t *testing.T) {
	const document = `{"node_id":"test","state_dir":"/tmp/clickvibe",
		"defaults":{"protected_branches":["main","release/*"]},"repos":[{"repo":"acme/example"}]}`
	cfg, err := Parse([]byte(document))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := cfg.Repos[0].WithOverride([]byte(`{"merge_policy":"auto-if-green"}`))
	if err != nil || repo.MergePolicy != "auto-if-green" || !slices.Equal(repo.ProtectedBranches, []string{"main", "release/*"}) {
		t.Fatalf("sparse override changed file protection: %+v, %v", repo, err)
	}
	got, err := repo.WithOverride([]byte(`{"protected_branches":[]}`))
	if err == nil || !strings.Contains(err.Error(), "protected_branches") || !slices.Equal(got.ProtectedBranches, repo.ProtectedBranches) {
		t.Fatalf("direct branch override = %+v, %v", got, err)
	}
}

func TestProtectedBranchesLoadAndCapacityReloadValidation(t *testing.T) {
	for _, tt := range []struct {
		name, fields, location, field string
	}{
		{"invalid default with repo clearing", `"defaults":{"protected_branches":["main","secret/[abc"]},"repos":[{"repo":"acme/clear","protected_branches":[]}]`, "defaults", "protected_branches[1]"},
		{"invalid repo segment", `"repos":[{"repo":"acme/invalid","protected_branches":["release//secret"]}]`, "repos[0]", "protected_branches[0]"},
		{"blank pattern", `"defaults":{"protected_branches":[" \t\n"]}`, "defaults", "protected_branches[0]"},
		{"wrong default type", `"defaults":{"PROTECTED_BRANCHES":"secret\nvalue"}`, "defaults", "protected_branches"},
		{"wrong repo element type", `"repos":[{"repo":"acme/invalid","protected_branches":[true]}]`, "repos[0]", "protected_branches"},
		{"both lists invalid", `"defaults":{"protected_paths":["secret/[abc"],"protected_branches":["secret/[abc"]}`, "defaults", "protected_paths[0]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := writeTempConfig(t, `{"node_id":"n","state_dir":"/tmp/state","max_concurrent_tasks":6,`+tt.fields+"}")
			checkError := func(operation string, err error) {
				t.Helper()
				if err == nil {
					t.Errorf("%s accepted invalid config", operation)
					return
				}
				message := err.Error()
				if !strings.Contains(message, tt.location) || !strings.Contains(strings.ToLower(message), tt.field) ||
					strings.Contains(message, "secret") || strings.ContainsAny(message, "\r\n") || len(message) > 200 {
					t.Errorf("%s returned an unexpected diagnostic: %q", operation, message)
				}
			}
			_, err := Load(file)
			checkError("Load", err)
			capacity, err := ReloadCapacity(file)
			checkError("ReloadCapacity", err)
			if capacity != 0 {
				t.Errorf("invalid reload returned capacity %d, want 0", capacity)
			}
		})
	}

	const valid = `{"max_concurrent_tasks":6,"defaults":{"protected_branches":["main","release/*"],"unrelated":19},
		"repos":[{"protected_branches":[],"merge_policy":42}]}`
	if capacity, err := ReloadCapacity(writeTempConfig(t, valid)); err != nil || capacity != 6 {
		t.Fatalf("ReloadCapacity with valid branch rules = %d, %v, want 6, nil", capacity, err)
	}
}
