package execprep

// Worktree-derived requirement resolution tests (issue #1021): Resolve
// reads a real temporary copy through the shared bounded worktree Reader
// and turns hard Go/Node/npm version facts into the selection Requirement
// using checkenv's single range parser.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func writeWorktree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestResolveExactNodePinFromNodeVersion(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		".node-version": "v22.14.0\n",
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "ci"))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := req(toolenv.Node, "")
	if !ok || c.Version != "22.14.0" || !c.Exact {
		t.Fatalf("node constraint = %+v ok=%v, want exact 22.14.0", c, ok)
	}
	if _, ok := req(toolenv.Go, "1.27.4"); ok {
		t.Fatal("unconstrained go family must keep the default")
	}
}

func TestResolveGoDirectiveIsMinimum(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.23\n",
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("go", "build", "./..."))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := req(toolenv.Go, "1.27.4"); !ok || c.Version != "1.27.4" || !c.Exact {
		t.Fatalf("satisfying host must be kept exactly: %+v ok=%v", c, ok)
	}
	// The host violates the minimum, but the existing default (1.27.4)
	// satisfies the range: prefer the default rather than guessing a
	// minimal patch level.
	if c, ok := req(toolenv.Go, "1.22.1"); !ok || c.Version != DefaultGoVersion || !c.Exact {
		t.Fatalf("violating host must request the compatible default: %+v ok=%v", c, ok)
	}
	if c, ok := req(toolenv.Go, ""); !ok || c.Version != DefaultGoVersion || !c.Exact {
		t.Fatalf("failed host probe must request the compatible default: %+v ok=%v", c, ok)
	}
	if _, ok := req(toolenv.Node, ""); ok {
		t.Fatal("unconstrained node family must keep the default")
	}
}

func TestResolveGoDirectiveBeyondDefaultUsesReasonableRelease(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.28\n",
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("go", "build", "./..."))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := req(toolenv.Go, "1.27.4")
	if !ok || c.Version != "1.28.0" || !c.Exact {
		t.Fatalf("range beyond default must request the inclusive minimum release: %+v ok=%v", c, ok)
	}
}

func TestResolveEnginesRangeVersusActual(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"package.json": `{"engines":{"node":">=18 <21"}}`,
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("node", "script.js"))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := req(toolenv.Node, "20.1.0"); !ok || c.Version != "20.1.0" || !c.Exact {
		t.Fatalf("host inside the range must be kept: %+v ok=%v", c, ok)
	}
	// Default 26.13.0 is outside <21, so the minimum release inside the
	// range is requested; Exact keeps the violating host from being
	// reused by the default compatibility rule.
	if c, ok := req(toolenv.Node, "22.14.0"); !ok || c.Version != "18.0.0" || !c.Exact {
		t.Fatalf("host outside the range must provision the minimum: %+v ok=%v", c, ok)
	}
	if c, ok := req(toolenv.Node, ""); !ok || c.Version != "18.0.0" || !c.Exact {
		t.Fatalf("failed host probe must provision the minimum: %+v ok=%v", c, ok)
	}
}

func TestResolveRangePrefersCompatibleDefault(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"package.json": `{"engines":{"node":">=20"}}`,
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "test"))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := req(toolenv.Node, ""); !ok || c.Version != DefaultNodeVersion || !c.Exact {
		t.Fatalf("range compatible with default must request the default: %+v ok=%v", c, ok)
	}
	if c, ok := req(toolenv.Node, "18.0.0"); !ok || c.Version != DefaultNodeVersion || !c.Exact {
		t.Fatalf("violating host must request the compatible default: %+v ok=%v", c, ok)
	}
}

func TestResolveCaretRangeProvisionsMinimum(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"package.json": `{"engines":{"node":"^20.1.0"}}`,
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "test"))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := req(toolenv.Node, ""); !ok || c.Version != "20.1.0" || !c.Exact {
		t.Fatalf("constraint = %+v ok=%v, want minimum 20.1.0", c, ok)
	}
	if c, ok := req(toolenv.Node, "26.13.0"); !ok || c.Version != "20.1.0" || !c.Exact {
		t.Fatalf("next-major host violates the caret range: %+v ok=%v", c, ok)
	}
}

func TestResolveExclusiveLowerAvoidsGuessedPatch(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"package.json": `{"engines":{"node":">20.0.0 <20.5.0"}}`,
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "test"))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := req(toolenv.Node, ""); !ok || c.Version != "20.1.0" || !c.Exact {
		t.Fatalf("exclusive lower must advance to a plausible next minor .0, got %+v ok=%v", c, ok)
	}
}

func TestResolveUpperOnlyRangeUsesStableBelowBound(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"package.json": `{"engines":{"node":"<21"}}`,
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("node", "script.js"))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := req(toolenv.Node, ""); !ok || c.Version != "20.0.0" || !c.Exact {
		t.Fatalf("upper-only range should pick a stable release below the bound, got %+v ok=%v", c, ok)
	}
}

