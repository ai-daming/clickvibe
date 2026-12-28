package checkenv

import (
	"context"
	"fmt"
	"testing"
)

// errReader fails every read with a non-ErrNotFound error.
type errReader struct{ err error }

func (r errReader) Read(_ context.Context, _ string) (File, error) {
	return File{}, r.err
}

// wantFact asserts one fact with the exact fields exists in the snapshot.
func wantFact(t *testing.T, s Snapshot, want Fact) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Kind == want.Kind && f.Tool == want.Tool && f.Constraint == want.Constraint &&
			f.Origin.File == want.Origin.File && f.Origin.Entry == want.Origin.Entry {
			return
		}
	}
	t.Fatalf("missing fact %+v; got %+v", want, s.Facts)
}

func noFactTool(t *testing.T, s Snapshot, tool string) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Tool == tool {
			t.Fatalf("unexpected %s fact %+v", tool, f)
		}
	}
}

func unknownsFor(s Snapshot, cause UnknownCause) []Unknown {
	var out []Unknown
	for _, u := range s.Unknowns {
		if u.Cause == cause {
			out = append(out, u)
		}
	}
	return out
}

// Acceptance 1 (ClickVibe sample): apps/web npm ci uses the root
// .node-version and the subdirectory npm lock; the root pnpm
// packageManager does not override the npm entry; the full build script
// additionally needs Go.
func TestResolveWebSubdirNpmEntryAndFullBuild(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version":              "26.13.0\n",
		"package.json":               `{"packageManager":"pnpm@12.4.1"}`,
		"apps/web/package.json":      `{"name":"web"}`,
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
		"apps/go.mod":                "module example.com/apps\n\ngo 1.27.4\n",
		"apps/build.sh":              "npm ci --no-fund --no-audit\nnpm run build\ngo build ./...\n",
	}}
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"npm", "ci", "--no-fund", "--no-audit"}, Dir: "apps/web"},
		{Index: 1, Argv: []string{"bash", "apps/build.sh"}, Dir: "."},
	})

	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "26.13.0",
		Origin: Origin{File: ".node-version", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json",
		Origin: Origin{File: "apps/web/package-lock.json", Entry: 0}})
	// The full build statically needs Go beyond Node/npm.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 1}})
	// The root pnpm declaration must not constrain an npm entry.
	noFactTool(t, s, "pnpm")
	if len(s.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %+v", s.Conflicts)
	}
}

// Acceptance 1 (subdirectory precedence): a nearer .node-version overrides
// the root one for entries in its subtree.
func TestResolveNearestNodeVersionWins(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version":                    "26.13.0\n",
		"apps/assistant/.node-version":     "20.11.1\n",
		"apps/assistant/package.json":      `{}`,
		"apps/assistant/package-lock.json": `{}`,
	}}
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/assistant"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "20.11.1",
		Origin: Origin{File: "apps/assistant/.node-version", Entry: 0}})
}

// Acceptance 2 (MamaMate sample, generic rules): the pnpm typecheck entry is
// pinned by the workspace-root packageManager; a gradle entry is an explicit
// unparsed unknown for Team review, never a missing constraint; a Python
// resource script is identified; the production packaging entry carries the
// declared Linux x64 platform constraint while the frontend entry does not.
func TestResolvePnpmGradlePythonAndPlatform(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version":                                  "26.13.0\n",
		"package.json":                                   `{"packageManager":"pnpm@10.34.10"}`,
		"pnpm-lock.yaml":                                 "lockfileVersion: 9\n",
		"apps/web-admin-dashboard/package.json":          `{"scripts":{"typecheck":"tsc -b"}}`,
		"apps/web-admin-dashboard/pnpm-lock.yaml":        "lockfileVersion: 9\n",
		"scripts/prepare-poster-fonts.py":                "print('split fonts')\n",
		"apps/mamamate-dsh-host/package.json":            `{"engines":{"node":"26.13.0","os":["linux"],"cpu":["x64"]}}`,
		"apps/mamamate-dsh-host/deploy/pack_runtime.mjs": "console.log('pack')\n",
	}}
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"pnpm", "typecheck"}, Dir: "apps/web-admin-dashboard"},
		{Index: 1, Argv: []string{"gradle", "test"}, Dir: "apps/server"},
		{Index: 2, Argv: []string{"python3", "scripts/prepare-poster-fonts.py"}, Dir: "."},
		{Index: 3, Argv: []string{"node", "deploy/pack_runtime.mjs"}, Dir: "apps/mamamate-dsh-host"},
	})

	wantFact(t, s, Fact{Kind: FactHard, Tool: "pnpm", Constraint: "10.34.10",
		Origin: Origin{File: "package.json", Entry: 0}})
	// Gradle-style dynamic entry: unknown unparsed, never a failed hard
	// constraint, left for the Team's in-copy review.
	var unparsed *Unknown
	for i := range s.Unknowns {
		if s.Unknowns[i].Cause == UnknownUnparsed && s.Unknowns[i].Tool == "gradle" {
			unparsed = &s.Unknowns[i]
		}
	}
	if unparsed == nil || unparsed.Origin.Entry != 1 {
		t.Fatalf("gradle unknown: %+v (all %+v)", unparsed, s.Unknowns)
	}
	// The Python resource script is a statically traceable tool requirement.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "python", Constraint: "python3",
		Origin: Origin{Entry: 2}})
	// Platform hard conditions only on the packaging entry that declares
	// them, not on the frontend entry.
	var plat []Fact
	for _, f := range s.Facts {
		if f.Tool == "platform" {
			plat = append(plat, f)
		}
	}
	if len(plat) != 2 {
		t.Fatalf("want two platform facts, got %+v", plat)
	}
	for _, f := range plat {
		if f.Origin.Entry != 3 || f.Origin.File != "apps/mamamate-dsh-host/package.json" {
			t.Fatalf("platform fact provenance: %+v", f)
		}
	}
}

