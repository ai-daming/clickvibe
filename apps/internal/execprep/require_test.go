package execprep

// Worktree-derived requirement resolution tests (issue #1021 wave 2):
// Resolve reads a real temporary copy through the shared bounded worktree
// Reader and turns hard Go/Node version facts into the selection
// Requirement.

import (
	"context"

	"errors"
	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if c, ok := req(toolenv.Go, "1.22.1"); !ok || c.Version != "1.23.0" || c.Exact {
		t.Fatalf("violating host must provision the minimum: %+v ok=%v", c, ok)
	}
	if _, ok := req(toolenv.Node, ""); ok {
		t.Fatal("unconstrained node family must keep the default")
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
	if c, ok := req(toolenv.Node, "22.14.0"); !ok || c.Version != "18.0.0" || c.Exact {
		t.Fatalf("host outside the range must provision the minimum: %+v ok=%v", c, ok)
	}
	if c, ok := req(toolenv.Node, ""); !ok || c.Version != "18.0.0" {
		t.Fatalf("failed host probe must provision the minimum: %+v ok=%v", c, ok)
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
	if c, ok := req(toolenv.Node, ""); !ok || c.Version != "20.1.0" {
		t.Fatalf("constraint = %+v ok=%v, want minimum 20.1.0", c, ok)
	}
	if c, ok := req(toolenv.Node, "26.13.0"); !ok || c.Version != "20.1.0" || c.Exact {
		t.Fatalf("next-major host violates the caret range: %+v ok=%v", c, ok)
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

func TestResolveUnsupportedConstraintsKeepDefault(t *testing.T) {
	for _, constraint := range []string{">=18 || >=20", "lts/iron", "latest", "20.0.0-rc.1"} {
		wt := writeWorktree(t, map[string]string{
			".node-version": constraint + "\n",
		})
		req, err := Resolve(context.Background(), wt, checkenvEntry("node", "x.js"))
		if err != nil {
			t.Fatalf("%q: err = %v", constraint, err)
		}
		if _, ok := req(toolenv.Node, ""); ok {
			t.Fatalf("%q: unsupported constraint must keep the default", constraint)
		}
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
		t.Fatal("lockfile, platform and manager facts must not constrain node")
	}
}

// checkenvEntry builds the snapshot entry Resolve is called with.
func checkenvEntry(argv ...string) (entry checkenv.Entry) {
	return checkenv.Entry{Index: 0, Argv: argv, Dir: "."}
}