func TestResolveExactPinAndRangeIntersect(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		".node-version": "20.11.1\n",
		"package.json":  `{"engines":{"node":">=18"}}`,
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "ci"))
	if err != nil {
		t.Fatal(err)
	}
	// The exact pin wins when it satisfies the range.
	if c, ok := req(toolenv.Node, "26.13.0"); !ok || c.Version != "20.11.1" || !c.Exact {
		t.Fatalf("constraint = %+v ok=%v, want exact pin 20.11.1", c, ok)
	}
}

func TestResolveProvableConflictCarriesProvenance(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		".node-version": "20.11.1\n",
		"package.json":  `{"engines":{"node":">=23"}}`,
	})
	_, err := Resolve(context.Background(), wt, checkenvEntry("npm", "ci"))
	var cerr *ConstraintError
	if !errors.As(err, &cerr) {
		t.Fatalf("err = %v, want *ConstraintError", err)
	}
	if cerr.Tool != toolenv.Node {
		t.Fatalf("tool = %q, want node", cerr.Tool)
	}
	if cerr.Reason != "" {
		t.Fatalf("conflict reason = %q, want empty conflict wording", cerr.Reason)
	}
	msg := cerr.Error()
	for _, want := range []string{".node-version", "package.json", "20.11.1", ">=23"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q misses provenance %q", msg, want)
		}
	}
	if len(cerr.Facts) != 2 {
		t.Fatalf("facts = %+v, want both conflicting facts", cerr.Facts)
	}
}

func TestResolveUnsupportedHardConstraintsExplicitError(t *testing.T) {
	for _, constraint := range []string{">=18 || >=20", "lts/iron", "latest", "20.0.0-rc.1"} {
		wt := writeWorktree(t, map[string]string{
			".node-version": constraint + "\n",
		})
		_, err := Resolve(context.Background(), wt, checkenvEntry("node", "x.js"))
		var cerr *ConstraintError
		if !errors.As(err, &cerr) {
			t.Fatalf("%q: err = %v, want *ConstraintError", constraint, err)
		}
		if cerr.Reason == "" || !strings.Contains(cerr.Error(), "cannot verify") {
			t.Fatalf("%q: error must state explicit inability to verify, got %q", constraint, cerr.Error())
		}
		if len(cerr.Facts) != 1 || cerr.Facts[0].Origin.File != ".node-version" {
			t.Fatalf("%q: facts lost provenance: %+v", constraint, cerr.Facts)
		}
	}
}

func TestResolveNPMHardConstraints(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"package.json":      `{"packageManager":"npm@11.20.0+sha512.deadbeef","engines":{"node":">=26","npm":">=11.0.0"}}`,
		"package-lock.json": `{"lockfileVersion":3}`,
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "ci"))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := req(toolenv.Node, "26.13.1")
	if !ok {
		t.Fatal("npm constraint must produce a Node constraint")
	}
	if c.Version != "26.13.1" || !c.Exact {
		t.Fatalf("node selection = %+v, want satisfying host kept", c)
	}
	if got := strings.Join(c.NPMConstraints, "|"); got != ">=11.0.0|11.20.0" {
		t.Fatalf("NPMConstraints = %q, want engines npm constraint and packageManager pin", got)
	}
	if _, ok := req(toolenv.Go, ""); ok {
		t.Fatal("npm constraint must not constrain go")
	}
}

func TestResolveUnsupportedNPMConstraintExplicitError(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"package.json": `{"engines":{"npm":"npm:latest || 11"}}`,
	})
	_, err := Resolve(context.Background(), wt, checkenvEntry("npm", "ci"))
	var cerr *ConstraintError
	if !errors.As(err, &cerr) {
		t.Fatalf("err = %v, want *ConstraintError", err)
	}
	if cerr.Manager != "npm" || cerr.Reason == "" {
		t.Fatalf("error = %+v, want explicit unverifiable npm constraint", cerr)
	}
	if !strings.Contains(cerr.Error(), "cannot verify") || !strings.Contains(cerr.Error(), "package.json") {
		t.Fatalf("error lost reason or provenance: %q", cerr.Error())
	}
}

func TestResolveEmptyWorktreeKeepsDefaults(t *testing.T) {
	wt := writeWorktree(t, map[string]string{})
	req, err := Resolve(context.Background(), wt, checkenvEntry("go", "vet", "./..."))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := req(toolenv.Go, "1.27.4"); ok {
		t.Fatal("no declared facts must keep the default go release")
	}
	if _, ok := req(toolenv.Node, ""); ok {
		t.Fatal("no declared facts must keep the default node release")
	}
}

func TestResolveIgnoresLockfilePlatformAndManagerPins(t *testing.T) {
	wt := writeWorktree(t, map[string]string{
		"package.json":      `{"packageManager":"pnpm@12.4.1","engines":{"os":["darwin"]}}`,
		"package-lock.json": `{"lockfileVersion":3}`,
		".python-version":   "3.12\n",
	})
	req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "ci"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := req(toolenv.Node, ""); ok {
		t.Fatal("lockfile, platform and pnpm manager facts must not constrain node")
	}
}

// checkenvEntry builds the snapshot entry Resolve is called with.
func checkenvEntry(argv ...string) (entry checkenv.Entry) {
	return checkenv.Entry{Index: 0, Argv: argv, Dir: "."}
}