// Acceptance 3: after modifying a version file, a command, a work directory,
// or with a missing/truncated/failed read, Resolve re-derives: unknowns stay
// unknowns (never misreported as missing hard constraints) and conflicts
// keep every source with its file and entry.
func TestResolveReDerivesAfterChangesAndKeepsUnknowns(t *testing.T) {
	ctx := context.Background()
	files := map[string]string{
		".node-version":              "26.13.0\n",
		"apps/web/package.json":      `{"engines":{"node":">=22"}}`,
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
	}

	// Conflict: same step, same tool, two hard constraints from two files.
	s := Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	if len(s.Conflicts) != 1 || len(s.Conflicts[0].Facts) != 2 {
		t.Fatalf("conflict: %+v", s.Conflicts)
	}
	cf := s.Conflicts[0]
	if cf.Facts[0].Origin.File == cf.Facts[1].Origin.File {
		t.Fatalf("conflict facts must keep distinct origins: %+v", cf)
	}

	// Version file modified: re-derive picks up the new constraint.
	files[".node-version"] = "24.4.0\n"
	s = Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "24.4.0",
		Origin: Origin{File: ".node-version", Entry: 0}})
	for _, f := range s.Facts {
		if f.Constraint == "26.13.0" {
			t.Fatalf("stale constraint after version change: %+v", s.Facts)
		}
	}

	// Lock file removed: unknown missing, not a failed hard constraint.
	delete(files, "apps/web/package-lock.json")
	s = Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	found := false
	for _, u := range unknownsFor(s, UnknownMissing) {
		if u.Tool == "npm" && u.Origin.File == "apps/web/package-lock.json" && u.Origin.Entry == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing lock unknown: %+v", s.Unknowns)
	}

	// Truncated read: unknown truncated, not missing, no fact.
	tr := &mapReader{
		files:     map[string]string{".node-version": "26."},
		truncated: map[string]bool{".node-version": true},
	}
	s = Resolve(ctx, tr, []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "."}})
	if len(s.Facts) != 0 {
		t.Fatalf("truncated read must not yield a fact: %+v", s.Facts)
	}
	var trunc *Unknown
	for i := range s.Unknowns {
		if s.Unknowns[i].Cause == UnknownTruncated {
			trunc = &s.Unknowns[i]
		}
	}
	if trunc == nil || trunc.Origin.File != ".node-version" || trunc.Origin.Entry != 0 {
		t.Fatalf("truncated unknown: %+v", s.Unknowns)
	}

	// Read error: unknowns with cause error, and Resolve itself returns no
	// error — the failure stays in the snapshot, fail-open.
	s = Resolve(ctx, errReader{err: fmt.Errorf("boom")}, []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "."}})
	if len(unknownsFor(s, UnknownError)) == 0 {
		t.Fatalf("error unknown: %+v", s.Unknowns)
	}

	// Work directory change moves the lock expectation to the new subtree.
	files["apps/web/package.json"] = `{}`
	files["apps/admin/package.json"] = `{}`
	s = Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/admin"},
	})
	noFactTool(t, s, "npm") // no lock reachable from apps/admin
	found = false
	for _, u := range unknownsFor(s, UnknownMissing) {
		if u.Tool == "npm" && u.Origin.File == "apps/admin/package-lock.json" {
			found = true
		}
	}
	if !found {
		t.Fatalf("work-dir change unknown: %+v", s.Unknowns)
	}
}

// Unselected entries must not contribute: the resolver reads only files
// reachable from the selected argv and directories.
func TestResolveIgnoresUnselectedSources(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version":              "26.13.0\n",
		"apps/web/package.json":      `{}`,
		"apps/web/package-lock.json": `{}`,
		"apps/other/package.json":    `{"engines":{"os":["win32"]}}`,
		".github/workflows/ci.yml":   "runs-on: ubuntu-latest\nnode-version: 22\n",
	}}
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	noFactTool(t, s, "platform")
	for _, f := range s.Facts {
		if f.Kind == FactCIExample || f.Origin.File == ".github/workflows/ci.yml" {
			t.Fatalf("unselected source produced a fact: %+v", f)
		}
	}
}

// Missing version file: an unknown missing, never a hard fact.
func TestResolveMissingNodeVersionIsUnknown(t *testing.T) {
	r := &mapReader{files: map[string]string{"package-lock.json": `{}`}}
	s := Resolve(context.Background(), r, []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "."}})
	found := false
	for _, u := range unknownsFor(s, UnknownMissing) {
		if u.Tool == "node" && u.Origin.File == ".node-version" && u.Origin.Entry == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing node-version unknown: %+v", s.Unknowns)
	}
}
