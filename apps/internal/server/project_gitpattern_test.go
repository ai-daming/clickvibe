package server

import (
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestGitPatternTopLevelOnly verifies that "src/*.go" matches only a file
// directly under src/: path.Match's * never crosses "/", so nested files,
// other extensions and paths that merely contain the segment elsewhere
// are not protected by the pattern.
func TestGitPatternTopLevelOnly(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"src/a.go", true},
		{"src/pkg/a.go", false},
		{"other/src/a.go", false},
		{"src/a.txt", false},
	}
	for _, c := range cases {
		hit, err := protectedPathHit(p.Project{ProtectedPaths: []string{"src/*.go"}}, c.name)
		if err != nil {
			t.Fatalf("protectedPathHit(src/*.go, %s): %v", c.name, err)
		}
		if hit != c.want {
			t.Errorf("protectedPathHit(src/*.go, %s) = %v, want %v", c.name, hit, c.want)
		}
	}
}

// TestGitPatternBranchMatchSlashSemantics verifies branch protection
// matches slash-separated branch names with Git-style single-level *.
func TestGitPatternBranchMatchSlashSemantics(t *testing.T) {
	cases := []struct {
		base     string
		required bool
	}{
		{"release/1.0", true},
		{"release/1.0/rc1", false},
		{"release", false},
		{"feature/x", false},
	}
	for _, c := range cases {
		got, err := branchApprovalRequirement(p.Project{ProtectedBranches: []string{"release/*"}, Base: c.base})
		if err != nil {
			t.Fatalf("branchApprovalRequirement(release/*, %s): %v", c.base, err)
		}
		if got != c.required {
			t.Errorf("branchApprovalRequirement(release/*, %s) = %v, want %v", c.base, got, c.required)
		}
	}
}

// TestGitPatternInvalidProtectedPathStillErrors verifies a malformed
// protected-path pattern is reported as an error, never swallowed as a
// non-match.
func TestGitPatternInvalidProtectedPathStillErrors(t *testing.T) {
	pr := p.Project{ProtectedPaths: []string{"src/["}}
	if err := validateProtectedPaths(pr); err == nil {
		t.Fatal("validateProtectedPaths accepted malformed pattern src/[")
	}
	hit, err := protectedPathHit(p.Project{ProtectedPaths: []string{"src/["}}, "src/a.go")
	if err == nil {
		t.Fatal("protectedPathHit swallowed malformed pattern as non-hit")
	}
	if !hit {
		t.Error("protectedPathHit must report a hit alongside the pattern error")
	}
}

// TestGitPatternInvalidProtectedBranchStillErrors verifies a malformed
// protected-branch pattern is reported as an error.
func TestGitPatternInvalidProtectedBranchStillErrors(t *testing.T) {
	pr := p.Project{ProtectedBranches: []string{"release/["}}
	got, err := branchApprovalRequirement(pr)
	if err == nil {
		t.Fatal("branchApprovalRequirement accepted malformed pattern release/[")
	}
	if !got {
		t.Error("branchApprovalRequirement must require approval alongside the pattern error")
	}
}
